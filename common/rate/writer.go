package rate

import (
	"sync/atomic"
	"time"

	"github.com/juju/ratelimit"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
)

type Writer struct {
	writer  buf.Writer
	limiter *DynamicBucket
}

// DynamicBucket 可原地调整速率的限速桶。已建立的连接持有同一个指针，速率变化（包括解除/重新限速）立即生效。
// 内部桶为 nil 表示不限速，写入时不做任何等待。
type DynamicBucket struct {
	v atomic.Pointer[ratelimit.Bucket]
}

// NewDynamicBucket rate<=0 表示不限速
func NewDynamicBucket(rate int64) *DynamicBucket {
	d := &DynamicBucket{}
	d.Update(rate)
	return d
}

// Get 返回当前限速桶，不限速时返回 nil
func (d *DynamicBucket) Get() *ratelimit.Bucket {
	return d.v.Load()
}

// Update 原地更新速率（字节/秒），rate<=0 表示不限速
func (d *DynamicBucket) Update(rate int64) {
	if rate <= 0 {
		d.v.Store(nil)
		return
	}
	d.v.Store(ratelimit.NewBucketWithQuantum(time.Second, rate, rate))
}

// Rate 当前速率（字节/秒），不限速时返回 0
func (d *DynamicBucket) Rate() float64 {
	if b := d.Get(); b != nil {
		return b.Rate()
	}
	return 0
}

func NewRateLimitWriter(writer buf.Writer, limiter *DynamicBucket) buf.Writer {
	return &Writer{
		writer:  writer,
		limiter: limiter,
	}
}

func (w *Writer) Close() error {
	return common.Close(w.writer)
}

func (w *Writer) WriteMultiBuffer(mb buf.MultiBuffer) error {
	limiter := w.limiter.Get()
	if limiter != nil {
		limiter.Wait(int64(mb.Len()))
	}
	return w.writer.WriteMultiBuffer(mb)
}
