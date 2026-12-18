package dispatcher

import (
	"context"
	"testing"

	"github.com/wyx2685/v2node/audit"
	"github.com/wyx2685/v2node/conf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
)

func TestAuditDestinationAndSourceIP(t *testing.T) {
	const tag = "[t]-vless:1"
	in := &session.Inbound{
		Tag:    tag,
		User:   &protocol.MemoryUser{Email: tag + "|u1"},
		Source: net.TCPDestination(net.ParseAddress("240e::1"), 1234),
	}
	ctx := session.ContextWithInbound(context.Background(), in)

	// 未启用：无副作用
	audit.Init(nil)
	auditDestination(ctx, net.TCPDestination(net.DomainAddress("a.com"), 443))

	audit.Init(&conf.AuditConfig{Enable: true, Endpoint: "http://x"})
	defer audit.Init(nil)
	col := audit.Register(tag, func(string) (int, bool) { return 7, true })

	if ip := sourceIP(in); ip.String() != "240e::1" {
		t.Fatalf("source ip %v", ip)
	}
	col.OnConnect(in.User.Email, sourceIP(in))
	auditDestination(ctx, net.TCPDestination(net.DomainAddress("WWW.Example.com"), 443))
	auditDestination(ctx, net.UDPDestination(net.ParseAddress("2001:db8::1"), 53))
	rs := col.Snapshot()
	if len(rs) != 1 || rs[0].UID != 7 || len(rs[0].IPs) != 1 || len(rs[0].Dests) != 2 {
		t.Fatalf("unexpected: %+v", rs)
	}
	hosts := map[string]string{}
	for _, d := range rs[0].Dests {
		hosts[d.Host] = d.Network
	}
	if hosts["www.example.com"] != "tcp" || hosts["2001:db8::1"] != "udp" {
		t.Fatalf("dests: %+v", rs[0].Dests)
	}
}
