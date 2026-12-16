package limiter

import (
	"sync"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/common/rate"
)

const testTag = "[test]-vless:1"

func newTestLimiter() *Limiter {
	Init()
	return AddLimiter("vless", testTag, []panel.UserInfo{
		{Id: 1, Uuid: "u1"},
		{Id: 2, Uuid: "u2", SpeedLimit: 100},
	}, map[int]int{})
}

func bucketRate(t *testing.T, l *Limiter, uuid string) float64 {
	t.Helper()
	v, ok := l.SpeedLimiter.Load(format.UserTag(testTag, uuid))
	if !ok {
		return 0
	}
	return v.(*rate.DynamicBucket).Get().Rate()
}

func TestSetDynamicSpeedLimitByUID(t *testing.T) {
	l := newTestLimiter()
	tu1 := format.UserTag(testTag, "u1")

	if err := l.SetDynamicSpeedLimitByUID(99, 10, time.Now().Add(time.Hour)); err == nil {
		t.Fatal("unknown uid should error")
	}
	if err := l.SetDynamicSpeedLimitByUID(1, 20, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r := bucketRate(t, l, "u1"); r != 20*1000000/8 {
		t.Fatalf("bucket rate %v", r)
	}
	w, reject := l.CheckLimit(tu1, "1.2.3.4", true)
	if reject || w == nil {
		t.Fatal("limited user should get bucket and not be rejected")
	}
	// 已有连接持有的桶被更新
	_ = l.SetDynamicSpeedLimitByUID(1, 5, time.Now().Add(time.Hour))
	if w.Get().Rate() != 5*1000000/8 {
		t.Fatalf("existing bucket not updated: %v", w.Get().Rate())
	}
	// speed 0 => 立即解除，旧桶放开
	_ = l.SetDynamicSpeedLimitByUID(1, 0, time.Time{})
	if _, ok := l.SpeedLimiter.Load(tu1); ok {
		t.Fatal("bucket should be removed")
	}
	if w.Get().Rate() < 1e12 {
		t.Fatal("old bucket should be released")
	}
	if w, reject := l.CheckLimit(tu1, "1.2.3.4", true); reject || w != nil {
		t.Fatal("cleared user should be unlimited")
	}

	// 动态限速不会放宽面板限速：u2 面板 100，动态 200 => 100
	_ = l.SetDynamicSpeedLimitByUID(2, 200, time.Now().Add(time.Hour))
	if r := bucketRate(t, l, "u2"); r != 100*1000000/8 {
		t.Fatalf("u2 rate %v", r)
	}
	_ = l.SetDynamicSpeedLimitByUID(2, 10, time.Now().Add(time.Hour))
	if r := bucketRate(t, l, "u2"); r != 10*1000000/8 {
		t.Fatalf("u2 rate %v", r)
	}
}

func TestDynamicSpeedLimitExpiry(t *testing.T) {
	l := newTestLimiter()
	tu1 := format.UserTag(testTag, "u1")
	tu2 := format.UserTag(testTag, "u2")

	// 已过期的限速：CheckLimit 时恢复，且用户不能被拒绝（旧实现会删除用户信息导致拒绝连接）
	_ = l.UpdateDynamicSpeedLimit(testTag, "u1", 10, time.Now().Add(-time.Second))
	w, reject := l.CheckLimit(tu1, "1.2.3.4", true)
	if reject {
		t.Fatal("user must not be rejected after dynamic limit expires")
	}
	if w != nil {
		t.Fatal("user without panel limit should be unlimited after expiry")
	}
	if _, reject := l.CheckLimit(tu1, "1.2.3.4", true); reject {
		t.Fatal("user must not be rejected on following connections")
	}

	// 下发时已到期：立即恢复到面板限速 100
	_ = l.SetDynamicSpeedLimitByUID(2, 10, time.Now().Add(-time.Second))
	if r := bucketRate(t, l, "u2"); r != 100*1000000/8 {
		t.Fatalf("u2 rate %v", r)
	}
	// 周期清理（兜底）：直接改为已到期后清理，u2 恢复到面板限速 100
	_ = l.SetDynamicSpeedLimitByUID(2, 10, time.Now().Add(time.Hour))
	l.mu.Lock()
	v0, _ := l.UserLimitInfo.Load(tu2)
	v0.(*UserLimitInfo).ExpireTime = time.Now().Unix() - 1
	l.mu.Unlock()
	if r := bucketRate(t, l, "u2"); r != 10*1000000/8 {
		t.Fatalf("u2 rate %v", r)
	}
	l.ExpireDynamicSpeedLimits()
	if r := bucketRate(t, l, "u2"); r != 100*1000000/8 {
		t.Fatalf("u2 should be restored to panel limit, got %v", r)
	}
	v, _ := l.UserLimitInfo.Load(tu2)
	if u := v.(*UserLimitInfo); u.DynamicSpeedLimit != 0 || u.ExpireTime != 0 {
		t.Fatalf("dynamic limit not cleared: %+v", u)
	}
	if uid, ok := l.GetUID(tu2); !ok || uid != 2 {
		t.Fatal("GetUID failed")
	}
}

// 到期定时器：已建立连接持有的桶在到期时立即恢复，不依赖上报周期或新连接
func TestDynamicSpeedLimitExpiryTimer(t *testing.T) {
	l := newTestLimiter()
	tu1 := format.UserTag(testTag, "u1")
	if err := l.SetDynamicSpeedLimitByUID(1, 10, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	w, _ := l.CheckLimit(tu1, "1.2.3.4", true)
	if w == nil || w.Get().Rate() != 10*1000000/8 {
		t.Fatal("expected capped bucket")
	}
	deadline := time.Now().Add(3 * time.Second)
	for w.Get().Rate() < 1e12 {
		if time.Now().After(deadline) {
			t.Fatal("live bucket not released at expiry without sweep")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, ok := l.SpeedLimiter.Load(tu1); ok {
		t.Fatal("bucket should be removed after expiry")
	}
	l.mu.Lock()
	n := len(l.expireTimers)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("timer not cleaned up: %d", n)
	}
}

// now == expire 视为到期
func TestDynamicSpeedLimitExpireEquality(t *testing.T) {
	if !isExpired(100, time.Unix(100, 0)) || isExpired(100, time.Unix(99, 999)) || isExpired(0, time.Now()) {
		t.Fatal("isExpired boundary wrong")
	}
	l := newTestLimiter()
	tu1 := format.UserTag(testTag, "u1")
	_ = l.SetDynamicSpeedLimitByUID(1, 10, time.Now().Add(time.Hour))
	l.mu.Lock()
	v, _ := l.UserLimitInfo.Load(tu1)
	v.(*UserLimitInfo).ExpireTime = time.Now().Unix()
	l.mu.Unlock()
	if w, reject := l.CheckLimit(tu1, "1.2.3.4", true); reject || w != nil {
		t.Fatal("limit with expire == now should be treated as expired")
	}
}

// 续期不会被旧定时器清除
func TestDynamicSpeedLimitRenewKeepsCap(t *testing.T) {
	l := newTestLimiter()
	tu1 := format.UserTag(testTag, "u1")
	exp := time.Now().Add(time.Second)
	_ = l.SetDynamicSpeedLimitByUID(1, 10, exp)
	_ = l.SetDynamicSpeedLimitByUID(1, 10, time.Now().Add(time.Hour))
	// 直接触发旧到期回调，应被识别为已续期而忽略
	l.expireUser(tu1, exp.Unix())
	if r := bucketRate(t, l, "u1"); r != 10*1000000/8 {
		t.Fatalf("renewed cap cleared by stale expiry: %v", r)
	}
}

// 并发：下发/续期、到期清理、新连接、面板用户更新同时进行（配合 -race）
func TestDynamicSpeedLimitConcurrent(t *testing.T) {
	l := newTestLimiter()
	tu1 := format.UserTag(testTag, "u1")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	run := func(f func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				f(i)
			}
		}()
	}
	run(func(i int) {
		// 交替下发已到期/未到期的限速
		exp := time.Now().Add(time.Hour)
		if i%2 == 0 {
			exp = time.Now().Add(-time.Second)
		}
		_ = l.SetDynamicSpeedLimitByUID(1, 10+i%5, exp)
	})
	run(func(int) { l.ExpireDynamicSpeedLimits() })
	run(func(int) { l.CheckLimit(tu1, "1.2.3.4", true) })
	run(func(i int) {
		l.UpdateUser(testTag, nil, nil, []panel.UserInfo{{Id: 1, Uuid: "u1", SpeedLimit: i % 3 * 50}})
	})
	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()

	// 结束后状态一致：重新下发的长期限速必须生效
	_ = l.SetDynamicSpeedLimitByUID(1, 7, time.Now().Add(time.Hour))
	l.UpdateUser(testTag, nil, nil, []panel.UserInfo{{Id: 1, Uuid: "u1"}})
	l.ExpireDynamicSpeedLimits()
	if w, _ := l.CheckLimit(tu1, "1.2.3.4", true); w == nil || w.Get().Rate() != 7*1000000/8 {
		t.Fatal("renewed cap lost after concurrent updates")
	}
}
