package limiter

import (
	"errors"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/common/rate"
)

var limitLock sync.RWMutex

var errClosed = errors.New("limiter closed")
var limiter map[string]*Limiter

func Init() {
	limiter = map[string]*Limiter{}
}

type Limiter struct {
	Nodetype      string                        // Node type, e.g. "v2ray", "trojan", "shadowsocks"
	SpeedLimit    int                           // Node speed limit in Mbps
	UserOnlineIP  *sync.Map                     // Key: TagUUID, value: {Key: Ip, value: Uid}
	OldUserOnline atomic.Pointer[sync.Map]      // Key: Ip, value: Uid
	UUIDtoUID     map[string]int                // Key: UUID, value: Uid
	UserLimitInfo *sync.Map                     // Key: TagUUID value: UserLimitInfo
	SpeedLimiter  *sync.Map                     // key: TagUUID, value: *DynamicBucket
	alive         atomic.Pointer[aliveSnapshot] // 面板下发的在线数据，整体替换，见 SetAlive

	// mu 保护 UserLimitInfo 中的限速字段（SpeedLimit/DeviceLimit/DynamicSpeedLimit/ExpireTime）
	// 以及限速桶的创建/更新/移除，避免到期清理、下发限速、面板用户更新之间互相覆盖。
	mu sync.Mutex
	// expireTimers 每个带到期时间的临时限速对应一个定时器，到期即恢复（不依赖上报周期）。由 mu 保护。
	expireTimers map[string]*time.Timer
	// closed 限速器已退役（节点关闭/重载）：不再安排新的到期定时器。由 mu 保护。
	closed bool
}

type UserLimitInfo struct {
	UID               int
	SpeedLimit        int
	DeviceLimit       int
	DynamicSpeedLimit int
	ExpireTime        int64
	OverLimit         bool
}

func AddLimiter(nodetype string, tag string, users []panel.UserInfo, aliveList map[int]int) *Limiter {
	l := &Limiter{
		Nodetype:      nodetype,
		UserOnlineIP:  new(sync.Map),
		UserLimitInfo: new(sync.Map),
		SpeedLimiter:  new(sync.Map),
	}
	l.OldUserOnline.Store(new(sync.Map))
	l.SetAlive(&panel.AliveMap{Alive: aliveList})
	uuidmap := make(map[string]int)
	for i := range users {
		uuidmap[users[i].Uuid] = users[i].Id
		userLimit := &UserLimitInfo{}
		userLimit.UID = users[i].Id
		if users[i].SpeedLimit != 0 {
			userLimit.SpeedLimit = users[i].SpeedLimit
		}
		if users[i].DeviceLimit != 0 {
			userLimit.DeviceLimit = users[i].DeviceLimit
		}
		userLimit.OverLimit = false
		l.UserLimitInfo.Store(format.UserTag(tag, users[i].Uuid), userLimit)
	}
	l.UUIDtoUID = uuidmap
	limitLock.Lock()
	limiter[tag] = l
	limitLock.Unlock()
	return l
}

func GetLimiter(tag string) (info *Limiter, err error) {
	limitLock.RLock()
	info, ok := limiter[tag]
	limitLock.RUnlock()
	if !ok {
		return nil, errors.New("not found")
	}
	return info, nil
}

// DeleteLimiter 移除并关闭限速器（停止其全部到期定时器）。调用方应先停止会下发限速的审计循环。
func DeleteLimiter(tag string) {
	limitLock.Lock()
	l := limiter[tag]
	delete(limiter, tag)
	limitLock.Unlock()
	if l != nil {
		l.Close()
	}
}

// Close 退役限速器（节点关闭/重载）：先解除全部临时限速（重载后仍存活的连接持有旧桶，
// 定时器取消后不会再有人恢复它们），桶恢复为用户原本的限速；再停止并清除所有到期定时器，
// 之后不再安排新的定时器。仍在生效的临时限速由审计循环在新限速器上首次上报时重新下发，新连接使用新限速器。
func (l *Limiter) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	l.UserLimitInfo.Range(func(key, value interface{}) bool {
		if u := value.(*UserLimitInfo); u.DynamicSpeedLimit != 0 || u.ExpireTime != 0 {
			u.DynamicSpeedLimit = 0
			u.ExpireTime = 0
			l.refreshSpeedBucketLocked(key.(string), u)
		}
		return true
	})
	for k, t := range l.expireTimers {
		t.Stop()
		delete(l.expireTimers, k)
	}
}

func (l *Limiter) UpdateUser(tag string, added []panel.UserInfo, deleted []panel.UserInfo, modified []panel.UserInfo) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range deleted {
		l.stopExpireTimerLocked(format.UserTag(tag, deleted[i].Uuid))
		l.UserLimitInfo.Delete(format.UserTag(tag, deleted[i].Uuid))
		l.UserOnlineIP.Delete(format.UserTag(tag, deleted[i].Uuid))
		if v, ok := l.SpeedLimiter.LoadAndDelete(format.UserTag(tag, deleted[i].Uuid)); ok {
			// 用户已删除：放开仍持有该桶的连接（连接本身由上层断开）
			v.(*rate.DynamicBucket).Update(0)
		}
		delete(l.UUIDtoUID, deleted[i].Uuid)
	}
	for i := range modified {
		if v, ok := l.UserLimitInfo.Load(format.UserTag(tag, modified[i].Uuid)); ok {
			u := v.(*UserLimitInfo)
			u.SpeedLimit = modified[i].SpeedLimit
			u.DeviceLimit = modified[i].DeviceLimit
			l.UserLimitInfo.Store(format.UserTag(tag, modified[i].Uuid), u)
			// 同时考虑仍在生效的临时限速
			l.refreshSpeedBucketLocked(format.UserTag(tag, modified[i].Uuid), u)
			continue
		}
		limit := int64(determineSpeedLimit(l.SpeedLimit, modified[i].SpeedLimit)) * 1000000 / 8
		l.setBucketRateLocked(format.UserTag(tag, modified[i].Uuid), limit)
	}
	for i := range added {
		userLimit := &UserLimitInfo{
			UID: added[i].Id,
		}
		if added[i].SpeedLimit != 0 {
			userLimit.SpeedLimit = added[i].SpeedLimit
			userLimit.ExpireTime = 0
		}
		if added[i].DeviceLimit != 0 {
			userLimit.DeviceLimit = added[i].DeviceLimit
		}
		userLimit.OverLimit = false
		l.UserLimitInfo.Store(format.UserTag(tag, added[i].Uuid), userLimit)
		l.UUIDtoUID[added[i].Uuid] = added[i].Id
	}
}

func (l *Limiter) UpdateDynamicSpeedLimit(tag, uuid string, limit int, expire time.Time) error {
	return l.setDynamicSpeedLimit(format.UserTag(tag, uuid), limit, expire)
}

func (l *Limiter) setDynamicSpeedLimit(taguuid string, limit int, expire time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		// 已退役：迟到的下发不得再给旧连接加上无人解除的限速
		return errClosed
	}
	v, ok := l.UserLimitInfo.Load(taguuid)
	if !ok {
		return errors.New("not found")
	}
	info := v.(*UserLimitInfo)
	l.stopExpireTimerLocked(taguuid)
	if limit <= 0 {
		info.DynamicSpeedLimit = 0
		info.ExpireTime = 0
	} else {
		info.DynamicSpeedLimit = limit
		info.ExpireTime = expire.Unix()
		if expire.IsZero() {
			info.ExpireTime = 0
		}
		if info.ExpireTime != 0 {
			if isExpired(info.ExpireTime, time.Now()) {
				// 下发时已到期：视为解除
				info.DynamicSpeedLimit = 0
				info.ExpireTime = 0
			} else {
				l.scheduleExpireLocked(taguuid, info.ExpireTime)
			}
		}
	}
	l.refreshSpeedBucketLocked(taguuid, info)
	return nil
}

// isExpired now >= expire 即视为到期（expire 为 Unix 秒，0 表示不过期）
func isExpired(expire int64, now time.Time) bool {
	return expire != 0 && !now.Before(time.Unix(expire, 0))
}

// scheduleExpireLocked 为临时限速安排到期定时器，到期时立即恢复已建立连接的速率。调用方持有 mu。
func (l *Limiter) scheduleExpireLocked(taguuid string, expire int64) {
	if l.closed {
		// 已退役：正在执行的回调或迟到的下发不得重新安排定时器
		return
	}
	if l.expireTimers == nil {
		l.expireTimers = make(map[string]*time.Timer)
	}
	l.expireTimers[taguuid] = time.AfterFunc(time.Until(time.Unix(expire, 0)), func() {
		l.expireUser(taguuid, expire)
	})
}

func (l *Limiter) stopExpireTimerLocked(taguuid string) {
	if t, ok := l.expireTimers[taguuid]; ok {
		t.Stop()
		delete(l.expireTimers, taguuid)
	}
}

// expireUser 定时器回调：在锁内复核到期时间，未被续期才清除。
func (l *Limiter) expireUser(taguuid string, expire int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	v, ok := l.UserLimitInfo.Load(taguuid)
	if !ok {
		delete(l.expireTimers, taguuid)
		return
	}
	u := v.(*UserLimitInfo)
	if u.ExpireTime != expire {
		// 已被续期或解除，对应的新定时器负责
		return
	}
	if !isExpired(u.ExpireTime, time.Now()) {
		// 定时器略早触发：按剩余时间重新安排
		l.scheduleExpireLocked(taguuid, expire)
		return
	}
	delete(l.expireTimers, taguuid)
	l.clearExpiredLocked(taguuid, u)
}

// clearExpiredLocked 清除临时限速并恢复原限速。调用方持有 mu。
func (l *Limiter) clearExpiredLocked(taguuid string, u *UserLimitInfo) {
	u.DynamicSpeedLimit = 0
	u.ExpireTime = 0
	l.stopExpireTimerLocked(taguuid)
	l.refreshSpeedBucketLocked(taguuid, u)
}

// SetDynamicSpeedLimitByUID 按 uid 设置临时限速（Mbps），limit=0 表示立即解除。
func (l *Limiter) SetDynamicSpeedLimitByUID(uid int, limit int, expire time.Time) error {
	found := false
	l.UserLimitInfo.Range(func(key, value interface{}) bool {
		if value.(*UserLimitInfo).UID == uid {
			found = true
			_ = l.setDynamicSpeedLimit(key.(string), limit, expire)
		}
		return true
	})
	if !found {
		return errors.New("not found")
	}
	return nil
}

// ExpireDynamicSpeedLimits 清理已到期的临时限速，恢复到用户原本的限速（定时器之外的兜底）。
func (l *Limiter) ExpireDynamicSpeedLimits() {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.UserLimitInfo.Range(func(key, value interface{}) bool {
		u := value.(*UserLimitInfo)
		if isExpired(u.ExpireTime, now) {
			l.clearExpiredLocked(key.(string), u)
		}
		return true
	})
}

// refreshSpeedBucketLocked 根据当前限速信息原地更新用户的限速桶，已建立的连接立即生效。调用方持有 mu。
func (l *Limiter) refreshSpeedBucketLocked(taguuid string, u *UserLimitInfo) {
	l.setBucketRateLocked(taguuid, l.effectiveRate(u))
}

// effectiveRate 用户当前生效的速率（字节/秒），<=0 表示不限速
func (l *Limiter) effectiveRate(u *UserLimitInfo) int64 {
	userLimit := determineSpeedLimit(u.SpeedLimit, u.DynamicSpeedLimit)
	return int64(determineSpeedLimit(l.SpeedLimit, userLimit)) * 1000000 / 8
}

// setBucketRateLocked 原地设置用户桶的速率。桶一旦创建就不会被替换或移出 map（用户删除除外），
// 因为已建立的连接持有该指针：解除限速只把速率改为不限速，之后重新限速时这些连接同样生效。
// 无限速且尚无桶时不创建，保持原有行为。调用方持有 mu。
func (l *Limiter) setBucketRateLocked(taguuid string, limit int64) {
	if v, ok := l.SpeedLimiter.Load(taguuid); ok {
		v.(*rate.DynamicBucket).Update(limit)
	} else if limit > 0 {
		l.SpeedLimiter.Store(taguuid, rate.NewDynamicBucket(limit))
	}
}

// CheckLimit 检查设备数限制并返回用户的限速桶。alwaysBucket 为 true（节点启用审计，之后可能被下发临时限速）时，
// 即使当前不限速也返回该用户稳定的桶（速率为不限速），使之后下发的限速对已建立的连接同样生效；
// 为 false 时无限速返回 nil，与原有行为一致。
func (l *Limiter) CheckLimit(taguuid string, ip string, noUDPsource bool, alwaysBucket bool) (DynamicBucket *rate.DynamicBucket, Reject bool) {
	// check if ipv4 mapped ipv6
	ip = strings.TrimPrefix(ip, "::ffff:")

	var deviceLimit, uid int
	l.mu.Lock()
	v, ok := l.UserLimitInfo.Load(taguuid)
	if !ok {
		l.mu.Unlock()
		return nil, true
	}
	u := v.(*UserLimitInfo)
	deviceLimit = u.DeviceLimit
	uid = u.UID
	l.mu.Unlock()
	alive := l.alive.Load()
	addr, err := netip.ParseAddr(ip)
	if err == nil && !alive.allowed(uid, addr) {
		return nil, true
	}
	// 所有来源都计入在线；按数字拒绝只用于面板未启用按网段限制、且来源不是普通 UDP 的连接（与原有行为一致）
	if alive.netLimit || !(noUDPsource || l.Nodetype == "hysteria2" || l.Nodetype == "tuic") {
		deviceLimit = 0
	}
	if err == nil {
		oldUserOnline := l.OldUserOnline.Load()
		// Store online user for device limit
		newipMap := new(sync.Map)
		newipMap.Store(ip, uid)
		aliveIp := alive.count[uid]
		// If any device is online
		if v, loaded := l.UserOnlineIP.LoadOrStore(taguuid, newipMap); loaded {
			oldipMap := v.(*sync.Map)
			// If this is a new ip
			if _, loaded := oldipMap.LoadOrStore(ip, uid); !loaded {
				if v, loaded := oldUserOnline.Load(ip); loaded {
					if v.(int) == uid {
						oldUserOnline.Delete(ip)
					}
				} else if deviceLimit > 0 {
					if deviceLimit <= aliveIp {
						oldipMap.Delete(ip)
						return nil, true
					}
				}
			}
		} else if v, ok := oldUserOnline.Load(ip); ok {
			if v.(int) == uid {
				oldUserOnline.Delete(ip)
			}
		} else {
			if deviceLimit > 0 {
				if deviceLimit <= aliveIp {
					l.UserOnlineIP.Delete(taguuid)
					return nil, true
				}
			}
		}
	}

	return l.speedBucket(taguuid, alwaysBucket), false
}

// speedBucket 在锁内按当前限速返回（必要时创建）用户的限速桶；无限速且 alwaysBucket 为 false 时返回 nil。
func (l *Limiter) speedBucket(taguuid string, alwaysBucket bool) *rate.DynamicBucket {
	l.mu.Lock()
	defer l.mu.Unlock()
	v, ok := l.UserLimitInfo.Load(taguuid)
	if !ok {
		return nil
	}
	u := v.(*UserLimitInfo)
	if isExpired(u.ExpireTime, time.Now()) {
		// 临时限速到期（now >= expire）：恢复原限速，不能删除用户信息，否则该用户之后的连接都会被拒绝
		l.clearExpiredLocked(taguuid, u)
	}
	limit := l.effectiveRate(u)
	if limit <= 0 && !alwaysBucket {
		return nil
	}
	if v, ok := l.SpeedLimiter.Load(taguuid); ok {
		// 桶的速率由 setBucketRateLocked 随限速变化原地维护
		return v.(*rate.DynamicBucket)
	}
	d := rate.NewDynamicBucket(limit)
	l.SpeedLimiter.Store(taguuid, d)
	return d
}

func (l *Limiter) GetOnlineDevice() (*[]panel.OnlineUser, error) {
	var onlineUser []panel.OnlineUser
	oldUserOnline := new(sync.Map)
	l.OldUserOnline.Store(oldUserOnline)
	l.UserOnlineIP.Range(func(key, value interface{}) bool {
		taguuid := key.(string)
		ipMap := value.(*sync.Map)
		ipMap.Range(func(key, value interface{}) bool {
			uid := value.(int)
			ip := key.(string)
			oldUserOnline.Store(ip, uid)
			onlineUser = append(onlineUser, panel.OnlineUser{UID: uid, IP: ip})
			return true
		})
		l.UserOnlineIP.Delete(taguuid) // Reset online device
		return true
	})

	return &onlineUser, nil
}

type UserIpList struct {
	Uid    int      `json:"Uid"`
	IpList []string `json:"Ips"`
}

// GetUID 返回 taguuid（tag|uuid）对应的 uid
func (l *Limiter) GetUID(taguuid string) (int, bool) {
	if v, ok := l.UserLimitInfo.Load(taguuid); ok {
		return v.(*UserLimitInfo).UID, true
	}
	return 0, false
}
