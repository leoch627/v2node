package node

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wyx2685/v2node/audit"
)

// 首次上报立即进行；上报卡住只会被本次超时取消，循环继续，不触发任何重载；Stop 能及时返回
func TestAuditLoopFirstReportAndTimeout(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			// 第一次请求卡住，直到客户端超时
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		_, _ = w.Write([]byte(`{"limits":[]}`))
	}))
	defer srv.Close()
	defer close(release)

	cfg := audit.Config{Endpoint: srv.URL, Interval: 200 * time.Millisecond, Timeout: 300 * time.Millisecond}

	c := &Controller{tag: "t"}
	r := &audit.Reporter{Collector: audit.NewCollector(cfg, nil), Config: cfg, Client: srv.Client()}
	c.auditReporter = r
	loop := newAuditLoop()
	c.auditLoop = loop
	start := time.Now()
	go c.runAuditLoop(loop, r, time.Hour, 0)
	for hits.Load() < 1 {
		if time.Since(start) > time.Second {
			t.Fatal("first report should be sent right away")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 第一次请求仍卡着：Stop 立即取消，不等待超时
	stopAt := time.Now()
	c.stopAuditTask()
	if time.Since(stopAt) > 150*time.Millisecond {
		t.Fatal("stop should cancel the in-flight report")
	}
	c.auditReporter = r

	// 周期循环：超时后继续下一次上报
	hits.Store(0)
	loop2 := newAuditLoop()
	c.auditLoop = loop2
	go c.runAuditLoop(loop2, r, 50*time.Millisecond, 0)
	deadline := time.Now().Add(3 * time.Second)
	for hits.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("loop should keep reporting after a timeout, hits=%d", hits.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.stopAuditTask()
}
