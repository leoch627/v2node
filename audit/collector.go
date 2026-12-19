package audit

import (
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xtls/xray-core/features/stats"
)

// evictedTag 条目已被回收（activeTag 的哨兵值），之后不再标记为活跃
const evictedTag = ^uint64(0)

type destKey struct {
	host    string
	port    uint32
	network string
}

type userEntry struct {
	up   atomic.Int64
	down atomic.Int64
	dead atomic.Bool
	// activeTag 最近一次标记活跃时的周期标识（周期序号+1，0 表示从未活跃，evictedTag 表示已回收）。
	// 与周期标识比较判断“本周期是否活跃”，周期切换无需逐条清零，避免标记与清零竞争。
	activeTag atomic.Uint64
	// drainTag 该条目最近一次被 Snapshot 取走字节时的周期标识（在取走之前写入，创建时为创建时的周期）。
	// drainTag 小于当前周期标识，说明周期已切换、但 Snapshot 还没处理到这个条目。
	drainTag atomic.Uint64
	// 以下字段由 Collector.mu 保护
	ips   map[string]struct{}
	dests map[destKey]int
	idle  int
}

type residual struct{ up, down int64 }

// Collector 单个节点（tag）的审计数据采集器
//
// 用户上限按“本周期活跃用户数”计算：空闲（本周期无活动）的条目在新用户需要名额时会被让出，
// 因此空闲用户不会长期占住名额。条目总数始终不超过 maxUsers。
type Collector struct {
	mu           sync.Mutex
	users        map[string]*userEntry // key: 用户 email（tag|uuid）
	totalDests   int
	maxUsers     int
	maxIPs       int
	maxDests     int // 上报时每用户截断数
	maxDestTrack int // 周期内每用户跟踪数
	resolveUID   func(email string) (int, bool)

	// period 高 32 位为周期序号（每次 Snapshot 加一），低 32 位为本周期活跃条目数。
	// 二者放在同一原子变量中，计数只会记入标记时所在的周期。
	period atomic.Uint64
	// 以下由 mu 保护
	evictQ []string            // 可让出名额的候选（上周期结束时的条目，最久空闲的在前）
	carry  map[string]residual // 被让出名额的条目残留的字节，下次 Snapshot 上报
}

// NewCollector 创建采集器
func NewCollector(cfg Config, resolveUID func(email string) (int, bool)) *Collector {
	if cfg.MaxUsers <= 0 {
		cfg.MaxUsers = DefaultMaxUsers
	}
	if cfg.MaxIPsPerUser <= 0 {
		cfg.MaxIPsPerUser = DefaultMaxIPsPerUser
	}
	if cfg.MaxDestsPerUser <= 0 {
		cfg.MaxDestsPerUser = DefaultMaxDestsPerUser
	}
	return &Collector{
		users:        make(map[string]*userEntry),
		maxUsers:     cfg.MaxUsers,
		maxIPs:       cfg.MaxIPsPerUser,
		maxDests:     cfg.MaxDestsPerUser,
		maxDestTrack: max(cfg.MaxDestsPerUser*destTrackFactor, minDestTrack),
		resolveUID:   resolveUID,
		carry:        make(map[string]residual),
	}
}

// tag 当前周期标识（周期序号+1）
func (c *Collector) tag() uint64 { return c.period.Load()>>32 + 1 }

// activeCount 本周期活跃条目数
func (c *Collector) activeCount() int64 { return int64(uint32(c.period.Load())) }

// testHookSnapshotAdvanced 仅测试使用：Snapshot 切换周期之后、取走各条目字节之前调用（持有 mu）
var testHookSnapshotAdvanced func()

// testHookMarkActive 仅测试使用：在 markActive 读取条目标记之后、读取周期之前调用
var testHookMarkActive func()

// markActive 把条目标记为当前周期活跃，并在同一周期内计数一次。
// 若计数前周期已切换，则在新周期重新标记，保证“已标记”与“已计数”始终属于同一周期。
// 先读条目标记再读周期：若读到的周期已过时，期间其他写入方装上的更新标记会使 CAS 失败，
// 不会被旧周期标记覆盖（否则同一条目在新周期被重复计数，挤占其他用户的名额）。
func (c *Collector) markActive(e *userEntry) {
	for {
		old := e.activeTag.Load()
		if testHookMarkActive != nil {
			testHookMarkActive()
		}
		g := c.tag()
		if old == g || old == evictedTag {
			return
		}
		if !e.activeTag.CompareAndSwap(old, g) {
			continue
		}
		for {
			p := c.period.Load()
			if p>>32+1 != g {
				break // 周期已切换，回到外层在新周期重新标记
			}
			if c.period.CompareAndSwap(p, p+1) {
				return
			}
		}
	}
}

// claimIdle 回收前认领条目：仅当它本周期未活跃时，原子地标记为已回收。
// 与 markActive 的 CAS 互斥，认领成功后写入方不会再把它标记为活跃（也不会计数）。
func (c *Collector) claimIdle(e *userEntry) bool {
	g := c.tag()
	for {
		old := e.activeTag.Load()
		if old == g || old == evictedTag {
			return false
		}
		if e.activeTag.CompareAndSwap(old, evictedTag) {
			return true
		}
	}
}

// evictIdleLocked 让出一个本周期未活跃的条目的名额。调用方需持有 mu。
func (c *Collector) evictIdleLocked() bool {
	for len(c.evictQ) > 0 {
		email := c.evictQ[0]
		c.evictQ = c.evictQ[1:]
		e, ok := c.users[email]
		if !ok || !c.claimIdle(e) {
			continue
		}
		e.dead.Store(true)
		if testHookEvicting != nil {
			testHookEvicting()
		}
		delete(c.users, email)
		// 标记回收后再取一次残留，与 counter.Add 配合保证字节不丢不重
		if ru, rd := e.up.Swap(0), e.down.Swap(0); ru != 0 || rd != 0 {
			r := c.carry[email]
			c.carry[email] = residual{up: r.up + ru, down: r.down + rd}
		}
		return true
	}
	return false
}

// entryLocked 获取或创建用户条目并标记为本周期活跃；本周期活跃用户已达上限时返回 nil。调用方需持有 mu。
func (c *Collector) entryLocked(email string) *userEntry {
	if e, ok := c.users[email]; ok {
		c.markActive(e)
		return e
	}
	if c.activeCount() >= int64(c.maxUsers) {
		return nil
	}
	if len(c.users) >= c.maxUsers && !c.evictIdleLocked() {
		return nil
	}
	e := &userEntry{
		ips:   make(map[string]struct{}, 2),
		dests: make(map[destKey]int, 8),
	}
	e.drainTag.Store(c.tag())
	c.users[email] = e
	c.markActive(e)
	return e
}

func (c *Collector) addIPLocked(e *userEntry, ip string) {
	if ip == "" {
		return
	}
	if _, ok := e.ips[ip]; !ok && len(e.ips) < c.maxIPs {
		e.ips[ip] = struct{}{}
	}
}

func (c *Collector) entry(email, ip string) *userEntry {
	c.mu.Lock()
	e := c.entryLocked(email)
	if e != nil {
		c.addIPLocked(e, ip)
	}
	c.mu.Unlock()
	return e
}

// Conn 一条连接的审计句柄，提供上下行计数器
type Conn struct {
	Up   stats.Counter
	Down stats.Counter
}

// OnConnect 记录用户新连接及来源 IP，返回该连接的字节计数器（始终非 nil）。
// 本周期活跃用户已达上限时计数器先不计数，之后有名额（如下个周期）时自动开始计数。
func (c *Collector) OnConnect(email string, ip net.IP) *Conn {
	var s string
	if ip != nil {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		s = ip.String()
	}
	e := c.entry(email, s)
	up := &counter{c: c, email: email, ip: s, up: true}
	down := &counter{c: c, email: email, ip: s}
	if e != nil {
		up.e.Store(e)
		down.e.Store(e)
	} else {
		g := c.tag()
		up.failGen.Store(g)
		down.failGen.Store(g)
	}
	return &Conn{Up: up, Down: down}
}

// OnDest 记录用户新建连接的目标。host 为嗅探到的域名或目标 IP。
func (c *Collector) OnDest(email, host string, port uint32, network string) {
	if host == "" {
		return
	}
	k := destKey{host: strings.ToLower(host), port: port, network: network}
	c.mu.Lock()
	e := c.entryLocked(email)
	if e != nil {
		if _, ok := e.dests[k]; ok {
			e.dests[k]++
		} else if len(e.dests) < c.maxDestTrack && c.totalDests < maxTotalDests {
			e.dests[k] = 1
			c.totalDests++
		}
	}
	c.mu.Unlock()
}

// UserCount 当前跟踪的用户数
func (c *Collector) UserCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.users)
}

// Snapshot 取出本周期数据并清零，返回按 uid 排序的用户报告。
// 无法解析 uid 的用户（已被删除）会被丢弃。
func (c *Collector) Snapshot() []UserReport {
	c.mu.Lock()
	// 先切换周期（活跃计数清零），再取走字节：之后的标记都属于新周期，
	// 写入方据此判断累加是否跨越了周期边界（见 counter.Add）。
	c.period.Store((c.period.Load()>>32 + 1) << 32)
	g := c.tag()
	if testHookSnapshotAdvanced != nil {
		testHookSnapshotAdvanced()
	}
	type item struct {
		email string
		up    int64
		down  int64
		ips   map[string]struct{}
		dests map[destKey]int
	}
	items := make([]item, 0, len(c.users)+len(c.carry))
	for email, r := range c.carry {
		items = append(items, item{email: email, up: r.up, down: r.down})
	}
	clear(c.carry)
	type cand struct {
		email string
		idle  int
	}
	cands := make([]cand, 0, len(c.users))
	for email, e := range c.users {
		// 先登记“已开始取走”，再取字节：写入方据此判断自己的字节是否会进入即将关闭的报告（见 counter.Add）
		e.drainTag.Store(g)
		up := e.up.Swap(0)
		down := e.down.Swap(0)
		if up == 0 && down == 0 && len(e.ips) == 0 && len(e.dests) == 0 {
			e.idle++
			if e.idle >= idleRoundsBeforeEvict && c.claimIdle(e) {
				e.dead.Store(true)
				delete(c.users, email)
				// 标记回收后再取一次残留，与 counter.Add 配合保证字节不丢不重
				if ru, rd := e.up.Swap(0), e.down.Swap(0); ru != 0 || rd != 0 {
					items = append(items, item{email: email, up: ru, down: rd})
				}
				continue
			}
			cands = append(cands, cand{email, e.idle})
			continue
		}
		e.idle = 0
		cands = append(cands, cand{email, 0})
		items = append(items, item{email: email, up: up, down: down, ips: e.ips, dests: e.dests})
		e.ips = make(map[string]struct{}, 2)
		e.dests = make(map[destKey]int, 8)
	}
	// 新周期：所有条目先视为未活跃，需要名额时最久空闲的优先让出
	sort.Slice(cands, func(i, j int) bool { return cands[i].idle > cands[j].idle })
	c.evictQ = c.evictQ[:0]
	for _, cd := range cands {
		c.evictQ = append(c.evictQ, cd.email)
	}
	c.totalDests = 0
	c.mu.Unlock()

	merged := make(map[string]int, len(items))
	reports := make([]UserReport, 0, len(items))
	for _, it := range items {
		uid, ok := 0, false
		if c.resolveUID != nil {
			uid, ok = c.resolveUID(it.email)
		}
		if !ok {
			continue
		}
		if i, dup := merged[it.email]; dup {
			// 同一用户的残留与本周期数据合并
			reports[i].Up += it.up
			reports[i].Down += it.down
			continue
		}
		r := UserReport{
			UID:   uid,
			Up:    it.up,
			Down:  it.down,
			IPs:   make([]string, 0, len(it.ips)),
			Dests: topDests(it.dests, c.maxDests),
		}
		for ip := range it.ips {
			r.IPs = append(r.IPs, ip)
		}
		sort.Strings(r.IPs)
		merged[it.email] = len(reports)
		reports = append(reports, r)
	}
	sort.Slice(reports, func(i, j int) bool { return reports[i].UID < reports[j].UID })
	return mergeByUID(reports)
}

// mergeByUID 合并同一 uid 的多条记录（理论上不会出现，防御性处理）
func mergeByUID(rs []UserReport) []UserReport {
	if len(rs) < 2 {
		return rs
	}
	out := rs[:1]
	for _, r := range rs[1:] {
		last := &out[len(out)-1]
		if last.UID != r.UID {
			out = append(out, r)
			continue
		}
		last.Up += r.Up
		last.Down += r.Down
		seen := make(map[string]struct{}, len(last.IPs))
		for _, ip := range last.IPs {
			seen[ip] = struct{}{}
		}
		for _, ip := range r.IPs {
			if _, ok := seen[ip]; !ok {
				last.IPs = append(last.IPs, ip)
			}
		}
		sort.Strings(last.IPs)
		last.Dests = append(last.Dests, r.Dests...)
	}
	return out
}

func topDests(m map[destKey]int, limit int) []Dest {
	ds := make([]Dest, 0, len(m))
	for k, n := range m {
		ds = append(ds, Dest{Host: k.host, Port: k.port, Network: k.network, Conns: n})
	}
	sort.Slice(ds, func(i, j int) bool {
		if ds[i].Conns != ds[j].Conns {
			return ds[i].Conns > ds[j].Conns
		}
		if ds[i].Host != ds[j].Host {
			return ds[i].Host < ds[j].Host
		}
		if ds[i].Port != ds[j].Port {
			return ds[i].Port < ds[j].Port
		}
		return ds[i].Network < ds[j].Network
	})
	if limit > 0 && len(ds) > limit {
		ds = ds[:limit]
	}
	return ds
}

// counter 审计字节计数器。条目被回收后自动重新获取，避免长连接计数丢失；
// 创建时没有名额的计数器在之后有名额时（每个周期最多尝试一次）开始计数。
type counter struct {
	c       *Collector
	email   string
	ip      string
	up      bool
	e       atomic.Pointer[userEntry]
	failGen atomic.Uint64 // 上次获取条目失败时的周期序号+1，同一周期内不再重试
}

var _ stats.Counter = (*counter)(nil)

// testHookAfterDrainWait 仅测试使用：counter.Add 在周期切换后等完 Snapshot、检查残留之前调用
var testHookAfterDrainWait func()

// testHookAfterMark 仅测试使用：在 counter.Add 标记活跃之后、累加字节之前调用，用于构造确定的交错顺序
var testHookAfterMark func()

// testHookEvicting 仅测试使用：evictIdleLocked 标记条目回收之后、取走残留之前调用（此时持有 mu）
var testHookEvicting func()

func (t *counter) pick(e *userEntry) *atomic.Int64 {
	if t.up {
		return &e.up
	}
	return &e.down
}

// current 返回当前有效条目，已被回收或尚未获得名额时重新获取（无名额时为 nil）
func (t *counter) current() *userEntry {
	e := t.e.Load()
	if e != nil && !e.dead.Load() {
		t.c.markActive(e)
		return e
	}
	g := t.c.tag()
	if t.failGen.Load() == g {
		return nil
	}
	e = t.c.entry(t.email, t.ip)
	if e == nil {
		t.failGen.Store(g)
		return nil
	}
	t.e.Store(e)
	return e
}

func (t *counter) Add(delta int64) int64 {
	for {
		g := t.c.tag()
		if e := t.e.Load(); e != nil && e.drainTag.Load() < g {
			// 周期刚切换、Snapshot 还没取走这个条目：等它取完再记，
			// 否则字节会进入即将关闭的报告，而活跃标记却记在新周期（白占新周期名额）
			t.c.waitDrain()
		}
		e := t.current()
		if e == nil {
			return 0
		}
		if testHookAfterMark != nil {
			testHookAfterMark()
		}
		v := t.pick(e)
		r := v.Add(delta)
		if !e.dead.Load() {
			if t.c.tag() != g {
				// 累加期间周期切换。等进行中的 Snapshot 取完后看条目里是否还有字节：
				//   - 没有：这次的字节已进入周期 g 的报告（与标记一致），不在新周期占名额；
				//   - 有：字节留在条目里属于新周期，在新周期标记，避免条目有字节却被当作空闲让出名额。
				// 字节始终留在条目里，不先取出：即使这期间条目被回收，回收方的二次 Swap 也会把它们存进 carry，字节不丢。
				t.c.waitDrain()
				if testHookAfterDrainWait != nil {
					testHookAfterDrainWait()
				}
				if v.Load() != 0 {
					t.c.markActive(e)
				}
			}
			return r
		}
		// 条目在累加期间被回收：先等回收方（持有 mu）把已有字节存进 carry，再迁移之后写入的残留。
		// 不等的话可能抢在回收方的二次 Swap 之前把字节取走，名额已被占满时重新取条目失败，字节就丢了。
		t.c.waitDrain()
		if delta = v.Swap(0); delta == 0 {
			return r
		}
	}
}

// waitDrain 等待进行中的 Snapshot（持有 mu 取走字节）结束。只在周期边界附近调用。
func (c *Collector) waitDrain() {
	c.mu.Lock()
	c.mu.Unlock() //nolint:staticcheck // 仅用于等待
}

func (t *counter) Value() int64 {
	if e := t.current(); e != nil {
		return t.pick(e).Load()
	}
	return 0
}

func (t *counter) Set(n int64) int64 {
	if e := t.current(); e != nil {
		return t.pick(e).Swap(n)
	}
	return 0
}

// TeeCounter 把增量同时记到主计数器和审计计数器；Value/Set 只作用于主计数器，
// 因此不影响原有流量上报和清零逻辑。
type TeeCounter struct {
	stats.Counter
	Audit stats.Counter
}

func (t *TeeCounter) Add(delta int64) int64 {
	t.Audit.Add(delta)
	return t.Counter.Add(delta)
}
