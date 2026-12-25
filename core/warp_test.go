package core

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/conf"
	"github.com/xtls/xray-core/common/geodata"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/net/cnc"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/routing"
	routing_session "github.com/xtls/xray-core/features/routing/session"
	coreConf "github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/pipe"
	"google.golang.org/protobuf/proto"
)

func setVar[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// writeGeo 写一份只含 cn 的最小 geo 数据
func writeGeo(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	site, _ := proto.Marshal(&geodata.GeoSiteList{Entry: []*geodata.GeoSite{{
		Code: "CN", Domain: []*geodata.Domain{{Type: geodata.Domain_Domain, Value: "cn.test"}},
	}}})
	ip, _ := proto.Marshal(&geodata.GeoIPList{Entry: []*geodata.GeoIP{{
		Code: "CN", Cidr: []*geodata.CIDR{{Ip: []byte{203, 0, 113, 0}, Prefix: 24}},
	}}})
	for name, data := range map[string][]byte{"geosite.dat": site, "geoip.dat": ip} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XRAY_LOCATION_ASSET", dir)
}

func testNode(tag string, routes ...panel.Route) *panel.NodeInfo {
	return &panel.NodeInfo{Tag: tag, Common: &panel.CommonNode{Routes: routes}}
}

func startCore(t *testing.T, c *conf.Conf, infos ...*panel.NodeInfo) *V2Core {
	t.Helper()
	c.LogConfig = conf.LogConfig{Level: "error", Access: "none"}
	v := New(c)
	if err := v.Start(infos); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	return v
}

func routeOf(v *V2Core, inbound, target string) string {
	dest, _ := xnet.ParseDestination(target)
	ctx := session.ContextWithInbound(context.Background(), &session.Inbound{Tag: inbound})
	ctx = session.ContextWithOutbounds(ctx, []*session.Outbound{{Target: dest}})
	route, err := v.Server.GetFeature(routing.RouterType()).(routing.Router).PickRoute(routing_session.AsRoutingContext(ctx))
	if err != nil {
		return ""
	}
	return route.GetOutboundTag()
}

func TestWarpRuleOrder(t *testing.T) {
	writeGeo(t)
	setVar(t, &warpAccountPath, filepath.Join(t.TempDir(), "warp.json"))
	setVar(t, &warpTraceURL, "http://127.0.0.1:1")
	setVar(t, &warpRegisterURL, "http://127.0.0.1:1")
	socks := `{"tag":"landing","protocol":"socks","settings":{"address":"1.2.3.4","port":1080}}`
	v := startCore(t, &conf.Conf{},
		testNode("plain", panel.Route{Match: []string{"domain:bad.cn.test"}, Action: "block"}),
		testNode("landed",
			panel.Route{Match: []string{"domain:own.cn.test"}, Action: "route", ActionValue: &socks},
			panel.Route{Action: "default_out", ActionValue: &socks},
			panel.Route{Match: []string{"domain:late.test"}, Action: "block"}),
	)
	for _, c := range []struct{ inbound, target, want string }{
		{"plain", "tcp:www.cn.test:443", warpTag},
		{"plain", "tcp:203.0.113.9:443", warpTag},
		{"plain", "udp:203.0.113.9:443", warpTag},
		{"plain", "tcp:example.com:443", ""},
		{"plain", "tcp:1.1.1.1:443", ""},
		{"plain", "tcp:bad.cn.test:443", "block"},
		{"plain", "udp:203.0.113.9:53", "dns_out"},
		{"landed", "tcp:www.cn.test:443", warpTag},
		{"landed", "tcp:own.cn.test:443", "landing"},
		{"landed", "tcp:example.com:443", "landing"},
		{"landed", "tcp:late.test:443", "landing"},
	} {
		if got := routeOf(v, c.inbound, c.target); got != c.want {
			t.Errorf("%s %s: got %q, want %q", c.inbound, c.target, got, c.want)
		}
	}
}

func TestWarpOffWithoutGeoOrWhenDisabled(t *testing.T) {
	setVar(t, &geoAssetDir, t.TempDir())
	off := false
	cases := map[string]*conf.WarpConfig{"no geo files": nil, "disabled": {Enable: &off}}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if name == "disabled" {
				writeGeo(t)
			} else {
				t.Setenv("XRAY_LOCATION_ASSET", t.TempDir())
			}
			v := startCore(t, &conf.Conf{Warp: c}, testNode("plain"))
			if v.ohm.GetHandler(warpTag) != nil {
				t.Error("warp outbound should not exist")
			}
			if got := routeOf(v, "plain", "tcp:www.cn.test:443"); got != "" {
				t.Errorf("got %q", got)
			}
		})
	}
}

func newKey(t *testing.T) (private, public string) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(key.Bytes()), base64.StdEncoding.EncodeToString(key.PublicKey().Bytes())
}

// startFakeWarp 起一个 WireGuard 服务端，把隧道里的所有连接都转给 target
func startFakeWarp(t *testing.T, port int, serverKey, clientPub, target string) func() {
	t.Helper()
	raw := fmt.Sprintf(`{"log":{"loglevel":"none"},
		"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"wireguard","settings":{"secretKey":%q,"mtu":1280,
			"peers":[{"publicKey":%q,"allowedIPs":["172.16.0.2/32"]}]}}],
		"outbounds":[{"protocol":"freedom","settings":{"redirect":%q,"firewall":[{"action":"allow"}]}}]}`,
		port, serverKey, clientPub, target)
	config := &coreConf.Config{}
	if err := json.Unmarshal([]byte(raw), config); err != nil {
		t.Fatal(err)
	}
	built, err := config.Build()
	if err != nil {
		t.Fatal(err)
	}
	server, err := core.New(built)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	return func() { _ = server.Close() }
}

func freeUDPPort(t *testing.T) int {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// getVia 像用户流量一样经 warpOutbound 发一个请求，返回响应内容
func getVia(w *warpOutbound, addr string) string {
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dest, _ := xnet.ParseDestination("tcp:" + addr)
			ctx := session.ContextWithInbound(context.Background(), &session.Inbound{Tag: "plain"})
			ctx = session.ContextWithOutbounds(ctx, []*session.Outbound{{Target: dest}})
			ur, uw := pipe.New()
			dr, dw := pipe.New()
			go w.Dispatch(ctx, &transport.Link{Reader: ur, Writer: dw})
			return cnc.NewConnection(cnc.ConnectionInputMulti(uw), cnc.ConnectionOutputMulti(dr)), nil
		}}}
	resp, err := client.Get("http://" + addr + "/")
	if err != nil {
		return "error"
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func waitReady(t *testing.T, w *warpOutbound, want bool, timeout time.Duration) {
	t.Helper()
	for end := time.Now().Add(timeout); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if w.ready.Load() == want {
			return
		}
	}
	t.Fatalf("ready did not become %v", want)
}

// 注册 → 连通 → 断线回退 → 恢复 → 重载后不经过回退
func TestWarpLifecycle(t *testing.T) {
	writeGeo(t)
	serverKey, serverPub := newKey(t)
	port := freeUDPPort(t)
	web := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/generate_204" {
			rw.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.WriteString(rw, "via warp")
	}))
	defer web.Close()

	var clientPub atomic.Value
	var registrations atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/trace" {
			_, _ = io.WriteString(rw, "ip=1.2.3.4\nloc=US\n")
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		clientPub.Store(body["key"])
		registrations.Add(1)
		_, _ = fmt.Fprintf(rw, `{"config":{"client_id":"AQID","interface":{"addresses":{"v4":"172.16.0.2"}},
			"peers":[{"public_key":%q,"endpoint":{"host":"127.0.0.1:2408"}}]}}`, serverPub)
	}))
	defer api.Close()

	setVar(t, &warpTraceURL, api.URL+"/trace")
	setVar(t, &warpRegisterURL, api.URL+"/reg")
	setVar(t, &warpProbeURL, "http://192.0.2.1/generate_204")
	setVar(t, &warpPorts, []int{port})
	setVar(t, &warpAccountPath, filepath.Join(t.TempDir(), "warp.json"))
	setVar(t, &warpProbeInterval, 200*time.Millisecond)
	setVar(t, &warpProbeTimeout, time.Second)
	setVar(t, &warpRetryMin, 200*time.Millisecond)
	setVar(t, &warpRetryMax, 400*time.Millisecond)
	warpWasHealthy.Store(false)
	t.Cleanup(func() { warpWasHealthy.Store(false) })

	// 回退出站也指向本地，用不同内容区分两条路径
	direct := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(rw, "direct")
	}))
	defer direct.Close()
	out := fmt.Sprintf(`{"tag":"landing","protocol":"freedom","settings":{"redirect":%q,"firewall":[{"action":"allow"}]}}`,
		direct.Listener.Addr().String())
	node := testNode("plain", panel.Route{Action: "default_out", ActionValue: &out})

	v := startCore(t, &conf.Conf{}, node)
	w := v.ohm.GetHandler(warpTag).(*warpOutbound)
	for clientPub.Load() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	if got := getVia(w, "203.0.113.9:80"); got != "direct" {
		t.Fatalf("before the tunnel is up: got %q", got)
	}

	stop := startFakeWarp(t, port, serverKey, clientPub.Load().(string), web.Listener.Addr().String())
	waitReady(t, w, true, 30*time.Second)
	if got := getVia(w, "203.0.113.9:80"); got != "via warp" {
		t.Fatalf("tunnel up: got %q", got)
	}
	if info, err := os.Stat(warpAccountPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("account file: %v %v", info, err)
	}

	stop()
	waitReady(t, w, false, 30*time.Second)
	if got := getVia(w, "203.0.113.9:80"); got != "direct" {
		t.Fatalf("tunnel down: got %q", got)
	}
	w.block = true
	if got := getVia(w, "203.0.113.9:80"); got != "error" {
		t.Fatalf("tunnel down with block: got %q", got)
	}

	stop = startFakeWarp(t, port, serverKey, clientPub.Load().(string), web.Listener.Addr().String())
	defer stop()
	waitReady(t, w, true, 30*time.Second)

	// WireGuard 服务端会丢弃 50ms 内的第二次握手（handshake flood），刚握手就重载会偶发超时
	time.Sleep(200 * time.Millisecond)
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	v2 := New(&conf.Conf{LogConfig: conf.LogConfig{Level: "error", Access: "none"}})
	if err := v2.Start([]*panel.NodeInfo{node}); err != nil {
		t.Fatal(err)
	}
	defer v2.Close()
	w2 := v2.ohm.GetHandler(warpTag).(*warpOutbound)
	if !w2.ready.Load() {
		t.Error("reload should keep using the tunnel")
	}
	if got := getVia(w2, "203.0.113.9:80"); got != "via warp" {
		t.Errorf("after reload: got %q", got)
	}
	if n := registrations.Load(); n != 1 {
		t.Errorf("registered %d times", n)
	}
}

func TestWarpSkippedInMainlandChina(t *testing.T) {
	writeGeo(t)
	var registered atomic.Bool
	traced := make(chan struct{}, 10)
	api := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/trace" {
			_, _ = io.WriteString(rw, "loc=CN\n")
			traced <- struct{}{}
			return
		}
		registered.Store(true)
	}))
	defer api.Close()
	setVar(t, &warpTraceURL, api.URL+"/trace")
	setVar(t, &warpRegisterURL, api.URL+"/reg")
	setVar(t, &warpAccountPath, filepath.Join(t.TempDir(), "warp.json"))
	startCore(t, &conf.Conf{}, testNode("plain"))
	<-traced
	time.Sleep(200 * time.Millisecond)
	if registered.Load() {
		t.Error("should not register in mainland China")
	}
}
