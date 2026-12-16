package dispatcher

import (
	"context"
	"crypto/tls"
	stdnet "net"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/audit"
	"github.com/wyx2685/v2node/common/counter"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/common/rate"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/limiter"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/pipe"
)

type ctxCaptureHandler struct {
	captureHandler
	ctxs chan context.Context
}

func (h *ctxCaptureHandler) Dispatch(ctx context.Context, l *transport.Link) {
	h.ctxs <- ctx
	h.links <- l
}

// clientHello 生成一个带 SNI 的 TLS ClientHello 记录
func clientHello(t *testing.T, sni string) []byte {
	t.Helper()
	c1, c2 := stdnet.Pipe()
	defer c1.Close()
	defer c2.Close()
	go func() {
		_ = tls.Client(c1, &tls.Config{ServerName: sni}).Handshake()
	}()
	b := make([]byte, 16384)
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := c2.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	return b[:n]
}

func writeBytes(t *testing.T, w buf.Writer, p []byte) {
	t.Helper()
	b := buf.New()
	b.Write(p)
	if err := w.WriteMultiBuffer(buf.MultiBuffer{b}); err != nil {
		t.Fatal(err)
	}
}

// 限速桶已耗尽时，分片 ClientHello 仍要在嗅探预算内读完，嗅探到的域名必须用于路由；
// 上行限速改在出站消费端生效（含嗅探缓存的字节），且每字节只计数一次。
func TestDispatchLinkSniffNotThrottled(t *testing.T) {
	const tag = "[sniff]-vless:1"
	limiter.Init()
	l := limiter.AddLimiter("vless", tag, []panel.UserInfo{{Id: 1, Uuid: "u1"}}, map[int]int{})
	defer limiter.DeleteLimiter(tag)
	audit.Init(&conf.AuditConfig{Enable: true, Endpoint: "http://x"})
	defer audit.Init(nil)
	audit.Register(tag, func(string) (int, bool) { return 1, true })

	email := format.UserTag(tag, "u1")
	if err := l.SetDynamicSpeedLimitByUID(1, 1, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	v, ok := l.SpeedLimiter.Load(email)
	if !ok {
		t.Fatal("no bucket")
	}
	const bps = 125000
	// 耗尽并透支约 1 秒的令牌：之后任何等待都远超 200ms 嗅探预算
	v.(*rate.DynamicBucket).Get().Take(2 * bps)

	h := &ctxCaptureHandler{captureHandler: captureHandler{links: make(chan *transport.Link, 1)}, ctxs: make(chan context.Context, 1)}
	d := &DefaultDispatcher{ohm: &fakeOHM{h: h}}
	in := &session.Inbound{
		Tag:    tag,
		User:   &protocol.MemoryUser{Email: email},
		Source: net.TCPDestination(net.ParseAddress("1.2.3.4"), 1234),
	}
	// 嗅探器需要 ctx 中的 Instance（无 FakeDNS 特性即可）
	ctx := context.WithValue(context.Background(), core.XrayKey(1), &core.Instance{})
	ctx = session.ContextWithInbound(ctx, in)
	ctx = session.ContextWithContent(ctx, &session.Content{SniffingRequest: session.SniffingRequest{
		Enabled:                        true,
		OverrideDestinationForProtocol: []string{"tls"},
		RouteOnly:                      true,
	}})

	upR, upW := pipe.New(pipe.WithSizeLimit(64 * 1024))
	_, downW := pipe.New(pipe.WithSizeLimit(64 * 1024))

	hello := clientHello(t, "example.com")
	half := len(hello) / 2
	go func() {
		writeBytes(t, upW, hello[:half])
		time.Sleep(30 * time.Millisecond)
		writeBytes(t, upW, hello[half:])
	}()

	start := time.Now()
	if err := d.DispatchLink(ctx, net.TCPDestination(net.ParseAddress("9.9.9.9"), 443),
		&transport.Link{Reader: upR, Writer: downW}); err != nil {
		t.Fatal(err)
	}
	if dt := time.Since(start); dt > 500*time.Millisecond {
		t.Fatalf("sniffing waited on rate limiter: %v", dt)
	}
	octx := <-h.ctxs
	out := <-h.links
	obs := session.OutboundsFromContext(octx)
	ob := obs[len(obs)-1]
	if ob.RouteTarget.Address == nil || ob.RouteTarget.Address.String() != "example.com" {
		t.Fatalf("sniffed domain not used for routing: %+v", ob.RouteTarget)
	}

	// 出站读到的数据（嗅探缓存）仍受限速：要等透支的令牌补回
	start = time.Now()
	got := 0
	for got < len(hello) {
		mb, err := out.Reader.ReadMultiBuffer()
		if err != nil {
			t.Fatal(err)
		}
		got += int(mb.Len())
		buf.ReleaseMulti(mb)
	}
	if dt := time.Since(start); dt < 500*time.Millisecond {
		t.Fatalf("cached uplink bytes not throttled: %v", dt)
	}
	// 只计数一次（嗅探读取 + 出站读取缓存不重复计）
	c, _ := d.Counter.Load(tag)
	if up := c.(*counter.TrafficCounter).GetCounter(email).UpCounter.Load(); up != int64(len(hello)) {
		t.Fatalf("uplink counted %d bytes, want %d", up, len(hello))
	}
}
