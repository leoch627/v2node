package core

import (
	"testing"

	panel "github.com/wyx2685/v2node/api/v2board"
)

// 面板里旧写法和新写法的自定义出站都必须能构建出来，否则命中规则的流量会中断
func TestCustomOutboundFormats(t *testing.T) {
	const id = "b831381d-6324-4d53-ad4f-8cda48b30811"
	cases := map[string]string{
		"vless-old":  `{"tag":"x","protocol":"vless","settings":{"vnext":[{"address":"1.2.3.4","port":443,"users":[{"id":"` + id + `","encryption":"none"}]}]},"streamSettings":{"security":"tls"}}`,
		"vmess-old":  `{"tag":"x","protocol":"vmess","settings":{"vnext":[{"address":"1.2.3.4","port":443,"users":[{"id":"` + id + `","security":"auto"}]}]}}`,
		"trojan-old": `{"tag":"x","protocol":"trojan","settings":{"servers":[{"address":"1.2.3.4","port":443,"password":"p"}]},"streamSettings":{"security":"tls"}}`,
		"ss-old":     `{"tag":"x","protocol":"shadowsocks","settings":{"servers":[{"address":"1.2.3.4","port":443,"method":"aes-128-gcm","password":"p"}]}}`,
		"socks-old":  `{"tag":"x","protocol":"socks","settings":{"servers":[{"address":"1.2.3.4","port":1080,"users":[{"user":"u","pass":"p"}]}]}}`,
		"http-old":   `{"tag":"x","protocol":"http","settings":{"servers":[{"address":"1.2.3.4","port":8080}]}}`,
		"ss-new":     `{"tag":"x","protocol":"shadowsocks","settings":{"address":"1.2.3.4","port":443,"method":"aes-128-gcm","password":"p"}}`,
		"freedom":    `{"tag":"x","protocol":"freedom"}`,
	}
	for name, raw := range cases {
		for _, action := range []string{"route", "route_ip", "default_out"} {
			match := []string{"domain:example.com"}
			if action == "route_ip" {
				match = []string{"1.1.1.0/24"}
			}
			node := &panel.NodeInfo{Tag: "t", Common: &panel.CommonNode{
				Routes: []panel.Route{{Id: 1, Match: match, Action: action, ActionValue: &raw}},
			}}
			_, outbounds, _, _, err := GetCustomConfig([]*panel.NodeInfo{node}, false, false)
			if err != nil {
				t.Fatalf("%s/%s: %v", name, action, err)
			}
			if !hasOutboundWithTag(outbounds, "x") {
				t.Errorf("%s/%s: outbound was dropped", name, action)
			}
		}
	}
}

// 扁平字段和残留的旧嵌套字段并存时，以扁平字段为准
func TestFlattenLegacyOutboundKeepsFlatFields(t *testing.T) {
	const want = `{"protocol":"socks","settings":{"address":"new.example","port":1},"tag":"x"}`
	for _, legacy := range []string{`[]`, `[{"address":"old.example","port":2,"users":[{"user":"u","pass":"p"}]}]`} {
		raw := `{"tag":"x","protocol":"socks","settings":{"address":"new.example","port":1,"servers":` + legacy + `}}`
		if got := string(flattenLegacyOutbound(raw)); got != want {
			t.Errorf("servers=%s: got %s", legacy, got)
		}
	}
}
