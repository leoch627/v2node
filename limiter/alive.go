package limiter

import (
	"net/netip"

	panel "github.com/wyx2685/v2node/api/v2board"
)

// aliveSnapshot 面板某一次下发的在线数据。发布后只读，因此各连接可以无锁读取。
type aliveSnapshot struct {
	count    map[int]int
	netLimit bool
	allow    map[int]allowNets
}

// allowNets 名额已满的协议族仍可新建连接的网段；nil 表示该协议族不限制
type allowNets struct {
	v4, v6 []netip.Prefix
}

// SetAlive 整体替换面板下发的在线数据。调用后不要再修改 m。
func (l *Limiter) SetAlive(m *panel.AliveMap) {
	s := &aliveSnapshot{count: m.Alive, netLimit: m.NetLimit}
	if m.NetLimit {
		s.allow = make(map[int]allowNets, len(m.Allow))
		for uid, families := range m.Allow {
			s.allow[uid] = allowNets{v4: parseNets(families, "4"), v6: parseNets(families, "6")}
		}
	}
	l.alive.Store(s)
}

// parseNets 有无法解析的网段时返回 nil（不限制），避免误拒
func parseNets(families map[string][]string, family string) []netip.Prefix {
	list, ok := families[family]
	if !ok {
		return nil
	}
	nets := make([]netip.Prefix, 0, len(list))
	for _, v := range list {
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return nil
		}
		nets = append(nets, p)
	}
	return nets
}

func (s *aliveSnapshot) allowed(uid int, ip netip.Addr) bool {
	a, ok := s.allow[uid]
	if !ok {
		return true
	}
	ip = ip.Unmap().WithZone("")
	nets := a.v6
	if ip.Is4() {
		nets = a.v4
	}
	if nets == nil {
		return true
	}
	for _, p := range nets {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
