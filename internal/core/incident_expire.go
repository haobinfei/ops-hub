package core

// 过期实例回收（方案 B · M1）。
//
// 为什么需要它：incident 的关闭靠"所有告警都不再 firing"判定，但共享资源
// （外部 DB）常常没有"恢复"信号 —— 探针不发了，实例就永远挂着。
// 一直挂着的老实例会继续吸收新告警（时间窗只能挡住跨窗口的），
// 于是三天前那张实例把今天的告警吸走，值班看到的是一张老单。
//
// 所以按 updated_at 兜底收尾：超过 2×时间窗没有新告警，就标 resolved。

import (
	"context"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// incidentExpireAfter 多久没活动就收尾。取 2×合并时间窗：
// 比窗口长，避免把还在活跃的实例误收；比一天短，避免老单长期霸占键。
const incidentExpireAfter = 4 * time.Hour

func (s *Server) startIncidentExpire(ctx context.Context) {
	if s.incidents == nil {
		return
	}
	go func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.expireIncidents(ctx)
		}
	}()
}

func (s *Server) expireIncidents(ctx context.Context) {
	n, err := s.incidents.ExpireStale(ctx, incidentExpireAfter)
	if err != nil {
		logx.Ctx(ctx).Error("回收过期故障实例失败", "err", err)
		return
	}
	if n > 0 {
		// 收到的不只是"没恢复"，也可能是"没人处理" —— 这两种都要让人看见
		logx.Ctx(ctx).Info("回收过期故障实例", "count", n,
			"window_hours", incidentExpireAfter.Hours())
	}
}
