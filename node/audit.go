package node

import (
	"context"
	"net/http"

	log "github.com/sirupsen/logrus"
	"github.com/wyx2685/v2node/audit"
	"github.com/wyx2685/v2node/common/task"
)

var auditHTTPClient = &http.Client{}

// startAuditTask 启用审计时为本节点注册采集器并启动定时上报；未启用时什么都不做。
func (c *Controller) startAuditTask() {
	col := audit.Register(c.tag, c.limiter.GetUID)
	if col == nil {
		return
	}
	cfg := audit.CurrentConfig()
	c.auditReporter = &audit.Reporter{
		Collector: col,
		NodeID:    c.info.Id,
		NodeType:  c.info.Type,
		Config:    cfg,
		Applier:   c.limiter,
		Client:    auditHTTPClient,
	}
	c.auditPeriodic = &task.Task{
		Name:     "auditReportTask",
		Interval: cfg.Interval,
		Execute:  c.auditReportTask,
		ReloadCh: c.server.ReloadCh,
	}
	log.WithField("tag", c.tag).Info("Start audit report")
	_ = c.auditPeriodic.Start(false)
}

// auditReportTask 上报失败只记录日志并丢弃本周期数据，始终返回 nil，避免任务退出。
func (c *Controller) auditReportTask(ctx context.Context) error {
	r := c.auditReporter
	if r == nil {
		return nil
	}
	applied, err := r.Report(ctx)
	if err != nil {
		log.WithFields(log.Fields{
			"tag": c.tag,
			"err": err,
		}).Warn("Audit report failed")
		return nil
	}
	if applied > 0 {
		log.WithField("tag", c.tag).Infof("Audit: applied %d speed limits", applied)
	}
	return nil
}

func (c *Controller) stopAuditTask() {
	if c.auditPeriodic != nil {
		c.auditPeriodic.Close()
		c.auditPeriodic = nil
	}
	if c.auditReporter != nil {
		audit.Unregister(c.tag)
		c.auditReporter = nil
	}
}
