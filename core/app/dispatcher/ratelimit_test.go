package dispatcher

import (
	"context"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/audit"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/limiter"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/pipe"
)

type captureHandler struct {
	outbound.Handler
	links chan *transport.Link
}

func (h *captureHandler) Tag() string { return "direct" }
func (h *captureHandler) Dispatch(_ context.Context, l *transport.Link) {
	h.links <- l
}

type fakeOHM struct {
	outbound.Manager
	h outbound.Handler
}

func (m *fakeOHM) GetDefaultHandler() outbound.Handler { return m.h }

// 传输 n 字节并返回耗时
func transfer(t *testing.T, w buf.Writer, r buf.Reader, n int) time.Duration {
	t.Helper()
	start := time.Now()
	errc := make(chan error, 1)
	go func() {
		for sent := 0; sent < n; sent += buf.Size {
			b := buf.New()
			b.Extend(buf.Size)
			if err := w.WriteMultiBuffer(buf.MultiBuffer{b}); err != nil {
				errc <- err
				return
			}
		}
		errc <- nil
	}()
	for got := 0; got < n; {
		mb, err := r.ReadMultiBuffer()
		if err != nil {
			t.Fatal(err)
		}
		got += int(mb.Len())
		buf.ReleaseMulti(mb)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	return time.Since(start)
}

// DispatchLink（VLESS TCP 路径）：审计节点上未限速时建立的连接，之后下发限速，上下行都要被限速
func TestDispatchLinkRateLimitBothDirections(t *testing.T) {
	const tag = "[rl]-vless:1"
	limiter.Init()
	l := limiter.AddLimiter("vless", tag, []panel.UserInfo{{Id: 1, Uuid: "u1"}}, map[int]int{})
	defer limiter.DeleteLimiter(tag)
	audit.Init(&conf.AuditConfig{Enable: true, Endpoint: "http://x"})
	defer audit.Init(nil)
	audit.Register(tag, func(string) (int, bool) { return 1, true })

	h := &captureHandler{links: make(chan *transport.Link, 1)}
	d := &DefaultDispatcher{ohm: &fakeOHM{h: h}}

	in := &session.Inbound{
		Tag:    tag,
		User:   &protocol.MemoryUser{Email: format.UserTag(tag, "u1")},
		Source: net.TCPDestination(net.ParseAddress("1.2.3.4"), 1234),
	}
	ctx := session.ContextWithInbound(context.Background(), in)

	upR, upW := pipe.New(pipe.WithSizeLimit(64 * 1024))     // 客户端 -> 节点
	downR, downW := pipe.New(pipe.WithSizeLimit(64 * 1024)) // 节点 -> 客户端
	if err := d.DispatchLink(ctx, net.TCPDestination(net.DomainAddress("a.com"), 443),
		&transport.Link{Reader: upR, Writer: downW}); err != nil {
		t.Fatal(err)
	}
	out := <-h.links

	// 未限速：不等待
	if dt := transfer(t, upW, out.Reader, 1<<20); dt > 500*time.Millisecond {
		t.Fatalf("uncapped uplink too slow: %v", dt)
	}
	if dt := transfer(t, out.Writer, downR, 1<<20); dt > 500*time.Millisecond {
		t.Fatalf("uncapped downlink too slow: %v", dt)
	}

	// 下发 1Mbps（125000 B/s，突发同样 125000）
	if err := l.SetDynamicSpeedLimitByUID(1, 1, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	const rate = 125000
	// 上行：先耗尽突发，再传 ~0.8s 的量
	if dt := transfer(t, upW, out.Reader, rate+rate*8/10); dt < 600*time.Millisecond {
		t.Fatalf("uplink not throttled: %v", dt)
	}
	// 下行共用同一个桶（已被上行耗尽）
	if dt := transfer(t, out.Writer, downR, rate*8/10); dt < 600*time.Millisecond {
		t.Fatalf("downlink not throttled: %v", dt)
	}

	// 解除后恢复
	_ = l.SetDynamicSpeedLimitByUID(1, 0, time.Time{})
	if dt := transfer(t, upW, out.Reader, 1<<20); dt > 500*time.Millisecond {
		t.Fatalf("uplink still throttled after clear: %v", dt)
	}
}
