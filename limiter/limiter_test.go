package limiter

import (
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

	// 周期清理：u2 恢复到面板限速 100
	_ = l.SetDynamicSpeedLimitByUID(2, 10, time.Now().Add(-time.Second))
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
