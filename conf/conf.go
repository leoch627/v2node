package conf

import (
	"fmt"
	"os"

	"github.com/spf13/viper"
)

const DefaultNodeRetryCount = 1
const DefaultNodeTimeout = 15

type Conf struct {
	LogConfig   LogConfig    `mapstructure:"Log"`
	NodeConfigs []NodeConfig `mapstructure:"Nodes"`
	PprofPort   int          `mapstructure:"PprofPort"`
	Audit       *AuditConfig `mapstructure:"Audit"`
	Warp        *WarpConfig  `mapstructure:"Warp"`
	BlockBT     *bool        `mapstructure:"BlockBT"` // 屏蔽 BitTorrent，默认 true
}

// BlockBTEnabled 不配置时默认屏蔽 BT
func (p *Conf) BlockBTEnabled() bool {
	return p.BlockBT == nil || *p.BlockBT
}

// WarpConfig 回国流量走 Cloudflare WARP（可选）。不配置时默认开启。
type WarpConfig struct {
	Enable   *bool  `mapstructure:"Enable"`   // 默认 true
	Fallback string `mapstructure:"Fallback"` // WARP 不可用时："direct"（默认，按原出口）或 "block"（拦截）
}

// AuditConfig 审计上报配置（可选）。不配置或 Enable=false 时功能完全关闭。
type AuditConfig struct {
	Enable          bool   `mapstructure:"Enable"`
	Endpoint        string `mapstructure:"Endpoint"`
	Token           string `mapstructure:"Token"`
	Interval        int    `mapstructure:"Interval"`        // 上报周期（秒），默认 60
	MaxDestsPerUser int    `mapstructure:"MaxDestsPerUser"` // 每用户每周期上报的目标数上限，默认 50
	MaxUsers        int    `mapstructure:"MaxUsers"`        // 每节点每周期跟踪的用户数上限，默认 20000
	MaxIPsPerUser   int    `mapstructure:"MaxIPsPerUser"`   // 每用户每周期记录的来源 IP 上限，默认 64
	Timeout         int    `mapstructure:"Timeout"`         // 上报 HTTP 超时（秒），默认 10
}

type LogConfig struct {
	Level  string `mapstructure:"Level"`
	Output string `mapstructure:"Output"`
	Access string `mapstructure:"Access"`
}

type NodeConfig struct {
	APIHost    string `mapstructure:"ApiHost"`
	NodeID     int    `mapstructure:"NodeID"`
	Key        string `mapstructure:"ApiKey"`
	Timeout    int    `mapstructure:"Timeout"`
	RetryCount *int   `mapstructure:"RetryCount"`
}

func New() *Conf {
	return &Conf{
		LogConfig: LogConfig{
			Level:  "info",
			Output: "",
			Access: "none",
		},
	}
}

func (p *Conf) LoadFromPath(filePath string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open config file error: %s", err)
	}
	defer f.Close()
	v := viper.New()
	v.SetConfigFile(filePath)
	if err := v.ReadInConfig(); err != nil {
		return fmt.Errorf("read config file error: %s", err)
	}
	if err := v.Unmarshal(p); err != nil {
		return fmt.Errorf("unmarshal config error: %s", err)
	}
	for i := range p.NodeConfigs {
		if p.NodeConfigs[i].RetryCount == nil {
			p.NodeConfigs[i].RetryCount = intPtr(DefaultNodeRetryCount)
		}
	}
	return nil
}

func intPtr(v int) *int {
	return &v
}
