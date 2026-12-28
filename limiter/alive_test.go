package limiter

import (
	"sync"
	"testing"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
)

func newDeviceLimiter(m *panel.AliveMap) (*Limiter, string) {
	Init()
	l := AddLimiter("vless", testTag, []panel.UserInfo{{Id: 1, Uuid: "u1", DeviceLimit: 3}, {Id: 2, Uuid: "u2"}}, nil)
	l.SetAlive(m)
	return l, format.UserTag(testTag, "u1")
}

func TestAllowNets(t *testing.T) {
	l, u1 := newDeviceLimiter(&panel.AliveMap{
		Alive:    map[int]int{1: 9},
		NetLimit: true,
		Allow:    map[int]map[string][]string{1: {"4": {"1.2.3.0/24"}}},
	})
	for _, c := range []struct {
		user, ip string
		reject   bool
	}{
		{u1, "1.2.3.200", false},
		{u1, "::ffff:1.2.3.4", false},
		{u1, "::ffff:9.9.9.9", true},
		{u1, "9.9.9.9", true},
		{u1, "2001:db8::1", false}, // v6 没有满
		{u1, "bad", false},
		{format.UserTag(testTag, "u2"), "9.9.9.9", false},
	} {
		for _, tcp := range []bool{true, false} {
			if _, reject := l.CheckLimit(c.user, c.ip, tcp, false); reject != c.reject {
				t.Errorf("%s %s tcp=%v: reject=%v", c.user, c.ip, tcp, reject)
			}
		}
	}
	online, _ := l.GetOnlineDevice()
	for _, o := range *online {
		if o.UID == 1 && o.IP == "9.9.9.9" || o.IP == "bad" {
			t.Errorf("must not be reported: %+v", o)
		}
	}
	if len(*online) != 4 {
		t.Errorf("online %+v", *online)
	}
}

func TestAllowNetsV6AndInvalid(t *testing.T) {
	l, u1 := newDeviceLimiter(&panel.AliveMap{NetLimit: true, Allow: map[int]map[string][]string{
		1: {"4": {"oops"}, "6": {"2001:db8::/64"}},
		2: {"4": {}},
	}})
	if _, r := l.CheckLimit(u1, "9.9.9.9", true, false); r {
		t.Error("an unreadable list must not reject")
	}
	if _, r := l.CheckLimit(u1, "2001:db8::5", true, false); r {
		t.Error("listed v6 net rejected")
	}
	if _, r := l.CheckLimit(u1, "2001:db8:1::5", true, false); !r {
		t.Error("unlisted v6 net passed")
	}
	if _, r := l.CheckLimit(format.UserTag(testTag, "u2"), "9.9.9.9", true, false); !r {
		t.Error("an empty list blocks the family")
	}
}

func TestDeviceLimitCount(t *testing.T) {
	l, u1 := newDeviceLimiter(&panel.AliveMap{Alive: map[int]int{1: 3}})
	if _, r := l.CheckLimit(u1, "9.9.9.9", true, false); !r {
		t.Error("without net_limit the count still rejects")
	}
	if _, r := l.CheckLimit(u1, "9.9.9.9", false, false); r {
		t.Error("the count must not reject UDP sources")
	}
	online, _ := l.GetOnlineDevice()
	if len(*online) != 1 || (*online)[0].IP != "9.9.9.9" {
		t.Errorf("UDP source not counted: %+v", *online)
	}
	l.SetAlive(&panel.AliveMap{Alive: map[int]int{1: 3}, NetLimit: true})
	if _, r := l.CheckLimit(u1, "8.8.8.8", true, false); r {
		t.Error("net_limit replaces the count")
	}
}

// 用 -race 运行：新连接、用户更新、在线数据更新和上报同时进行
func TestAliveRace(t *testing.T) {
	l, u1 := newDeviceLimiter(&panel.AliveMap{Alive: map[int]int{1: 1, 2: 1}})
	var wg sync.WaitGroup
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				f()
			}
		}()
	}
	run(func() { l.CheckLimit(u1, "1.2.3.4", true, false) })
	run(func() { l.UpdateUser(testTag, nil, []panel.UserInfo{{Id: 2, Uuid: "u2"}}, nil) })
	run(func() { l.SetAlive(&panel.AliveMap{Alive: map[int]int{1: 1, 2: 1}}) })
	run(func() { _, _ = l.GetOnlineDevice() })
	wg.Wait()
}
