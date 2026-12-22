package rca

// resume.go —— 调查的租约、心跳与孤儿回收（断点续跑的外层）。
//
// 状态机：
//
//	pending --claim--> running(runner_id, heartbeat_at, attempt+1)
//	   ^                    │
//	   │   reaper: 心跳超时且 attempt < max_attempts
//	   └────────────────────┤（重置 pending，同一 finding id → 同一 thread_id 续跑）
//	                        │ 心跳超时且 attempt >= max_attempts → failed
//	                        │ 正常跑完/失败（条件写回 runner_id + status='running'）
//	                        v
//	                     done / failed
//
// 只对 multi_agent 引擎生效（Holmes 不做续跑，沿用旧的 30 分钟清理）；
// 心跳间隔固定 10s（实现细节，不做页面配置），阈值/上限来自 rca_runtime_config。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

const heartbeatInterval = 10 * time.Second

// newRunnerID 生成当前 rcad 实例的租约标识：主机名 + 随机串（重启/多副本必不同）。
func newRunnerID() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "rcad"
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%s-%d", host, time.Now().UnixNano())
	}
	return host + "-" + hex.EncodeToString(b)
}

// startHeartbeat 启动 10s 周期间隔的心跳，返回停止函数（调查结束时调用）。
// 心跳只更新仍由本实例持有的 running 行；更新不到（被回收/被删）无需处理，
// 调查结束时条件写回会兜底丢弃结果。
func (s *Service) startHeartbeat(findingID string) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(heartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, err := s.db.Exec(ctx, `
					UPDATE rca_finding SET heartbeat_at = now()
					WHERE id = $1 AND runner_id = $2 AND status = 'running'`,
					findingID, s.runnerID)
				cancel()
				if err != nil {
					logx.Warnf("调查心跳更新失败 finding=%s: %v", findingID, err)
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// reclaimOrphans 回收心跳超时的 running 调查（reaper）。
//
// 只在正式引擎为 multi_agent 时生效（Holmes 不续跑）。两段式：
//  1. attempt >= max_attempts 的直接落 failed（并写 rca_failed 时间线，
//     与 run() 失败同口径）；
//  2. 其余重置 pending（保留同一 finding id 以复用 LangGraph thread_id），
//     下一轮 runDue 领取时 attempt 再 +1。
func (s *Service) reclaimOrphans(ctx context.Context) {
	if s.cfg.Engine != EngineMultiAgent {
		return
	}
	cfg := s.cachedRuntimeConfig(ctx)

	// 1) 达到重试上限 → 终态 failed
	rows, err := s.db.Query(ctx, `
		UPDATE rca_finding
		SET status = 'failed', error = '调查中断且已达重试上限', finished_at = now()
		WHERE status = 'running' AND engine = $1
		  AND (heartbeat_at IS NULL OR heartbeat_at < now() - make_interval(secs => $2))
		  AND attempt >= $3
		RETURNING id::text, ticket_id::text, COALESCE(incident_id::text, '')`,
		EngineMultiAgent, cfg.OrphanAfterSeconds, cfg.MaxAttempts)
	if err != nil {
		logx.Error("孤儿调查超限收尾失败", "err", err)
		return
	}
	type failedJob struct{ id, ticketID, incidentID string }
	var failed []failedJob
	for rows.Next() {
		var j failedJob
		if err := rows.Scan(&j.id, &j.ticketID, &j.incidentID); err != nil {
			logx.Error("读取超限孤儿失败", "err", err)
			break
		}
		failed = append(failed, j)
	}
	rows.Close()
	for _, j := range failed {
		msg := fmt.Sprintf("根因分析未完成：调查中断且已达重试上限（%d 次）", cfg.MaxAttempts)
		if j.incidentID != "" {
			_ = s.tickets.IncidentSystemEventAs(ctx, j.incidentID, "rca_failed", "根因分析", msg)
		} else {
			_ = s.tickets.SystemEvent(ctx, j.ticketID, "rca_failed", msg)
		}
		logx.Warnf("调查心跳超时且已达重试上限，置 failed finding=%s ticket=%s attempt>=%d",
			j.id, j.ticketID, cfg.MaxAttempts)
	}

	// 2) 未达上限 → 重置 pending，下一轮重领（同 id 续跑）
	rows2, err := s.db.Query(ctx, `
		UPDATE rca_finding
		SET status = 'pending', runner_id = '', heartbeat_at = NULL, not_before = now()
		WHERE status = 'running' AND engine = $1
		  AND (heartbeat_at IS NULL OR heartbeat_at < now() - make_interval(secs => $2))
		  AND attempt < $3
		RETURNING id::text, ticket_id::text, COALESCE(incident_id::text, ''), attempt`,
		EngineMultiAgent, cfg.OrphanAfterSeconds, cfg.MaxAttempts)
	if err != nil {
		logx.Error("重置孤儿调查失败", "err", err)
		return
	}
	defer rows2.Close()
	for rows2.Next() {
		var id, ticketID, incidentID string
		var attempt int
		if err := rows2.Scan(&id, &ticketID, &incidentID, &attempt); err != nil {
			logx.Error("读取已回收孤儿失败", "err", err)
			break
		}
		logx.Infof("回收孤儿调查，重置 pending finding=%s ticket=%s incident=%s attempt=%d",
			id, ticketID, incidentID, attempt)
	}
	if err := rows2.Err(); err != nil {
		logx.Error("遍历已回收孤儿失败", "err", err)
	}
}
