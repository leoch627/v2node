package audit

import (
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xtls/xray-core/features/stats"
)

type destKey struct {
	host    string
	port    uint32
	network string
}

type userEntry struct {
	up   atomic.Int64
	down atomic.Int64
	dead atomic.Bool
	// 以下字段由 Collector.mu 保护
	ips   map[string]struct{}
	dests map[destKey]int
	idle  int
}

// Collector 单个节点（tag）的审计数据采集器
type Collector struct {
	mu           sync.Mutex
	users        map[string]*userEntry // key: 用户 email（tag|uuid）
	totalDests   int
	maxUsers     int
	maxIPs       int
	maxDests     int // 上报时每用户截断数
	maxDestTrack int // 周期内每用户跟踪数
	resolveUID   func(email string) (int, bool)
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
	}
}

// entryLocked 获取或创建用户条目，超过用户数上限时返回 nil。调用方需持有 mu。
func (c *Collector) entryLocked(email string) *userEntry {
	if e, ok := c.users[email]; ok {
		return e
	}
	if len(c.users) >= c.maxUsers {
		return nil
	}
	e := &userEntry{
		ips:   make(map[string]struct{}, 2),
		dests: make(map[destKey]int, 8),
	}
	c.users[email] = e
	return e
}

func (c *Collector) entry(email string) *userEntry {
	c.mu.Lock()
	e := c.entryLocked(email)
	c.mu.Unlock()
	return e
}

// Conn 一条连接的审计句柄，提供上下行计数器
type Conn struct {
	Up   stats.Counter
	Down stats.Counter
}

// OnConnect 记录用户新连接及来源 IP，返回该连接的字节计数器。超过用户数上限时返回 nil。
func (c *Collector) OnConnect(email string, ip net.IP) *Conn {
	c.mu.Lock()
	e := c.entryLocked(email)
	if e == nil {
		c.mu.Unlock()
		return nil
	}
	if ip != nil {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		s := ip.String()
		if _, ok := e.ips[s]; !ok && len(e.ips) < c.maxIPs {
			e.ips[s] = struct{}{}
		}
	}
	c.mu.Unlock()
	up := &counter{c: c, email: email, up: true}
	up.e.Store(e)
	down := &counter{c: c, email: email}
	down.e.Store(e)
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
	type item struct {
		email string
		up    int64
		down  int64
		ips   map[string]struct{}
		dests map[destKey]int
	}
	items := make([]item, 0, len(c.users))
	for email, e := range c.users {
		up := e.up.Swap(0)
		down := e.down.Swap(0)
		if up == 0 && down == 0 && len(e.ips) == 0 && len(e.dests) == 0 {
			e.idle++
			if e.idle >= idleRoundsBeforeEvict {
				e.dead.Store(true)
				delete(c.users, email)
				// 标记回收后再取一次残留，与 counter.Add 配合保证字节不丢不重
				if ru, rd := e.up.Swap(0), e.down.Swap(0); ru != 0 || rd != 0 {
					items = append(items, item{email: email, up: ru, down: rd})
				}
			}
			continue
		}
		e.idle = 0
		items = append(items, item{email: email, up: up, down: down, ips: e.ips, dests: e.dests})
		e.ips = make(map[string]struct{}, 2)
		e.dests = make(map[destKey]int, 8)
	}
	c.totalDests = 0
	c.mu.Unlock()

	reports := make([]UserReport, 0, len(items))
	for _, it := range items {
		uid, ok := 0, false
		if c.resolveUID != nil {
			uid, ok = c.resolveUID(it.email)
		}
		if !ok {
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

// counter 审计字节计数器。条目被回收后自动重新获取，避免长连接计数丢失。
type counter struct {
	c     *Collector
	email string
	up    bool
	e     atomic.Pointer[userEntry]
}

var _ stats.Counter = (*counter)(nil)

func (t *counter) pick(e *userEntry) *atomic.Int64 {
	if t.up {
		return &e.up
	}
	return &e.down
}

// current 返回当前有效条目，已被回收时重新获取（超过用户上限时为 nil）
func (t *counter) current() *userEntry {
	e := t.e.Load()
	if e == nil || e.dead.Load() {
		e = t.c.entry(t.email)
		if e == nil {
			return nil
		}
		t.e.Store(e)
	}
	return e
}

func (t *counter) Add(delta int64) int64 {
	for {
		e := t.current()
		if e == nil {
			return 0
		}
		v := t.pick(e)
		r := v.Add(delta)
		if !e.dead.Load() {
			return r
		}
		// 条目在累加期间被回收：把残留迁移到新条目（与 Snapshot 的二次 Swap 互斥计数）
		if delta = v.Swap(0); delta == 0 {
			return r
		}
	}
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
