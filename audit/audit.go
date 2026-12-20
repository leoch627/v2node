// Package audit 采集每个节点、每个用户的审计数据（独立字节计数、来源 IP、目标地址），
// 定期上报给分析端，并按返回的 limits 下发临时限速。
//
// 配置可来自本地 config.json 的 Audit 块，也可由面板随节点配置下发（面板优先，见 Resolve）。
// 未配置或未启用 Audit 时，Get 始终返回 nil，调用方不做任何额外处理，行为与原来一致。
package audit

import (
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/wyx2685/v2node/conf"
)

const (
	DefaultInterval        = 60
	MinInterval            = 10
	DefaultMaxDestsPerUser = 50
	DefaultMaxUsers        = 20000
	DefaultMaxIPsPerUser   = 64
	DefaultTimeout         = 10
	// MaxTimeout 上报请求超时上限（秒）；同时不超过半个周期
	MaxTimeout = 30
	// FirstReportDelay 节点启动（含重载）后首次上报的延迟：立即上报，使分析端重新下发的限速尽快恢复
	FirstReportDelay = 0 * time.Second
	// 每用户周期内最多跟踪的不同目标数 = MaxDestsPerUser * destTrackFactor（不少于 minDestTrack）
	destTrackFactor = 4
	minDestTrack    = 200
	// 每节点周期内最多跟踪的目标条目总数
	maxTotalDests = 200000
	// 用户连续空闲多少个周期后从采集器中移除
	idleRoundsBeforeEvict = 3
)

// Config 规范化后的配置
type Config struct {
	Endpoint        string
	Token           string
	Interval        time.Duration
	MaxDestsPerUser int
	MaxUsers        int
	MaxIPsPerUser   int
	Timeout         time.Duration
}

var (
	enabled    atomic.Bool // 本地配置开启，或至少有一个节点按面板下发的配置开启
	localOn    atomic.Bool // 本地配置（config.json 的 Audit 块）是否开启
	registered atomic.Int64
	cfgMu      sync.RWMutex
	current    Config
	localRaw   *conf.AuditConfig
	collectors sync.Map // tag -> *Collector
)

// Normalize 校验并填充默认值；返回 false 表示功能关闭。
func Normalize(c *conf.AuditConfig) (Config, bool) {
	if c == nil || !c.Enable || c.Endpoint == "" {
		return Config{}, false
	}
	out := Config{
		Endpoint:        c.Endpoint,
		Token:           c.Token,
		Interval:        time.Duration(c.Interval) * time.Second,
		MaxDestsPerUser: c.MaxDestsPerUser,
		MaxUsers:        c.MaxUsers,
		MaxIPsPerUser:   c.MaxIPsPerUser,
		Timeout:         time.Duration(c.Timeout) * time.Second,
	}
	if c.Interval <= 0 {
		out.Interval = DefaultInterval * time.Second
	} else if c.Interval < MinInterval {
		out.Interval = MinInterval * time.Second
	}
	if out.MaxDestsPerUser <= 0 {
		out.MaxDestsPerUser = DefaultMaxDestsPerUser
	}
	if out.MaxUsers <= 0 {
		out.MaxUsers = DefaultMaxUsers
	}
	if out.MaxIPsPerUser <= 0 {
		out.MaxIPsPerUser = DefaultMaxIPsPerUser
	}
	if c.Timeout <= 0 {
		out.Timeout = DefaultTimeout * time.Second
	}
	if out.Timeout > MaxTimeout*time.Second {
		out.Timeout = MaxTimeout * time.Second
	}
	// 超时不超过半个周期，保证上报不会堆积
	if out.Timeout > out.Interval/2 {
		out.Timeout = out.Interval / 2
	}
	return out, true
}

// Init 根据本地配置（config.json 的 Audit 块）开启或关闭审计功能。启动和重载配置时调用，
// 此时所有节点都已关闭，旧的采集器一并清空；节点启动时再按 Resolve 的结果逐个注册。
func Init(c *conf.AuditConfig) {
	cfg, ok := Normalize(c)
	cfgMu.Lock()
	current = cfg
	if c != nil {
		cp := *c
		localRaw = &cp
	} else {
		localRaw = nil
	}
	cfgMu.Unlock()
	localOn.Store(ok)
	if ok && InsecureEndpoint(cfg.Endpoint) {
		log.Warnf("Audit endpoint %s is not https: the token and user data are sent in plaintext; use https unless the analyzer is on localhost", redactURL(cfg.Endpoint))
	}
	collectors.Range(func(k, _ any) bool {
		collectors.Delete(k)
		return true
	})
	registered.Store(0)
	refreshEnabled()
}

func refreshEnabled() {
	enabled.Store(localOn.Load() || registered.Load() > 0)
}

// Source 配置来源
const (
	SourceNone  = ""
	SourceLocal = "local"
	SourcePanel = "panel"
)

// Resolve 计算某个节点实际使用的审计配置。
//
//   - 面板下发了 audit 块：以面板为准。面板 enable=false 表示强制关闭（即使本地开启）；
//     enable=true 时面板给出的字段覆盖本地同名字段，面板没给的（如 Timeout、MaxUsers）沿用本地值或默认值。
//   - 面板没下发：沿用本地配置（与旧版本行为一致）。
func Resolve(fromPanel *conf.AuditConfig) (Config, bool, string) {
	cfgMu.RLock()
	local := localRaw
	cur := current
	cfgMu.RUnlock()
	if fromPanel == nil {
		if localOn.Load() {
			return cur, true, SourceLocal
		}
		return Config{}, false, SourceNone
	}
	if !fromPanel.Enable {
		return Config{}, false, SourceNone
	}
	merged := conf.AuditConfig{}
	if local != nil {
		merged = *local
	}
	merged.Enable = true
	if fromPanel.Endpoint != "" {
		merged.Endpoint = fromPanel.Endpoint
	}
	if fromPanel.Token != "" {
		merged.Token = fromPanel.Token
	}
	if fromPanel.Interval > 0 {
		merged.Interval = fromPanel.Interval
	}
	if fromPanel.MaxDestsPerUser > 0 {
		merged.MaxDestsPerUser = fromPanel.MaxDestsPerUser
	}
	if fromPanel.MaxUsers > 0 {
		merged.MaxUsers = fromPanel.MaxUsers
	}
	if fromPanel.MaxIPsPerUser > 0 {
		merged.MaxIPsPerUser = fromPanel.MaxIPsPerUser
	}
	if fromPanel.Timeout > 0 {
		merged.Timeout = fromPanel.Timeout
	}
	cfg, ok := Normalize(&merged)
	if !ok {
		return Config{}, false, SourceNone
	}
	return cfg, true, SourcePanel
}

// Enabled 审计功能是否开启
func Enabled() bool {
	return enabled.Load()
}

// CurrentConfig 返回当前配置（仅在 Enabled 时有意义）
func CurrentConfig() Config {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return current
}

// Register 按本地配置为节点 tag 创建采集器。本地配置关闭时返回 nil。
func Register(tag string, resolveUID func(email string) (int, bool)) *Collector {
	if !localOn.Load() {
		return nil
	}
	return RegisterWith(tag, CurrentConfig(), resolveUID)
}

// RegisterWith 用指定配置（通常来自 Resolve）为节点 tag 创建采集器。
func RegisterWith(tag string, cfg Config, resolveUID func(email string) (int, bool)) *Collector {
	c := NewCollector(cfg, resolveUID)
	if _, loaded := collectors.Swap(tag, c); !loaded {
		registered.Add(1)
	}
	refreshEnabled()
	return c
}

// Unregister 移除节点采集器
func Unregister(tag string) {
	if _, loaded := collectors.LoadAndDelete(tag); loaded {
		registered.Add(-1)
	}
	refreshEnabled()
}

// Get 返回 tag 对应的采集器；功能关闭或未注册时返回 nil（热路径，开销极小）。
func Get(tag string) *Collector {
	if !enabled.Load() {
		return nil
	}
	if v, ok := collectors.Load(tag); ok {
		return v.(*Collector)
	}
	return nil
}

// InsecureEndpoint 地址不是 https 且不是本机回环地址时返回 true
func InsecureEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return true
	}
	if strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return false
	}
	return true
}

// redactURL 日志中只保留 scheme://host/path
func redactURL(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "(invalid url)"
	}
	return u.Scheme + "://" + u.Host + u.Path
}
