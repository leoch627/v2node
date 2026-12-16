package rate

import (
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
)

type discardWriter struct{}

func (discardWriter) WriteMultiBuffer(mb buf.MultiBuffer) error {
	buf.ReleaseMulti(mb)
	return nil
}

func writeN(w buf.Writer, n int) {
	for i := 0; i < n; i++ {
		b := buf.New()
		b.Extend(buf.Size)
		_ = w.WriteMultiBuffer(buf.MultiBuffer{b})
	}
}

// 同一个 Writer：不限速时不等待，原地限速后立即生效，再解除又恢复
func TestDynamicBucketInPlace(t *testing.T) {
	d := NewDynamicBucket(0)
	if d.Get() != nil || d.Rate() != 0 {
		t.Fatal("rate 0 should be unlimited")
	}
	w := NewRateLimitWriter(discardWriter{}, d)
	start := time.Now()
	writeN(w, 1000) // ~8MB
	if time.Since(start) > time.Second {
		t.Fatal("unlimited writer should not wait")
	}
	d.Update(64 * 1024) // 64KB/s，初始容量 64KB
	start = time.Now()
	writeN(w, 16) // 128KB => 约 1 秒
	if el := time.Since(start); el < 500*time.Millisecond {
		t.Fatalf("cap not applied to existing writer: %v", el)
	}
	d.Update(0)
	start = time.Now()
	writeN(w, 1000)
	if time.Since(start) > time.Second {
		t.Fatal("released writer should not wait")
	}
}
