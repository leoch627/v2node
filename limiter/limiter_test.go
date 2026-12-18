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
	return v.(*rate.DynamicBucket).Rate()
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
	w, reject := l.CheckLimit(tu1, "1.2.3.4", true, false)
	if reject || w == nil {
		t.Fatal("limited user should get bucket and not be rejected")
	}
	// 已有连接持有的桶被更新
	_ = l.SetDynamicSpeedLimitByUID(1, 5, time.Now().Add(time.Hour))
	if w.Rate() != 5*1000000/8 {
		t.Fatalf("existing bucket not updated: %v", w.Rate())
	}
	// speed 0 => 立即解除，旧桶放开
	_ = l.SetDynamicSpeedLimitByUID(1, 0, time.Time{})
	// 桶保留在 map 中（已建立连接持有同一指针），速率改为不限速
	if v, ok := l.SpeedLimiter.Load(tu1); !ok || v.(*rate.DynamicBucket) != w {
		t.Fatal("bucket must be kept in place, not replaced")
	}
	if w.Get() != nil {
		t.Fatal("old bucket should be released")
	}
	if w, reject := l.CheckLimit(tu1, "1.2.3.4", true, false); reject || w != nil {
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
	w, reject := l.CheckLimit(tu1, "1.2.3.4", true, false)
	if reject {
		t.Fatal("user must not be rejected after dynamic limit expires")
	}
	if w != nil {
		t.Fatal("user without panel limit should be unlimited after expiry")
	}
	if _, reject := l.CheckLimit(tu1, "1.2.3.4", true, false); reject {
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
	w, _ := l.CheckLimit(tu1, "1.2.3.4", true, false)
	if w == nil || w.Rate() != 10*1000000/8 {
		t.Fatal("expected capped bucket")
	}
	deadline := time.Now().Add(3 * time.Second)
	for w.Get() != nil {
		if time.Now().After(deadline) {
			t.Fatal("live bucket not released at expiry without sweep")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if v, ok := l.SpeedLimiter.Load(tu1); !ok || v.(*rate.DynamicBucket) != w {
		t.Fatal("bucket must be kept in place after expiry")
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
	if w, reject := l.CheckLimit(tu1, "1.2.3.4", true, false); reject || w != nil {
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
	run(func(int) { l.CheckLimit(tu1, "1.2.3.4", true, false) })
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
	if w, _ := l.CheckLimit(tu1, "1.2.3.4", true, false); w == nil || w.Rate() != 7*1000000/8 {
		t.Fatal("renewed cap lost after concurrent updates")
	}
}

// 启用审计：不限速时建立的连接也挂载稳定的桶，之后下发的限速对该连接生效
func TestCapAppliesToConnOpenedWhileUnlimited(t *testing.T) {
	l := newTestLimiter()
	tu1 := format.UserTag(testTag, "u1")
	w, reject := l.CheckLimit(tu1, "1.2.3.4", true, true)
	if reject || w == nil {
		t.Fatal("audit-enabled connection must get a bucket even when unlimited")
	}
	if w.Get() != nil {
		t.Fatal("bucket should be unlimited (no waiting)")
	}
	_ = l.SetDynamicSpeedLimitByUID(1, 20, time.Now().Add(time.Hour))
	if w.Rate() != 20*1000000/8 {
		t.Fatalf("cap not applied to open connection: %v", w.Rate())
	}
	// 同一用户的后续连接拿到同一个桶
	if w2, _ := l.CheckLimit(tu1, "1.2.3.4", true, true); w2 != w {
		t.Fatal("bucket must be stable per user")
	}
	// 审计未启用：保持原有行为，不限速时不挂载桶
	if w3, _ := l.CheckLimit(format.UserTag(testTag, "u1"), "1.2.3.4", true, false); w3 == nil {
		t.Fatal("capped user should still get bucket when audit disabled")
	}
}

// 解除后重新限速：连接保持打开，两次限速都作用于同一个桶
func TestReleaseThenReapplyWhileConnOpen(t *testing.T) {
	for _, always := range []bool{true, false} {
		l := newTestLimiter()
		tu1 := format.UserTag(testTag, "u1")
		_ = l.SetDynamicSpeedLimitByUID(1, 10, time.Now().Add(time.Hour))
		w, _ := l.CheckLimit(tu1, "1.2.3.4", true, always)
		if w == nil || w.Rate() != 10*1000000/8 {
			t.Fatal("expected capped bucket")
		}
		_ = l.SetDynamicSpeedLimitByUID(1, 0, time.Time{})
		if w.Get() != nil {
			t.Fatal("release should make open connection unlimited")
		}
		_ = l.SetDynamicSpeedLimitByUID(1, 5, time.Now().Add(time.Hour))
		if w.Rate() != 5*1000000/8 {
			t.Fatalf("re-applied cap not seen by open connection: %v", w.Rate())
		}
		// 到期后再限速同样生效
		l.mu.Lock()
		v, _ := l.UserLimitInfo.Load(tu1)
		v.(*UserLimitInfo).ExpireTime = time.Now().Unix() - 1
		l.mu.Unlock()
		l.ExpireDynamicSpeedLimits()
		if w.Get() != nil {
			t.Fatal("expiry should release open connection")
		}
		_ = l.SetDynamicSpeedLimitByUID(1, 3, time.Now().Add(time.Hour))
		if w.Rate() != 3*1000000/8 {
			t.Fatalf("cap after expiry not seen by open connection: %v", w.Rate())
		}
		// 面板限速变化同样原地更新
		l.UpdateUser(testTag, nil, nil, []panel.UserInfo{{Id: 1, Uuid: "u1", SpeedLimit: 2}})
		if w.Rate() != 2*1000000/8 {
			t.Fatalf("panel limit change not applied in place: %v", w.Rate())
		}
	}
}

// 删除（退役）限速器时停止并清除全部到期定时器；正在执行的回调与迟到的下发不得重新安排定时器
func TestDeleteLimiterStopsExpireTimers(t *testing.T) {
	l := newTestLimiter()
	tu1 := format.UserTag(testTag, "u1")
	_ = l.SetDynamicSpeedLimitByUID(1, 10, time.Now().Add(time.Hour))
	_ = l.SetDynamicSpeedLimitByUID(2, 10, time.Now().Add(time.Hour))
	l.mu.Lock()
	n := len(l.expireTimers)
	l.mu.Unlock()
	if n != 2 {
		t.Fatalf("expected 2 timers, got %d", n)
	}
	DeleteLimiter(testTag)
	if _, err := GetLimiter(testTag); err == nil {
		t.Fatal("limiter should be removed")
	}
	l.mu.Lock()
	n = len(l.expireTimers)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("timers not stopped on delete: %d", n)
	}
	// 模拟已触发但略早的回调：不得重新安排
	v, _ := l.UserLimitInfo.Load(tu1)
	l.expireUser(tu1, v.(*UserLimitInfo).ExpireTime)
	// 迟到的下发同样不得安排
	_ = l.SetDynamicSpeedLimitByUID(1, 5, time.Now().Add(time.Hour))
	l.mu.Lock()
	n = len(l.expireTimers)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("retired limiter rescheduled timers: %d", n)
	}
}

// 重载退役旧限速器：重载后仍存活的连接持有旧桶，Close 必须解除其临时限速（恢复原有限速），
// 迟到的下发也不得再给旧桶加上无人解除的限速
func TestCloseReleasesTemporaryCaps(t *testing.T) {
	l := newTestLimiter()
	w1, _ := l.CheckLimit(format.UserTag(testTag, "u1"), "1.2.3.4", true, true)
	w2, _ := l.CheckLimit(format.UserTag(testTag, "u2"), "1.2.3.5", true, true)
	_ = l.SetDynamicSpeedLimitByUID(1, 10, time.Now().Add(time.Hour))
	_ = l.SetDynamicSpeedLimitByUID(2, 10, time.Now().Add(time.Hour))
	if w1.Rate() != 10*1000000/8 || w2.Rate() != 10*1000000/8 {
		t.Fatal("expected capped buckets")
	}
	DeleteLimiter(testTag)
	if w1.Get() != nil {
		t.Fatalf("open connection still throttled after limiter retired: %v", w1.Rate())
	}
	// 用户原有的面板限速（100Mbps）保留
	if w2.Rate() != 100*1000000/8 {
		t.Fatalf("panel limit not restored on retire: %v", w2.Rate())
	}
	_ = l.SetDynamicSpeedLimitByUID(1, 5, time.Now().Add(time.Hour))
	if w1.Get() != nil {
		t.Fatal("late cap applied to retired limiter")
	}
}
