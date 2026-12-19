package dispatcher

import (
	"testing"
	"time"

	"github.com/wyx2685/v2node/common/rate"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/transport/pipe"
)

func preloaded(p []byte) (*cachedReader, *pipe.Writer) {
	pr, pw := pipe.New(pipe.WithSizeLimit(1 << 20))
	b := buf.New()
	b.Write(p)
	return &cachedReader{reader: pr, cache: buf.MultiBuffer{b}}, pw
}

// 被限速且欠着令牌时，定时读不能超出调用方的预算：返回 ErrReadTimeout、不扣令牌，
// 数据（嗅探缓存的首包）留到下一次读取，且只限速一次。VLESS 出站据此先发出请求头。
func TestThrottleReaderHonorsTimedReadBudget(t *testing.T) {
	limit := rate.NewDynamicBucket(100_000)
	limit.Get().Take(500_000) // 欠下约 5 秒的令牌
	before := limit.Get().Available()

	cr, pw := preloaded([]byte("client-hello"))
	defer pw.Close()
	tr := &ThrottleReader{Reader: cr, Limiter: limit}

	start := time.Now()
	mb, err := tr.ReadMultiBufferTimeout(200 * time.Millisecond)
	if err != buf.ErrReadTimeout || !mb.IsEmpty() {
		t.Fatalf("want ErrReadTimeout, got %v (%d bytes)", err, mb.Len())
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("timed read overran its budget: %v", el)
	}
	if got := limit.Get().Available(); got != before {
		t.Fatalf("tokens charged on timeout: %d -> %d", before, got)
	}

	// 解除限速后下一次读取拿到同一份数据，且不再重复
	limit.Update(0)
	mb, err = tr.ReadMultiBuffer()
	if err != nil || mb.String() != "client-hello" {
		t.Fatalf("payload lost: %q %v", mb.String(), err)
	}
	buf.ReleaseMulti(mb)
	writeBytes(t, pw, []byte("next"))
	mb, err = tr.ReadMultiBufferTimeout(200 * time.Millisecond)
	if err != nil || mb.String() != "next" {
		t.Fatalf("payload duplicated or lost: %q %v", mb.String(), err)
	}
	buf.ReleaseMulti(mb)
}

// 令牌足够时定时读照常返回数据并扣令牌
func TestThrottleReaderTimedReadWithTokens(t *testing.T) {
	limit := rate.NewDynamicBucket(100_000)
	cr, pw := preloaded([]byte("hello"))
	defer pw.Close()
	tr := &ThrottleReader{Reader: cr, Limiter: limit}
	before := limit.Get().Available()
	mb, err := tr.ReadMultiBufferTimeout(200 * time.Millisecond)
	if err != nil || mb.String() != "hello" {
		t.Fatalf("%q %v", mb.String(), err)
	}
	buf.ReleaseMulti(mb)
	if got := limit.Get().Available(); got != before-5 {
		t.Fatalf("tokens not charged: %d -> %d", before, got)
	}
}

// 留着待发数据时打断：数据被释放，不会泄漏
func TestThrottleReaderInterruptReleasesPending(t *testing.T) {
	limit := rate.NewDynamicBucket(1000)
	limit.Get().Take(100_000)
	cr, pw := preloaded([]byte("x"))
	defer pw.Close()
	tr := &ThrottleReader{Reader: cr, Limiter: limit}
	if _, err := tr.ReadMultiBufferTimeout(10 * time.Millisecond); err != buf.ErrReadTimeout {
		t.Fatal(err)
	}
	tr.Interrupt()
	if !tr.takePending().IsEmpty() {
		t.Fatal("pending not released")
	}
}
