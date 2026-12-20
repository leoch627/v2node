package node

import (
	"context"
	"net/http"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/wyx2685/v2node/audit"
	"github.com/wyx2685/v2node/conf"
)

var auditHTTPClient = &http.Client{}

// auditLoop 审计上报循环。不使用 common/task：那里超时会触发整个代理重载，
// 而审计上报超时只应取消本次请求并丢弃该周期数据。
type auditLoop struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func newAuditLoop() *auditLoop {
	ctx, cancel := context.WithCancel(context.Background())
	return &auditLoop{ctx: ctx, cancel: cancel, done: make(chan struct{})}
}

// startAuditTask 启用审计时为本节点注册采集器并启动定时上报；未启用时什么都不做。
func (c *Controller) startAuditTask() {
	var fromPanel *conf.AuditConfig
	if c.info != nil && c.info.Common != nil && c.info.Common.Audit != nil {
		a := c.info.Common.Audit
		fromPanel = &conf.AuditConfig{
			Enable:          a.Enable,
			Endpoint:        a.Endpoint,
			Token:           a.Token,
			Interval:        a.Interval,
			MaxDestsPerUser: a.MaxDestsPerUser,
			MaxUsers:        a.MaxUsers,
			MaxIPsPerUser:   a.MaxIPsPerUser,
			Timeout:         a.Timeout,
		}
	}
	cfg, ok, source := audit.Resolve(fromPanel)
	if !ok {
		if fromPanel != nil {
			log.WithField("tag", c.tag).Info("Audit disabled by panel")
		}
		return
	}
	if source == audit.SourcePanel && audit.InsecureEndpoint(cfg.Endpoint) {
		log.WithField("tag", c.tag).Warn("Audit endpoint from panel is not https: the token and user data are sent in plaintext")
	}
	col := audit.RegisterWith(c.tag, cfg, c.limiter.GetUID)
	c.auditReporter = &audit.Reporter{
		Collector: col,
		NodeID:    c.info.Id,
		NodeType:  c.info.Type,
		Config:    cfg,
		Applier:   c.limiter,
		Client:    auditHTTPClient,
	}
	loop := newAuditLoop()
	c.auditLoop = loop
	log.WithFields(log.Fields{"tag": c.tag, "source": source}).Info("Start audit report")
	go c.runAuditLoop(loop, c.auditReporter, cfg.Interval, audit.FirstReportDelay)
}

func (c *Controller) runAuditLoop(loop *auditLoop, r *audit.Reporter, interval, first time.Duration) {
	defer close(loop.done)
	// 启动（含重载）后尽快上报一次：分析端在响应中会重新下发本节点所有生效中的限速，
	// 重载丢失的临时限速因此能很快恢复，而不必等满一个周期。
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-loop.ctx.Done():
			return
		case <-timer.C:
		}
		c.auditReportOnce(loop.ctx, r)
		timer.Reset(interval)
	}
}

// auditReportOnce 执行一次上报。超时只取消本次请求，失败只记录日志并丢弃本周期数据。
func (c *Controller) auditReportOnce(parent context.Context, r *audit.Reporter) {
	ctx, cancel := context.WithTimeout(parent, r.Config.Timeout)
	defer cancel()
	applied, err := r.Report(ctx)
	if err != nil {
		if parent.Err() != nil {
			return // 节点关闭/重载中
		}
		log.WithFields(log.Fields{
			"tag": c.tag,
			"err": err,
		}).Warn("Audit report failed")
		return
	}
	if applied > 0 {
		log.WithField("tag", c.tag).Infof("Audit: applied %d speed limits", applied)
	}
}

func (c *Controller) stopAuditTask() {
	if c.auditLoop != nil {
		loop := c.auditLoop
		// 取消正在进行的上报并等待循环退出（不会因分析端缓慢而阻塞重载）
		loop.cancel()
		<-loop.done
		c.auditLoop = nil
		log.WithField("tag", c.tag).Warn("Audit report stopped")
	}
	if c.auditReporter != nil {
		audit.Unregister(c.tag)
		c.auditReporter = nil
	}
}
