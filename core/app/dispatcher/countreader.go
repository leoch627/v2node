package dispatcher

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/wyx2685/v2node/common/rate"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
)

var _ buf.TimeoutReader = (*CounterReader)(nil)
var _ buf.TimeoutReader = (*ThrottleReader)(nil)

// CounterReader 只负责上行计数（每字节只计一次），不做限速等待：
// 它位于嗅探读取（cachedReader.Cache，200ms 预算）之下，在这里等待令牌会让被限速用户的分片 ClientHello 嗅探失败。
type CounterReader struct {
	Reader  buf.TimeoutReader
	Counter *atomic.Int64
	// Extra 可选的附加计数器（审计用），为 nil 时不计
	Extra interface{ Add(int64) int64 }
}

func (c *CounterReader) account(mb buf.MultiBuffer) {
	n := int64(mb.Len())
	if n <= 0 {
		return
	}
	c.Counter.Add(n)
	if c.Extra != nil {
		c.Extra.Add(n)
	}
}

func (c *CounterReader) ReadMultiBufferTimeout(time.Duration) (buf.MultiBuffer, error) {
	mb, err := c.Reader.ReadMultiBufferTimeout(time.Second)
	if err != nil {
		return nil, err
	}
	c.account(mb)
	return mb, nil
}

func (c *CounterReader) ReadMultiBuffer() (buf.MultiBuffer, error) {
	mb, err := c.Reader.ReadMultiBuffer()
	if err != nil {
		return nil, err
	}
	c.account(mb)
	return mb, nil
}

// ThrottleReader 上行限速：包在出站实际消费的 reader 上（嗅探之后，含嗅探缓存的字节），
// 只等待令牌、不计数。与下行共用同一个桶；当前不限速时不等待。
//
// 定时读（ReadMultiBufferTimeout）遵守调用方的时间预算：令牌在剩余预算内不够时，不扣令牌，
// 把已读到的数据留到下一次读取，并返回 buf.ErrReadTimeout。VLESS 等出站在定时读超时后会先把请求头发出去，
// 若在这里无限期等待令牌，链式出站的上游可能等不到请求头而断开（评审指出的问题）。
type ThrottleReader struct {
	Reader  buf.TimeoutReader
	Limiter *rate.DynamicBucket

	mu      sync.Mutex
	pending buf.MultiBuffer // 定时读预算不足时留下、尚未扣令牌的数据
}

func (t *ThrottleReader) wait(mb buf.MultiBuffer) {
	if n := int64(mb.Len()); n > 0 {
		if b := t.Limiter.Get(); b != nil {
			b.Wait(n)
		}
	}
}

// takePending 取出上次留下的数据（没有时为 nil）
func (t *ThrottleReader) takePending() buf.MultiBuffer {
	t.mu.Lock()
	mb := t.pending
	t.pending = nil
	t.mu.Unlock()
	return mb
}

func (t *ThrottleReader) ReadMultiBuffer() (buf.MultiBuffer, error) {
	mb := t.takePending()
	if mb.IsEmpty() {
		var err error
		if mb, err = t.Reader.ReadMultiBuffer(); err != nil {
			return nil, err
		}
	}
	t.wait(mb)
	return mb, nil
}

func (t *ThrottleReader) ReadMultiBufferTimeout(d time.Duration) (buf.MultiBuffer, error) {
	start := time.Now()
	mb := t.takePending()
	if mb.IsEmpty() {
		var err error
		if mb, err = t.Reader.ReadMultiBufferTimeout(d); err != nil {
			return nil, err
		}
	}
	n := int64(mb.Len())
	b := t.Limiter.Get()
	if n <= 0 || b == nil {
		return mb, nil
	}
	if b.WaitMaxDuration(n, d-time.Since(start)) {
		return mb, nil
	}
	// 预算内拿不到令牌：不扣令牌，数据留给下一次读取（届时再限速一次）
	t.mu.Lock()
	t.pending, _ = buf.MergeMulti(mb, t.pending)
	t.mu.Unlock()
	return nil, buf.ErrReadTimeout
}

func (t *ThrottleReader) Interrupt() {
	if mb := t.takePending(); mb != nil {
		buf.ReleaseMulti(mb)
	}
	common.Interrupt(t.Reader)
}
