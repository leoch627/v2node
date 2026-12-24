package core

import "encoding/json"

// flattenLegacyOutbound 把面板自定义出站里的旧嵌套写法（settings.vnext / settings.servers）
// 转成新内核唯一支持的扁平写法。Xray v26.11.9 之后内核移除了嵌套格式，不转换的话面板里
// 已有的 route / route_ip / default_out 出站会构建失败，命中规则的流量直接中断。
// 只处理单服务器、单用户的情况，其余原样返回，由内核报错。
func flattenLegacyOutbound(raw string) []byte {
	var outbound map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &outbound) != nil {
		return []byte(raw)
	}
	var settings map[string]json.RawMessage
	if json.Unmarshal(outbound["settings"], &settings) != nil {
		return []byte(raw)
	}
	// 旧内核在写了扁平 address 时忽略嵌套字段，这里保持一致
	address, hasAddress := settings["address"]
	isFlat := hasAddress && string(address) != "null"
	for _, key := range []string{"vnext", "servers"} {
		nested, ok := settings[key]
		if !ok {
			continue
		}
		if isFlat {
			delete(settings, key)
			continue
		}
		var servers []map[string]json.RawMessage
		if json.Unmarshal(nested, &servers) != nil || len(servers) != 1 {
			return []byte(raw)
		}
		server := servers[0]
		if rawUsers, ok := server["users"]; ok {
			var users []map[string]json.RawMessage
			if json.Unmarshal(rawUsers, &users) != nil || len(users) > 1 {
				return []byte(raw)
			}
			delete(server, "users")
			for _, user := range users {
				for k, v := range user {
					server[k] = v
				}
			}
		}
		delete(settings, key)
		for k, v := range server {
			settings[k] = v
		}
	}
	flat, err := json.Marshal(settings)
	if err != nil {
		return []byte(raw)
	}
	outbound["settings"] = flat
	out, err := json.Marshal(outbound)
	if err != nil {
		return []byte(raw)
	}
	return out
}
