package core

// 僵死运行态发布单的兜底扫描。
//
// 异步执行段（start / release / retry / rollback 的后台 goroutine）正常会自己把单收尾到
// observing / succeeded / failed / rolled_back。但两种情况会让单停在中间态：
//   - 进程重启：后台 goroutine 随进程消失，单停在 promoting_next / promoting_main / rolling_back；
//   - 极端情况下收尾写库失败。
//
// 中间态是 RunningStates，占着「同一应用同时只有一张运行单」的并发锁（部分唯一索引），
// 不兜底的话该应用以后建单/审批全被挡（issue #5 演练里的 R-4B3840 就是这么卡死的）。
//
// 周期扫描「运行态 + updated_at 超过 releaseStaleAfter() 没动过」的单：
// 把还挂着的 running 执行记录收尾成 failed，再把单转 failed（failed 可 retry / rollback）。
// 不含 observing：观察窗本来就要等 30 分钟、到点由人判据，不是僵死。

import (
	"context"
	"errors"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/release"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// startReleaseStaleSweep 周期扫僵死运行态单（每分钟一轮；ctx 取消即停）。
func (s *Server) startReleaseStaleSweep(ctx context.Context) {
	if s.relStore == nil {
		return
	}
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.sweepStaleReleaseOrders(ctx)
			}
		}
	}()
}

// sweepStaleReleaseOrders 扫一轮僵死运行态单（可单测：直接调用）。
func (s *Server) sweepStaleReleaseOrders(ctx context.Context) {
	cutoff := s.nowFn().Add(-s.releaseStaleAfter())
	orders, err := s.relStore.ListStaleRunningOrders(ctx, cutoff)
	if err != nil {
		logx.Ctx(ctx).Error("僵死发布单扫描失败", "err", err)
		return
	}
	for _, o := range orders {
		msg := "执行超时未收尾（兜底扫描判失败）"
		execs, _ := s.relStore.ListExecutions(ctx, o.ID)
		for _, x := range execs {
			if x.Status == "running" {
				_ = s.relStore.FinishExecution(ctx, x.ID, "failed", msg, "", "")
			}
		}
		err := s.relStore.TransitionOrder(ctx, release.OrderTransition{
			OrderID: o.ID, AppID: o.AppID, From: o.State, To: release.StateFailed,
			Action: release.ActionFail, Actor: "system",
			Detail: map[string]any{"error": msg},
		})
		if err != nil {
			if !errors.Is(err, release.ErrStateConflict) {
				logx.Ctx(ctx).Error("僵死发布单转 failed 失败", "order", o.ID, "err", err)
			}
			continue
		}
		_ = s.audit.Record(ctx, "system", "", "release.order.stale_fail", "release_order", o.ID, map[string]any{
			"from": o.State, "error": msg,
		})
		logx.Ctx(ctx).Warn("僵死发布单已兜底转 failed", "order", o.ID, "from", o.State)
	}
}
