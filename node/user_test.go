package node

import (
	"testing"

	panel "github.com/wyx2685/v2node/api/v2board"
)

func TestFilterLowTraffic(t *testing.T) {
	online := []panel.OnlineUser{{UID: 1, IP: "a"}, {UID: 1, IP: "b"}, {UID: 2, IP: "c"}, {UID: 3, IP: "d"}, {UID: 4, IP: "e"}, {UID: 5, IP: "f"}}
	reported := []panel.UserTraffic{{UID: 1, Upload: 60, Download: 40}, {UID: 2, Upload: 99}}
	// 3：累计已够但还没到上报门槛；4：只有测速流量；5：没有流量
	got := filterLowTraffic(online, reported, map[int]int64{1: 0, 2: 500, 3: 100, 4: 20}, 100)
	if len(got) != 3 || got[0].IP != "a" || got[1].IP != "b" || got[2].IP != "d" {
		t.Fatalf("got %+v", got)
	}
}
