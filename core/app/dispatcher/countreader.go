package dispatcher

import (
	"sync/atomic"
	"time"

	"github.com/wyx2685/v2node/common/rate"
	"github.com/xtls/xray-core/common/buf"
)

var _ buf.TimeoutReader = (*CounterReader)(nil)

type CounterReader struct {
	Reader  buf.TimeoutReader
	Counter *atomic.Int64
	// Extra 可选的附加计数器（审计用），为 nil 时不计
	Extra interface{ Add(int64) int64 }
	// Limiter 可选的用户限速桶（与下行共用同一个桶），为 nil 或当前不限速时不等待
	Limiter *rate.DynamicBucket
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
	if c.Limiter != nil {
		if b := c.Limiter.Get(); b != nil {
			b.Wait(n)
		}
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
