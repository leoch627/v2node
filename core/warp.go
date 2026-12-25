package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/conf"
	"github.com/xtls/xray-core/common"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/net/cnc"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/outbound"
	coreConf "github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/pipe"
)

// 回国流量（geosite:cn / geoip:cn）默认走 Cloudflare WARP，不需要面板下发路由规则。
//
// 路由规则始终指向 warpTag，由 warpOutbound 逐连接决定去向：隧道正常走 WARP，
// 未就绪或断线时按 Fallback 回退（默认直连，或该节点的 default_out）。这样切换时不用重建路由。
const (
	warpTag           = "warp_cn"
	warpFallbackBlock = "block"

	warpProbeRetries = 3
	// 连续不通这么久、且账号也够旧时才换新账号，避免频繁注册
	warpReregisterAfter = time.Hour
	warpAccountMinAge   = 24 * time.Hour
)

var (
	warpDomains = []string{"geosite:cn"}
	warpIPs     = []string{"geoip:cn"}
	// 部分网络会封 2408，依次尝试 WARP 的其他端口
	warpPorts = []int{2408, 500, 1701, 4500}

	warpProbeURL    = "http://cp.cloudflare.com/generate_204"
	warpAccountPath = "/etc/v2node/warp.json"
	geoAssetDir     = "/etc/v2node"

	warpProbeInterval = 30 * time.Second
	warpProbeTimeout  = 6 * time.Second
	warpRetryMin      = 5 * time.Second
	warpRetryMax      = 5 * time.Minute

	// 跨重载保留：上一个实例的隧道正常时，重载后直接使用 WARP，不先回退
	warpWasHealthy atomic.Bool
	warpPortIndex  atomic.Int32
)

func warpEnabled(c *conf.WarpConfig) bool {
	return c == nil || c.Enable == nil || *c.Enable
}

// useGeoAssetDir 让内核能找到 geo 文件。安装脚本把它们放在 /etc/v2node，
// 而内核默认只在程序所在目录和 /usr/share/xray 等位置查找。
func useGeoAssetDir() {
	if os.Getenv("XRAY_LOCATION_ASSET") != "" || os.Getenv("xray.location.asset") != "" {
		return
	}
	hasGeo := func(dir string) bool {
		for _, f := range []string{"geoip.dat", "geosite.dat"} {
			if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
				return false
			}
		}
		return true
	}
	if exe, err := os.Executable(); err == nil && hasGeo(filepath.Dir(exe)) {
		return
	}
	if hasGeo(geoAssetDir) {
		_ = os.Setenv("XRAY_LOCATION_ASSET", geoAssetDir)
	}
}

// addWarpRules 把 WARP 规则放在面板自定义规则之后、default_out 之前，
// 所以面板里已有的 block / route 规则优先。返回新规则列表和各入站的 default_out 出站。
// 所有入站共用一组规则，避免一机多节点时重复加载 geo 数据。
func addWarpRules(rules []json.RawMessage, infos []*panel.NodeInfo) ([]json.RawMessage, map[string]string, error) {
	tags := make([]string, 0, len(infos))
	for _, info := range infos {
		tags = append(tags, info.Tag)
	}
	var warpRules []json.RawMessage
	for key, match := range map[string][]string{"domain": warpDomains, "ip": warpIPs} {
		raw, err := json.Marshal(map[string]interface{}{
			"inboundTag":  tags,
			key:           match,
			"outboundTag": warpTag,
		})
		if err != nil {
			return nil, nil, err
		}
		warpRules = append(warpRules, raw)
	}
	// 先单独构建一次：geo 文件缺失或损坏时只停用 WARP，不影响节点启动
	config, err := (&coreConf.RouterConfig{RuleList: warpRules}).Build()
	if err != nil {
		return nil, nil, err
	}
	for _, rule := range config.Rule {
		if _, err := rule.BuildCondition(); err != nil {
			return nil, nil, err
		}
	}

	var head, tail []json.RawMessage
	defaultOut := make(map[string]string)
	for _, raw := range rules {
		var rule struct {
			InboundTag  string `json:"inboundTag"`
			Network     string `json:"network"`
			OutboundTag string `json:"outboundTag"`
		}
		if err := json.Unmarshal(raw, &rule); err != nil {
			return nil, nil, err
		}
		if _, done := defaultOut[rule.InboundTag]; done && rule.InboundTag != "" {
			continue // default_out 已接住该入站的全部流量，后面的规则本来就不会命中
		}
		if rule.InboundTag != "" && rule.Network == "tcp,udp" {
			defaultOut[rule.InboundTag] = rule.OutboundTag
			tail = append(tail, raw)
			continue
		}
		head = append(head, raw)
	}
	return append(append(head, warpRules...), tail...), defaultOut, nil
}

// warpOutbound 是 WARP 规则指向的出站
type warpOutbound struct {
	server     *core.Instance
	ohm        outbound.Manager
	defaultOut map[string]string // 入站 tag -> 回退出站 tag
	block      bool

	ready  atomic.Bool
	mu     sync.RWMutex
	tunnel outbound.Handler
	closed bool
	cancel context.CancelFunc
	done   chan struct{} // run 退出后关闭
}

func newWarpOutbound(server *core.Instance, c *conf.WarpConfig, defaultOut map[string]string) *warpOutbound {
	return &warpOutbound{
		server:     server,
		ohm:        server.GetFeature(outbound.ManagerType()).(outbound.Manager),
		defaultOut: defaultOut,
		block:      c != nil && c.Fallback == warpFallbackBlock,
	}
}

func (w *warpOutbound) Tag() string                          { return warpTag }
func (w *warpOutbound) SenderSettings() *serial.TypedMessage { return nil }
func (w *warpOutbound) ProxySettings() *serial.TypedMessage  { return nil }

func (w *warpOutbound) Start() error {
	ctx, cancel := context.WithCancel(context.Background())
	w.mu.Lock()
	w.cancel = cancel
	w.done = make(chan struct{})
	w.mu.Unlock()
	account, err := loadWarpAccount(warpAccountPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.WithError(err).Warn("WARP: 账号文件无法读取，将重新注册")
	}
	if account != nil && warpWasHealthy.Load() {
		if err := w.open(account); err == nil {
			w.ready.Store(true)
		}
	}
	go func() {
		defer close(w.done)
		w.run(ctx, account)
	}()
	return nil
}

func (w *warpOutbound) Close() error {
	w.mu.Lock()
	w.closed = true
	cancel, done := w.cancel, w.done
	w.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done // 等 run 退出，避免重载后新旧两个实例同时改共享状态
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tunnel != nil {
		common.Close(w.tunnel)
		w.tunnel = nil
	}
	return nil
}

func (w *warpOutbound) Dispatch(ctx context.Context, link *transport.Link) {
	if w.ready.Load() {
		if tunnel := w.current(); tunnel != nil {
			tunnel.Dispatch(ctx, link)
			return
		}
	}
	h := w.fallback(ctx)
	if h == nil {
		common.Interrupt(link.Writer)
		common.Interrupt(link.Reader)
		return
	}
	if outbounds := session.OutboundsFromContext(ctx); len(outbounds) > 0 {
		outbounds[len(outbounds)-1].Tag = h.Tag()
	}
	h.Dispatch(ctx, link)
}

func (w *warpOutbound) fallback(ctx context.Context) outbound.Handler {
	if w.block {
		return nil
	}
	if in := session.InboundFromContext(ctx); in != nil {
		if tag, ok := w.defaultOut[in.Tag]; ok {
			return w.ohm.GetHandler(tag) // 出站不存在时返回 nil，与 default_out 原行为一致
		}
	}
	return w.ohm.GetDefaultHandler()
}

func (w *warpOutbound) current() outbound.Handler {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.tunnel
}

// open 建立一条新隧道并替换旧的
func (w *warpOutbound) open(account *warpAccount) error {
	port := warpPorts[int(warpPortIndex.Load())%len(warpPorts)]
	config, err := buildWarpTunnel(account, port)
	if err != nil {
		return err
	}
	obj, err := core.CreateObject(w.server, config)
	if err != nil {
		return err
	}
	tunnel := obj.(outbound.Handler)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		common.Close(tunnel)
		return net.ErrClosed
	}
	if w.tunnel != nil {
		common.Close(w.tunnel)
	}
	w.tunnel = tunnel
	return nil
}

func buildWarpTunnel(account *warpAccount, port int) (*core.OutboundHandlerConfig, error) {
	settings, err := json.Marshal(map[string]interface{}{
		"secretKey":   account.PrivateKey,
		"address":     account.Addresses,
		"reserved":    account.Reserved,
		"mtu":         1280,
		"noKernelTun": true, // 用用户态协议栈，不改系统网卡和路由
		"peers": []map[string]interface{}{{
			"publicKey": account.PeerPublicKey,
			"endpoint":  net.JoinHostPort(account.Endpoint, fmt.Sprint(port)),
		}},
	})
	if err != nil {
		return nil, err
	}
	raw := json.RawMessage(settings)
	return (&coreConf.OutboundDetourConfig{
		Tag:      warpTag + "_tunnel",
		Protocol: "wireguard",
		Settings: &raw,
		StreamSetting: &coreConf.StreamConfig{
			SocketSettings: &coreConf.SocketConfig{DomainStrategy: "UseIPv4v6"},
		},
	}).Build()
}

func (w *warpOutbound) setReady(ready bool) {
	warpWasHealthy.Store(ready)
	if w.ready.Swap(ready) == ready {
		return
	}
	if ready {
		log.Warn("WARP: 已连接，回国流量走 WARP") // 用 Warn：节点日志级别多为 warning，否则只看得到断开、看不到恢复
	} else if w.block {
		log.Warn("WARP: 已断开，回国流量暂时拦截")
	} else {
		log.Warn("WARP: 已断开，回国流量暂时不走 WARP")
	}
}

// run 负责注册账号、探测隧道和断线重连，直到 ctx 取消
func (w *warpOutbound) run(ctx context.Context, account *warpAccount) {
	delay := warpRetryMin
	backoff := func() bool {
		ok := sleepCtx(ctx, delay)
		delay = min(delay*2, warpRetryMax)
		return ok
	}
	lastHealthy := time.Now()
	for ctx.Err() == nil {
		if account == nil {
			inChina, err := inMainlandChina(ctx)
			if inChina {
				log.Info("WARP: 节点在中国大陆，不启用回国走 WARP")
				return
			}
			var created *warpAccount
			if err == nil {
				created, err = registerWarp(ctx)
			}
			if err != nil {
				if ctx.Err() == nil {
					log.WithError(err).Warn("WARP: 注册失败，稍后重试")
				}
				if !backoff() {
					return
				}
				continue
			}
			account = created
			if err := saveWarpAccount(warpAccountPath, account); err != nil {
				log.WithError(err).Warn("WARP: 保存账号失败，下次启动会重新注册")
			}
		}

		var err error
		if w.current() == nil {
			err = w.open(account)
		}
		if err == nil {
			err = w.probe(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			w.setReady(true)
			lastHealthy = time.Now()
			delay = warpRetryMin
			if !sleepCtx(ctx, warpProbeInterval) {
				return
			}
			continue
		}

		w.setReady(false)
		log.WithError(err).Debug("WARP: 隧道不通，换端口重连")
		if time.Since(lastHealthy) > warpReregisterAfter && time.Since(account.CreatedAt) > warpAccountMinAge {
			log.Warn("WARP: 长时间连不上，重新注册账号")
			account = nil
			lastHealthy = time.Now()
		}
		if !backoff() {
			return
		}
		if account != nil {
			warpPortIndex.Store((warpPortIndex.Load() + 1) % int32(len(warpPorts)))
			if err := w.open(account); err != nil {
				log.WithError(err).Warn("WARP: 建立隧道失败")
			}
		}
	}
}

// probe 通过隧道访问探测地址，连续失败 warpProbeRetries 次才算不通
func (w *warpOutbound) probe(ctx context.Context) error {
	client := &http.Client{
		Timeout: warpProbeTimeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
				return w.dial(addr)
			},
		},
	}
	var err error
	for i := 0; i < warpProbeRetries; i++ {
		if i > 0 && !sleepCtx(ctx, time.Second) {
			return ctx.Err()
		}
		var req *http.Request
		if req, err = http.NewRequestWithContext(ctx, http.MethodGet, warpProbeURL, nil); err != nil {
			return err
		}
		var resp *http.Response
		if resp, err = client.Do(req); err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusNoContent {
			return nil
		}
		err = fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return err
}

// dial 直接经隧道建立连接，不经过 dispatcher，所以不会计入用户流量和审计
func (w *warpOutbound) dial(addr string) (net.Conn, error) {
	tunnel := w.current()
	if tunnel == nil {
		return nil, net.ErrClosed
	}
	dest, err := xnet.ParseDestination("tcp:" + addr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	ctx = session.ContextWithOutbounds(ctx, []*session.Outbound{{Target: dest, Tag: warpTag}})
	upReader, upWriter := pipe.New(pipe.WithSizeLimit(64 * 1024))
	downReader, downWriter := pipe.New(pipe.WithSizeLimit(64 * 1024))
	go func() {
		defer cancel()
		tunnel.Dispatch(ctx, &transport.Link{Reader: upReader, Writer: downWriter})
	}()
	return cnc.NewConnection(
		cnc.ConnectionInputMulti(upWriter),
		cnc.ConnectionOutputMulti(downReader),
		cnc.ConnectionOnClose(closerFunc(cancel)),
	), nil
}

type closerFunc func()

func (f closerFunc) Close() error {
	f()
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
