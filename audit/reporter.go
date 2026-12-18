package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Dest 目标汇总
type Dest struct {
	Host    string `json:"host"`
	Port    uint32 `json:"port"`
	Network string `json:"network"`
	Conns   int    `json:"conns"`
}

// UserReport 单个用户的周期数据
type UserReport struct {
	UID   int      `json:"uid"`
	Up    int64    `json:"up"`
	Down  int64    `json:"down"`
	IPs   []string `json:"ips"`
	Dests []Dest   `json:"dests"`
}

// Payload 上报内容
type Payload struct {
	NodeID   int          `json:"node_id"`
	NodeType string       `json:"node_type"`
	Ts       int64        `json:"ts"`
	Interval int          `json:"interval"`
	Users    []UserReport `json:"users"`
}

// Limit 分析端下发的限速指令
type Limit struct {
	UID       int   `json:"uid"`
	SpeedMbps int   `json:"speed_mbps"`
	Expire    int64 `json:"expire"`
}

// Response 分析端响应
type Response struct {
	Limits []Limit `json:"limits"`
}

// LimitApplier 应用限速（由 limiter.Limiter 实现）
type LimitApplier interface {
	// SetDynamicSpeedLimitByUID 设置用户临时限速，mbps=0 表示解除
	SetDynamicSpeedLimitByUID(uid int, mbps int, expire time.Time) error
	// ExpireDynamicSpeedLimits 清理已到期的临时限速
	ExpireDynamicSpeedLimits()
}

// 未给出到期时间时的默认限速时长
const defaultLimitDuration = 24 * time.Hour

const maxResponseBytes = 1 << 20

// Reporter 单个节点的上报器
type Reporter struct {
	Collector *Collector
	NodeID    int
	NodeType  string
	Config    Config
	Applier   LimitApplier
	Client    *http.Client
	Now       func() time.Time
}

func (r *Reporter) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// BuildPayload 取出本周期数据并构造上报内容
func (r *Reporter) BuildPayload() *Payload {
	return &Payload{
		NodeID:   r.NodeID,
		NodeType: r.NodeType,
		Ts:       r.now().Unix(),
		Interval: int(r.Config.Interval / time.Second),
		Users:    r.Collector.Snapshot(),
	}
}

// Report 执行一次上报并应用返回的限速。失败时本周期数据直接丢弃。
func (r *Reporter) Report(ctx context.Context) (int, error) {
	if r.Applier != nil {
		r.Applier.ExpireDynamicSpeedLimits()
	}
	p := r.BuildPayload()
	resp, err := r.post(ctx, p)
	if err != nil {
		return 0, err
	}
	return r.ApplyLimits(resp.Limits), nil
}

func (r *Reporter) post(ctx context.Context, p *Payload) (*Response, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	timeout := r.Config.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Config.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "v2node-audit")
	if r.Config.Token != "" {
		req.Header.Set("Authorization", "Bearer "+r.Config.Token)
	}
	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes))
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("audit endpoint returned status %d", res.StatusCode)
	}
	out := &Response{}
	if len(bytes.TrimSpace(data)) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return nil, fmt.Errorf("decode audit response: %w", err)
	}
	return out, nil
}

// ApplyLimits 应用限速列表，返回成功应用的条数。未出现在列表中的用户保持不变。
func (r *Reporter) ApplyLimits(limits []Limit) int {
	if r.Applier == nil {
		return 0
	}
	now := r.now()
	n := 0
	for _, l := range limits {
		if l.UID <= 0 || l.SpeedMbps < 0 {
			continue
		}
		var expire time.Time
		if l.SpeedMbps > 0 {
			if l.Expire <= 0 {
				expire = now.Add(defaultLimitDuration)
			} else {
				expire = time.Unix(l.Expire, 0)
				if !expire.After(now) {
					// 已过期的限速指令视为解除
					l.SpeedMbps = 0
					expire = time.Time{}
				}
			}
		}
		if err := r.Applier.SetDynamicSpeedLimitByUID(l.UID, l.SpeedMbps, expire); err == nil {
			n++
		}
	}
	return n
}
