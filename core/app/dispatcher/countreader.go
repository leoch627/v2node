package dispatcher

import (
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
type ThrottleReader struct {
	Reader  buf.TimeoutReader
	Limiter *rate.DynamicBucket
}

func (t *ThrottleReader) wait(mb buf.MultiBuffer) {
	if n := int64(mb.Len()); n > 0 {
		if b := t.Limiter.Get(); b != nil {
			b.Wait(n)
		}
	}
}

func (t *ThrottleReader) ReadMultiBuffer() (buf.MultiBuffer, error) {
	mb, err := t.Reader.ReadMultiBuffer()
	if err != nil {
		return nil, err
	}
	t.wait(mb)
	return mb, nil
}

func (t *ThrottleReader) ReadMultiBufferTimeout(d time.Duration) (buf.MultiBuffer, error) {
	mb, err := t.Reader.ReadMultiBufferTimeout(d)
	if err != nil {
		return nil, err
	}
	t.wait(mb)
	return mb, nil
}

func (t *ThrottleReader) Interrupt() {
	common.Interrupt(t.Reader)
}
