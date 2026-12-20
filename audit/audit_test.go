package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wyx2685/v2node/conf"
	"github.com/xtls/xray-core/features/stats"
)

func uidResolver(m map[string]int) func(string) (int, bool) {
	return func(email string) (int, bool) {
		uid, ok := m[email]
		return uid, ok
	}
}

func testConfig() Config {
	return Config{
		Endpoint:        "http://example.invalid",
		Token:           "secret",
		Interval:        60 * time.Second,
		MaxDestsPerUser: 3,
		MaxUsers:        2,
		MaxIPsPerUser:   2,
		Timeout:         2 * time.Second,
	}
}

func TestNormalize(t *testing.T) {
	if _, ok := Normalize(nil); ok {
		t.Fatal("nil config should be disabled")
	}
	if _, ok := Normalize(&conf.AuditConfig{Enable: false, Endpoint: "x"}); ok {
		t.Fatal("Enable=false should be disabled")
	}
	if _, ok := Normalize(&conf.AuditConfig{Enable: true}); ok {
		t.Fatal("empty endpoint should be disabled")
	}
	c, ok := Normalize(&conf.AuditConfig{Enable: true, Endpoint: "http://a", Interval: 3})
	if !ok {
		t.Fatal("should be enabled")
	}
	if c.Interval != MinInterval*time.Second || c.MaxDestsPerUser != DefaultMaxDestsPerUser ||
		c.MaxUsers != DefaultMaxUsers || c.MaxIPsPerUser != DefaultMaxIPsPerUser {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.Timeout > c.Interval/2 {
		t.Fatalf("timeout should be capped to half interval: %v", c.Timeout)
	}
}

func TestDisabledIsNoop(t *testing.T) {
	Init(nil)
	if Enabled() {
		t.Fatal("should be disabled")
	}
	if Register("tag", nil) != nil {
		t.Fatal("Register should return nil when disabled")
	}
	if Get("tag") != nil {
		t.Fatal("Get should return nil when disabled")
	}

	Init(&conf.AuditConfig{Enable: true, Endpoint: "http://a"})
	defer Init(nil)
	c := Register("tag", nil)
	if c == nil || Get("tag") != c {
		t.Fatal("collector should be registered when enabled")
	}
	Init(nil)
	if Get("tag") != nil {
		t.Fatal("disabling should drop collectors")
	}
}

func TestCollectAggregate(t *testing.T) {
	c := NewCollector(testConfig(), uidResolver(map[string]int{"t|a": 1, "t|b": 2}))

	c1 := c.OnConnect("t|a", net.ParseIP("1.2.3.4"))
	c2 := c.OnConnect("t|a", net.ParseIP("::ffff:1.2.3.4")) // 映射地址归一为 IPv4
	c3 := c.OnConnect("t|a", net.ParseIP("240e::1"))
	_ = c.OnConnect("t|a", net.ParseIP("5.6.7.8")) // 超过 MaxIPsPerUser=2，被丢弃
	c1.Up.Add(100)
	c2.Up.Add(50)
	c3.Down.Add(1000)

	b := c.OnConnect("t|b", nil)
	b.Down.Add(7)
	// MaxUsers=2：第 3 个用户本周期不计数（计数器可用但不累加）
	over := c.OnConnect("t|c", nil)
	over.Up.Add(99)
	if c.UserCount() != 2 {
		t.Fatal("MaxUsers=2 should not track 3rd user this period")
	}

	for i := 0; i < 5; i++ {
		c.OnDest("t|a", "WWW.Google.com", 443, "tcp")
	}
	for i := 0; i < 3; i++ {
		c.OnDest("t|a", "1.1.1.1", 53, "udp")
	}
	c.OnDest("t|a", "b.com", 443, "tcp")
	c.OnDest("t|a", "a.com", 443, "tcp")
	c.OnDest("t|a", "", 443, "tcp") // 空 host 忽略

	rs := c.Snapshot()
	if len(rs) != 2 {
		t.Fatalf("want 2 users, got %d: %+v", len(rs), rs)
	}
	a := rs[0]
	if a.UID != 1 || a.Up != 150 || a.Down != 1000 {
		t.Fatalf("bad user a: %+v", a)
	}
	if len(a.IPs) != 2 || a.IPs[0] != "1.2.3.4" || a.IPs[1] != "240e::1" {
		t.Fatalf("bad ips: %v", a.IPs)
	}
	// 按 conns 降序、截断到 3，同 conns 按 host 排序
	want := []Dest{
		{Host: "www.google.com", Port: 443, Network: "tcp", Conns: 5},
		{Host: "1.1.1.1", Port: 53, Network: "udp", Conns: 3},
		{Host: "a.com", Port: 443, Network: "tcp", Conns: 1},
	}
	if len(a.Dests) != len(want) {
		t.Fatalf("bad dests: %+v", a.Dests)
	}
	for i := range want {
		if a.Dests[i] != want[i] {
			t.Fatalf("dest %d: want %+v got %+v", i, want[i], a.Dests[i])
		}
	}
	if rs[1].UID != 2 || rs[1].Down != 7 || len(rs[1].IPs) != 0 || rs[1].Dests == nil {
		t.Fatalf("bad user b: %+v", rs[1])
	}

	// 周期清零：老连接继续计数进入新周期
	c1.Up.Add(10)
	rs = c.Snapshot()
	if len(rs) != 1 || rs[0].UID != 1 || rs[0].Up != 10 || rs[0].Down != 0 || len(rs[0].IPs) != 0 {
		t.Fatalf("second period wrong: %+v", rs)
	}
}

func TestSnapshotDropsUnknownUIDAndEvictsIdle(t *testing.T) {
	c := NewCollector(testConfig(), uidResolver(map[string]int{"t|a": 1}))
	ghost := c.OnConnect("t|ghost", nil)
	ghost.Up.Add(1)
	a := c.OnConnect("t|a", nil)
	a.Up.Add(1)
	if rs := c.Snapshot(); len(rs) != 1 || rs[0].UID != 1 {
		t.Fatalf("unknown uid should be dropped: %+v", rs)
	}
	for i := 0; i < idleRoundsBeforeEvict; i++ {
		c.Snapshot()
	}
	if n := c.UserCount(); n != 0 {
		t.Fatalf("idle users should be evicted, still %d", n)
	}
	// 被回收后旧连接继续计数，不丢数据
	a.Down.Add(42)
	rs := c.Snapshot()
	if len(rs) != 1 || rs[0].Down != 42 {
		t.Fatalf("evicted entry should be recreated: %+v", rs)
	}
}

func TestDestTrackingBounded(t *testing.T) {
	cfg := testConfig()
	cfg.MaxDestsPerUser = 1
	c := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1}))
	for i := 0; i < minDestTrack*3; i++ {
		c.OnDest("t|a", fmt.Sprintf("h%d.com", i), 443, "tcp")
	}
	c.mu.Lock()
	n := len(c.users["t|a"].dests)
	c.mu.Unlock()
	if n != minDestTrack {
		t.Fatalf("dest tracking should be capped at %d, got %d", minDestTrack, n)
	}
	rs := c.Snapshot()
	if len(rs[0].Dests) != 1 {
		t.Fatalf("report should be truncated to 1: %d", len(rs[0].Dests))
	}
}

func TestTeeCounter(t *testing.T) {
	var primary, audit atomic.Int64
	p := &fakeCounter{v: &primary}
	tc := &TeeCounter{Counter: p, Audit: &fakeCounter{v: &audit}}
	tc.Add(10)
	tc.Add(5)
	if primary.Load() != 15 || audit.Load() != 15 {
		t.Fatalf("tee add failed: %d %d", primary.Load(), audit.Load())
	}
	// Set/Value 只作用于主计数器（原有上报清零逻辑不受影响）
	if old := tc.Set(0); old != 15 || audit.Load() != 15 || tc.Value() != 0 {
		t.Fatalf("set should only touch primary")
	}
}

type fakeCounter struct{ v *atomic.Int64 }

func (f *fakeCounter) Value() int64      { return f.v.Load() }
func (f *fakeCounter) Set(n int64) int64 { return f.v.Swap(n) }
func (f *fakeCounter) Add(d int64) int64 { return f.v.Add(d) }

var _ stats.Counter = (*fakeCounter)(nil)

func TestConcurrentCollect(t *testing.T) {
	c := NewCollector(Config{MaxDestsPerUser: 10}, uidResolver(map[string]int{"t|a": 1}))
	var wg sync.WaitGroup
	var total atomic.Int64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				for _, r := range c.Snapshot() {
					total.Add(r.Up)
				}
			}
		}
	}()
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				conn := c.OnConnect("t|a", net.IPv4(10, 0, 0, byte(i)))
				conn.Up.Add(1)
				c.OnDest("t|a", "x.com", 443, "tcp")
			}
		}(i)
	}
	wg.Wait()
	close(stop)
	<-done
	for _, r := range c.Snapshot() {
		total.Add(r.Up)
	}
	if total.Load() != 8000 {
		t.Fatalf("lost bytes: %d", total.Load())
	}
}

type fakeApplier struct {
	mu      sync.Mutex
	calls   []Limit
	expired int
	known   map[int]bool
}

func (f *fakeApplier) SetDynamicSpeedLimitByUID(uid, mbps int, expire time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.known[uid] {
		return fmt.Errorf("not found")
	}
	var e int64
	if !expire.IsZero() {
		e = expire.Unix()
	}
	f.calls = append(f.calls, Limit{UID: uid, SpeedMbps: mbps, Expire: e})
	return nil
}

func (f *fakeApplier) ExpireDynamicSpeedLimits() {
	f.mu.Lock()
	f.expired++
	f.mu.Unlock()
}

func TestReportPayloadAndApplyLimits(t *testing.T) {
	now := time.Unix(1765900000, 0)
	var got Payload
	var auth, ctype string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		ctype = r.Header.Get("Content-Type")
		if r.Method != http.MethodPost {
			t.Errorf("method %s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode: %v", err)
		}
		_, _ = w.Write([]byte(`{"limits":[
			{"uid":1,"speed_mbps":20,"expire":1765986400},
			{"uid":2,"speed_mbps":0,"expire":0},
			{"uid":3,"speed_mbps":5,"expire":0},
			{"uid":1,"speed_mbps":10,"expire":1000},
			{"uid":99,"speed_mbps":10,"expire":1765986400},
			{"uid":4,"speed_mbps":-1,"expire":1765986400}
		]}`))
	}))
	defer srv.Close()

	cfg := testConfig()
	cfg.Endpoint = srv.URL
	col := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1}))
	conn := col.OnConnect("t|a", net.ParseIP("1.2.3.4"))
	conn.Up.Add(1048576)
	conn.Down.Add(9437184)
	col.OnDest("t|a", "www.google.com", 443, "tcp")

	ap := &fakeApplier{known: map[int]bool{1: true, 2: true, 3: true, 4: true}}
	r := &Reporter{Collector: col, NodeID: 12, NodeType: "vless", Config: cfg, Applier: ap, Client: srv.Client(), Now: func() time.Time { return now }}
	n, err := r.Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer secret" || ctype != "application/json" {
		t.Fatalf("headers: %q %q", auth, ctype)
	}
	if got.NodeID != 12 || got.NodeType != "vless" || got.Ts != now.Unix() || got.Interval != 60 {
		t.Fatalf("payload header: %+v", got)
	}
	if len(got.Users) != 1 || got.Users[0].UID != 1 || got.Users[0].Up != 1048576 || got.Users[0].Down != 9437184 ||
		len(got.Users[0].IPs) != 1 || got.Users[0].IPs[0] != "1.2.3.4" ||
		len(got.Users[0].Dests) != 1 || got.Users[0].Dests[0] != (Dest{Host: "www.google.com", Port: 443, Network: "tcp", Conns: 1}) {
		t.Fatalf("payload users: %+v", got.Users)
	}
	if ap.expired != 1 {
		t.Fatalf("expire sweep should run once, got %d", ap.expired)
	}
	want := []Limit{
		{UID: 1, SpeedMbps: 20, Expire: 1765986400},
		{UID: 2, SpeedMbps: 0, Expire: 0},
		{UID: 3, SpeedMbps: 5, Expire: now.Add(defaultLimitDuration).Unix()},
		{UID: 1, SpeedMbps: 0, Expire: 0}, // 已过期 => 解除
	}
	if n != len(want) || len(ap.calls) != len(want) {
		t.Fatalf("applied %d, calls %+v", n, ap.calls)
	}
	for i := range want {
		if ap.calls[i] != want[i] {
			t.Fatalf("call %d: want %+v got %+v", i, want[i], ap.calls[i])
		}
	}
}

func TestReportPayloadJSONShape(t *testing.T) {
	p := Payload{NodeID: 1, NodeType: "vless", Ts: 2, Interval: 60, Users: []UserReport{{UID: 3, IPs: []string{}, Dests: []Dest{}}}}
	b, _ := json.Marshal(p)
	const want = `{"node_id":1,"node_type":"vless","ts":2,"interval":60,"users":[{"uid":3,"up":0,"down":0,"ips":[],"dests":[]}]}`
	if string(b) != want {
		t.Fatalf("json shape:\n got %s\nwant %s", b, want)
	}
	// 空周期也要上报（便于下发/解除限速），users 为 [] 而不是 null
	col := NewCollector(testConfig(), nil)
	r := &Reporter{Collector: col, Config: testConfig()}
	b, _ = json.Marshal(r.BuildPayload())
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, ok := m["users"].([]any); !ok {
		t.Fatalf("users should be array: %s", b)
	}
}

func TestReportEndpointFailures(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"status":  func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"badjson": func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("{oops")) },
		"slow": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(time.Second):
			case <-r.Context().Done():
			}
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			cfg := testConfig()
			cfg.Endpoint = srv.URL
			cfg.Timeout = 200 * time.Millisecond
			col := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1}))
			col.OnConnect("t|a", nil).Up.Add(5)
			ap := &fakeApplier{known: map[int]bool{1: true}}
			r := &Reporter{Collector: col, Config: cfg, Applier: ap, Client: srv.Client()}
			start := time.Now()
			if _, err := r.Report(context.Background()); err == nil {
				t.Fatal("expected error")
			}
			if time.Since(start) > 900*time.Millisecond {
				t.Fatal("timeout not honored")
			}
			if len(ap.calls) != 0 {
				t.Fatal("no limits should be applied on failure")
			}
			// 失败周期的数据被丢弃，不会无限累积
			if rs := col.Snapshot(); len(rs) != 0 {
				t.Fatalf("failed period should be dropped: %+v", rs)
			}
		})
	}
	// 连接被拒绝
	cfg := testConfig()
	cfg.Endpoint = "http://127.0.0.1:1"
	r := &Reporter{Collector: NewCollector(cfg, nil), Config: cfg}
	if _, err := r.Report(context.Background()); err == nil {
		t.Fatal("expected error for refused connection")
	}
}

// 名额按本周期活跃用户计算：空闲用户让出名额，等待中的连接在有名额后开始计数，条目总数不超过上限
func TestCapCountsActiveUsersAndLazyCounters(t *testing.T) {
	c := NewCollector(testConfig(), uidResolver(map[string]int{"t|a": 1, "t|b": 2, "t|c": 3, "t|d": 4}))
	a := c.OnConnect("t|a", nil)
	b := c.OnConnect("t|b", nil)
	a.Up.Add(1)
	b.Up.Add(1)
	// 本周期已满：c 的长连接暂不计数
	cc := c.OnConnect("t|c", net.ParseIP("9.9.9.9"))
	cc.Up.Add(100)
	if rs := c.Snapshot(); len(rs) != 2 {
		t.Fatalf("want a,b only: %+v", rs)
	}
	// 新周期：a 仍活跃，b 空闲（未达回收轮数，仍占条目）；c 的已有连接拿到 b 让出的名额开始计数
	a.Up.Add(1)
	cc.Up.Add(5)
	if n := c.UserCount(); n > 2 {
		t.Fatalf("entries must stay bounded by MaxUsers, got %d", n)
	}
	// 本周期 a、c 活跃，已满：d 不计数
	d := c.OnConnect("t|d", nil)
	d.Down.Add(7)
	rs := c.Snapshot()
	if len(rs) != 2 || rs[0].UID != 1 || rs[1].UID != 3 || rs[1].Up != 5 {
		t.Fatalf("c should be counted after slot freed: %+v", rs)
	}
	if len(rs[1].IPs) != 1 || rs[1].IPs[0] != "9.9.9.9" {
		t.Fatalf("lazy entry should record source ip: %+v", rs[1])
	}
	// 再下一周期：d 的连接也能拿到名额；被让出名额的 b 的连接继续计数时同样可回来
	d.Down.Add(3)
	b.Down.Add(4) // a、c 本周期空闲，b 可以拿回名额
	rs = c.Snapshot()
	got := map[int]int64{}
	for _, r := range rs {
		got[r.UID] = r.Up + r.Down
	}
	if got[4] != 3 || got[2] != 4 {
		t.Fatalf("d/b should be counted: %+v", rs)
	}
	if n := c.UserCount(); n > 2 {
		t.Fatalf("entries must stay bounded by MaxUsers, got %d", n)
	}
}

// 无名额时计数器每个周期最多尝试获取一次条目（热路径不反复加锁）
func TestLazyCounterRetriesOncePerPeriod(t *testing.T) {
	cfg := testConfig()
	cfg.MaxUsers = 1
	c := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1, "t|b": 2}))
	a := c.OnConnect("t|a", nil)
	b := c.OnConnect("t|b", nil)
	for i := 0; i < 10; i++ {
		a.Up.Add(1)
		b.Up.Add(1)
	}
	bc := b.Up.(*counter)
	if bc.e.Load() != nil || bc.failGen.Load() != c.tag() {
		t.Fatal("b should be waiting for a slot this period")
	}
	rs := c.Snapshot()
	if len(rs) != 1 || rs[0].UID != 1 || rs[0].Up != 10 {
		t.Fatalf("%+v", rs)
	}
}

func TestInsecureEndpoint(t *testing.T) {
	cases := map[string]bool{
		"https://a.example.com/api": false,
		"HTTPS://a.example.com/api": false,
		"http://a.example.com/api":  true,
		"http://10.0.0.2:8080/api":  true,
		"http://127.0.0.1:8080/api": false,
		"http://localhost:8080/api": false,
		"http://[::1]:8080/api":     false,
		"://bad":                    true,
	}
	for in, want := range cases {
		if got := InsecureEndpoint(in); got != want {
			t.Errorf("%s: want %v got %v", in, want, got)
		}
	}
}

func TestTimeoutClamped(t *testing.T) {
	c, _ := Normalize(&conf.AuditConfig{Enable: true, Endpoint: "https://x", Interval: 600, Timeout: 300})
	if c.Timeout != MaxTimeout*time.Second {
		t.Fatalf("timeout should be capped at %ds: %v", MaxTimeout, c.Timeout)
	}
}

// 周期切换发生在“标记活跃”与“累加字节”之间（MaxUsers=1）：字节记入新周期的条目必须在新周期仍视为活跃，
// 新用户不能抢走其名额；计数与标记属于同一周期，名额统计不会错乱。
func TestActivityFollowsBytesAcrossSnapshot(t *testing.T) {
	cfg := testConfig()
	cfg.MaxUsers = 1
	c := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1, "t|b": 2}))
	a := c.OnConnect("t|a", nil)
	a.Up.Add(1)
	if rs := c.Snapshot(); len(rs) != 1 || rs[0].Up != 1 {
		t.Fatalf("%+v", rs)
	}
	var mid []UserReport
	testHookAfterMark = func() {
		testHookAfterMark = nil
		mid = c.Snapshot() // a 已在旧周期标记活跃，字节将落入新周期
	}
	defer func() { testHookAfterMark = nil }()
	a.Up.Add(5)
	if len(mid) != 0 {
		t.Fatalf("bytes must not be in the old period: %+v", mid)
	}
	if c.activeCount() != 1 || c.users["t|a"].activeTag.Load() != c.tag() {
		t.Fatalf("a must be active in the new period (count=%d)", c.activeCount())
	}
	b := c.OnConnect("t|b", nil)
	b.Up.Add(7)
	if c.UserCount() != 1 || c.activeCount() != 1 {
		t.Fatalf("users=%d active=%d", c.UserCount(), c.activeCount())
	}
	rs := c.Snapshot()
	if len(rs) != 1 || rs[0].UID != 1 || rs[0].Up != 5 {
		t.Fatalf("%+v", rs)
	}
}

// 写入方先标记活跃、新用户再申请名额：新用户被拒绝，活跃条目不被回收
func TestEvictionSkipsEntryMarkedBeforeAdmission(t *testing.T) {
	cfg := testConfig()
	cfg.MaxUsers = 1
	c := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1, "t|b": 2}))
	a := c.OnConnect("t|a", nil)
	c.Snapshot()
	var b *Conn
	testHookAfterMark = func() {
		testHookAfterMark = nil
		b = c.OnConnect("t|b", nil)
	}
	defer func() { testHookAfterMark = nil }()
	a.Up.Add(4)
	b.Up.Add(9)
	if c.UserCount() != 1 || c.activeCount() != 1 {
		t.Fatalf("users=%d active=%d", c.UserCount(), c.activeCount())
	}
	rs := c.Snapshot()
	if len(rs) != 1 || rs[0].UID != 1 || rs[0].Up != 4 {
		t.Fatalf("%+v", rs)
	}
}

// 回收已选中条目之后，旧写入方的迟到标记不得复活条目或占用活跃计数
func TestLateMarkAfterEvictionIgnored(t *testing.T) {
	cfg := testConfig()
	cfg.MaxUsers = 1
	c := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1, "t|b": 2}))
	a := c.OnConnect("t|a", nil)
	ea := a.Up.(*counter).e.Load()
	c.Snapshot()
	b := c.OnConnect("t|b", nil) // a 本周期空闲，被让出名额
	if !ea.dead.Load() || ea.activeTag.Load() != evictedTag {
		t.Fatal("a should be evicted")
	}
	c.markActive(ea) // 迟到的标记
	if c.activeCount() != 1 {
		t.Fatalf("late mark counted: %d", c.activeCount())
	}
	a.Up.Add(3) // a 无名额：本周期不计数
	b.Up.Add(2)
	rs := c.Snapshot()
	if len(rs) != 1 || rs[0].UID != 2 || rs[0].Up != 2 {
		t.Fatalf("%+v", rs)
	}
}

// 上行写入方读到旧周期后暂停，期间周期切换、下行写入方在新周期标记并计数：
// 上行不得用旧周期标记覆盖新标记再重复计数，第二个用户仍能获得名额（MaxUsers=2）
func TestMarkActiveStaleTagNotOverwrite(t *testing.T) {
	cfg := testConfig()
	cfg.MaxUsers = 2
	c := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1, "t|b": 2}))
	a := c.OnConnect("t|a", nil)
	ea := a.Up.(*counter).e.Load()
	testHookMarkActive = func() {
		testHookMarkActive = nil
		c.Snapshot()     // 周期切换
		c.markActive(ea) // 下行在新周期标记并计数
	}
	defer func() { testHookMarkActive = nil }()
	c.markActive(ea) // 上行
	if n := c.activeCount(); n != 1 {
		t.Fatalf("entry counted %d times in one period", n)
	}
	if ea.activeTag.Load() != c.tag() {
		t.Fatal("newer tag overwritten by stale one")
	}
	b := c.OnConnect("t|b", nil)
	b.Up.Add(3)
	a.Up.Add(1)
	rs := c.Snapshot()
	if len(rs) != 2 {
		t.Fatalf("second user must be admitted: %+v", rs)
	}
}

// 周期切换之后、Snapshot 取走该条目之前写入的字节进入即将关闭的报告：
// 这些字节不得在新周期占名额，否则 MaxUsers=1 时新用户会被拒绝（评审指出的问题）。
func TestBytesDrainedIntoClosingReportDoNotReserveNewSlot(t *testing.T) {
	cfg := testConfig()
	cfg.MaxUsers = 1
	c := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1, "t|b": 2}))
	a := c.OnConnect("t|a", nil)
	ea := a.Up.(*counter).e.Load()
	a.Up.Add(1)

	var closing []UserReport
	done := make(chan struct{})
	old := c.tag()
	testHookAfterMark = func() {
		testHookAfterMark = nil
		testHookSnapshotAdvanced = func() {
			testHookSnapshotAdvanced = nil
			// 已切换周期、尚未取走 a：等写入方把字节累加进来
			for ea.up.Load() <= 1 {
				time.Sleep(time.Millisecond)
			}
		}
		go func() {
			closing = c.Snapshot()
			close(done)
		}()
		for c.tag() == old {
			time.Sleep(time.Millisecond)
		}
	}
	defer func() { testHookAfterMark, testHookSnapshotAdvanced = nil, nil }()
	a.Up.Add(5) // 读到旧周期，累加落在周期切换与取走之间
	<-done

	if len(closing) != 1 || closing[0].UID != 1 || closing[0].Up != 6 {
		t.Fatalf("closing report should hold all of a's bytes: %+v", closing)
	}
	if n := c.activeCount(); n != 0 {
		t.Fatalf("a has nothing left in the new period but holds %d slot(s)", n)
	}
	b := c.OnConnect("t|b", nil)
	b.Up.Add(7)
	rs := c.Snapshot()
	if len(rs) != 1 || rs[0].UID != 2 || rs[0].Up != 7 {
		t.Fatalf("b must get the free slot: %+v", rs)
	}
}

// 写入方读到新周期时 Snapshot 还没取走该条目：写入方等取走完成后再累加，
// 字节和活跃标记都属于新周期，不会把新周期标记配上已进入旧报告的字节。
func TestWriterInNewPeriodWaitsForDrain(t *testing.T) {
	cfg := testConfig()
	cfg.MaxUsers = 1
	c := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1}))
	a := c.OnConnect("t|a", nil)
	ea := a.Up.(*counter).e.Load()
	a.Up.Add(1)

	advanced := make(chan struct{})
	release := make(chan struct{})
	testHookSnapshotAdvanced = func() {
		testHookSnapshotAdvanced = nil
		close(advanced)
		<-release
	}
	defer func() { testHookSnapshotAdvanced = nil }()
	var closing []UserReport
	snapDone := make(chan struct{})
	go func() {
		closing = c.Snapshot()
		close(snapDone)
	}()
	<-advanced
	addDone := make(chan struct{})
	go func() {
		a.Up.Add(5)
		close(addDone)
	}()
	time.Sleep(50 * time.Millisecond)
	if v := ea.up.Load(); v != 1 {
		t.Fatalf("writer must wait for the drain, entry holds %d", v)
	}
	close(release)
	<-snapDone
	<-addDone

	if len(closing) != 1 || closing[0].Up != 1 {
		t.Fatalf("closing report: %+v", closing)
	}
	if c.activeCount() != 1 || ea.activeTag.Load() != c.tag() {
		t.Fatalf("a must be active in the new period (count=%d)", c.activeCount())
	}
	rs := c.Snapshot()
	if len(rs) != 1 || rs[0].Up != 5 {
		t.Fatalf("new period report: %+v", rs)
	}
}

// 写入方在 Snapshot 取走之后才累加（字节留在条目里），等取完之后、重新标记之前新用户抢走最后一个名额：
// 字节必须随回收存入 carry，在下一份报告里出现且只出现一次（评审指出的丢字节问题）。
func TestStrandedBytesSurviveSlotTakeover(t *testing.T) {
	cfg := testConfig()
	cfg.MaxUsers = 1
	c := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1, "t|b": 2}))
	a := c.OnConnect("t|a", nil)
	a.Up.Add(1)
	var first []UserReport
	var b *Conn
	testHookAfterMark = func() {
		testHookAfterMark = nil
		first = c.Snapshot() // 取走 a 之后 a 才累加
	}
	testHookAfterDrainWait = func() {
		testHookAfterDrainWait = nil
		b = c.OnConnect("t|b", nil) // a 尚未在新周期标记，名额被 b 拿走
	}
	defer func() { testHookAfterMark, testHookAfterDrainWait = nil, nil }()
	a.Up.Add(5)
	if b == nil {
		t.Fatal("hook not reached")
	}
	b.Up.Add(7)
	second := c.Snapshot()
	var aTotal, bTotal int64
	for _, r := range append(first, second...) {
		switch r.UID {
		case 1:
			aTotal += r.Up
		case 2:
			bTotal += r.Up
		}
	}
	if aTotal != 6 || bTotal != 7 {
		t.Fatalf("bytes lost or duplicated: a=%d b=%d first=%+v second=%+v", aTotal, bTotal, first, second)
	}
}

// 回收方已把条目标为回收、还没取走残留时，写入方累加后看到回收标记：
// 必须等回收方把字节存进 carry，不能抢先取走（名额已满时重新取条目会失败，字节就丢了）。
func TestEvictedBytesNotStolenBeforeEvictorSwap(t *testing.T) {
	cfg := testConfig()
	cfg.MaxUsers = 1
	c := NewCollector(cfg, uidResolver(map[string]int{"t|a": 1, "t|b": 2}))
	a := c.OnConnect("t|a", nil)
	a.Up.Add(1)
	var first []UserReport
	var b *Conn
	bDone := make(chan struct{})
	testHookAfterMark = func() {
		testHookAfterMark = nil
		first = c.Snapshot() // a 在旧周期已标记，取走 a 之后才累加
		evicting := make(chan struct{})
		resume := make(chan struct{})
		testHookEvicting = func() {
			testHookEvicting = nil
			close(evicting)
			<-resume
			// 给写入方留出时间走到回收标记检查；修复后它会在 waitDrain 处等 mu
			time.Sleep(50 * time.Millisecond)
		}
		go func() {
			b = c.OnConnect("t|b", nil) // a 本周期空闲，名额让给 b
			close(bDone)
		}()
		<-evicting
		close(resume)
	}
	defer func() { testHookAfterMark, testHookEvicting = nil, nil }()
	a.Up.Add(5)
	<-bDone
	if b == nil {
		t.Fatal("b did not get the slot")
	}
	b.Up.Add(7)
	second := c.Snapshot()
	var aTotal, bTotal int64
	for _, r := range append(first, second...) {
		switch r.UID {
		case 1:
			aTotal += r.Up
		case 2:
			bTotal += r.Up
		}
	}
	if aTotal != 6 || bTotal != 7 {
		t.Fatalf("bytes lost or duplicated: a=%d b=%d first=%+v second=%+v", aTotal, bTotal, first, second)
	}
}

func TestResolvePanelOverridesLocal(t *testing.T) {
	defer Init(nil)

	// 面板没下发、本地关闭：关闭
	Init(nil)
	if _, ok, _ := Resolve(nil); ok {
		t.Fatal("no config should be disabled")
	}

	// 面板下发、本地无配置：按面板开启
	cfg, ok, src := Resolve(&conf.AuditConfig{Enable: true, Endpoint: "https://p/ingest", Token: "pt", Interval: 30, MaxDestsPerUser: 20})
	if !ok || src != SourcePanel || cfg.Endpoint != "https://p/ingest" || cfg.Token != "pt" || cfg.Interval != 30*time.Second || cfg.MaxDestsPerUser != 20 {
		t.Fatalf("panel config not applied: %+v ok=%v src=%s", cfg, ok, src)
	}
	if cfg.Timeout != DefaultTimeout*time.Second || cfg.MaxUsers != DefaultMaxUsers {
		t.Fatalf("defaults not filled: %+v", cfg)
	}
	// 面板 enable=true 但缺地址：关闭
	if _, ok, _ := Resolve(&conf.AuditConfig{Enable: true}); ok {
		t.Fatal("panel config without endpoint should be disabled")
	}

	// 本地开启
	Init(&conf.AuditConfig{Enable: true, Endpoint: "https://l/ingest", Token: "lt", Timeout: 5, MaxUsers: 100})
	cfg, ok, src = Resolve(nil)
	if !ok || src != SourceLocal || cfg.Token != "lt" {
		t.Fatalf("local config not used: %+v", cfg)
	}
	// 面板覆盖同名字段，其余沿用本地
	cfg, ok, src = Resolve(&conf.AuditConfig{Enable: true, Token: "pt"})
	if !ok || src != SourcePanel || cfg.Token != "pt" || cfg.Endpoint != "https://l/ingest" || cfg.Timeout != 5*time.Second || cfg.MaxUsers != 100 {
		t.Fatalf("merge wrong: %+v", cfg)
	}
	// 面板强制关闭
	if _, ok, _ := Resolve(&conf.AuditConfig{Enable: false}); ok {
		t.Fatal("panel enable=false should force off")
	}
}

func TestRegisterWithEnablesWithoutLocal(t *testing.T) {
	Init(nil)
	defer Init(nil)
	if Enabled() {
		t.Fatal("should start disabled")
	}
	cfg, _, _ := Resolve(&conf.AuditConfig{Enable: true, Endpoint: "https://p"})
	c := RegisterWith("a", cfg, nil)
	RegisterWith("b", cfg, nil)
	if !Enabled() || Get("a") != c || Get("b") == nil {
		t.Fatal("panel-registered collectors should be active")
	}
	Unregister("a")
	if !Enabled() || Get("a") != nil {
		t.Fatal("unregister a only")
	}
	Unregister("b")
	Unregister("b") // 重复注销不影响计数
	if Enabled() {
		t.Fatal("should be disabled after all unregistered")
	}
}
