package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/conf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/features/routing"
	routing_session "github.com/xtls/xray-core/features/routing/session"
)

func btRouteOf(v *V2Core, inbound, target string) string {
	dest, _ := xnet.ParseDestination(target)
	ctx := session.ContextWithInbound(context.Background(), &session.Inbound{Tag: inbound})
	ctx = session.ContextWithOutbounds(ctx, []*session.Outbound{{Target: dest}})
	ctx = session.ContextWithContent(ctx, &session.Content{Protocol: "bittorrent"})
	route, err := v.Server.GetFeature(routing.RouterType()).(routing.Router).PickRoute(routing_session.AsRoutingContext(ctx))
	if err != nil {
		return ""
	}
	return route.GetOutboundTag()
}

func TestBlockBT(t *testing.T) {
	writeGeo(t)
	setVar(t, &warpAccountPath, filepath.Join(t.TempDir(), "warp.json"))
	setVar(t, &warpTraceURL, "http://127.0.0.1:1")
	setVar(t, &warpRegisterURL, "http://127.0.0.1:1")
	socks := `{"tag":"landing","protocol":"socks","settings":{"address":"1.2.3.4","port":1080}}`
	nodes := []*panel.NodeInfo{
		testNode("plain"),
		testNode("landed",
			panel.Route{Match: []string{"domain:own.test"}, Action: "route", ActionValue: &socks},
			panel.Route{Action: "default_out", ActionValue: &socks}),
	}
	targets := []string{"tcp:1.1.1.1:6881", "udp:1.1.1.1:53", "tcp:203.0.113.9:6881", "tcp:www.cn.test:80", "tcp:own.test:80"}

	v := startCore(t, &conf.Conf{}, nodes...)
	for _, in := range []string{"plain", "landed"} {
		for _, target := range targets {
			if got := btRouteOf(v, in, target); got != "block" {
				t.Errorf("%s %s: got %q, want block", in, target, got)
			}
		}
		if got := routeOf(v, in, "tcp:1.1.1.1:6881"); got == "block" {
			t.Errorf("%s: non-BT traffic blocked", in)
		}
	}

	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(`{"BlockBT": false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	c := conf.New()
	if err := c.LoadFromPath(p); err != nil {
		t.Fatal(err)
	}
	v = startCore(t, c, nodes...)
	if got := btRouteOf(v, "plain", "tcp:1.1.1.1:6881"); got != "" {
		t.Errorf("disabled: got %q", got)
	}
}
