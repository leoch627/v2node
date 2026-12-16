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
	if c.OnConnect("t|c", nil) != nil {
		t.Fatal("MaxUsers=2 should reject 3rd user")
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
