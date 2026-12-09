package core

// 按单求值：把「这张单命中了哪些规则」算成「属于哪一类故障」。
//
// 放在 core 的后台协程，而不是 rcad：它不调模型、只查一两次指标，
// 归 core 管更简单（rcad 挂了不该让工单类别停在旧值）。
//
// 触发点只有三处（建单 / 新规则并入 / 证据挂载），都是打 needs_eval 标记，
// 不扫全表。求值前等 45 秒：级联告警往往在建单后半分钟内才到齐，
// 太早求值会拿一个不完整的告警集合去判类别。

import (
	"context"
	"errors"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/faulttree"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// evalDelay 求值前的静默期：等同一团队的级联告警到齐。
const evalDelay = 45 * time.Second

func (s *Server) startFaultEval(ctx context.Context) {
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.evalFaultClasses(ctx)
		}
	}()
}

// evalFaultClasses 领取待求值的工单并逐张求值。
func (s *Server) evalFaultClasses(ctx context.Context) {
	if s.faultTree == nil {
		return
	}
	rows, err := s.db.Query(ctx, `
		UPDATE core_tickets SET needs_eval = false
		WHERE id IN (
			SELECT id FROM core_tickets
			WHERE needs_eval AND needs_eval_at < now() - make_interval(secs => $1)
			ORDER BY needs_eval_at
			LIMIT 20
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id::text`, int(evalDelay.Seconds()))
	if err != nil {
		logx.Error("领取待求值工单失败", "err", err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
	}
	rows.Close()

	for _, id := range ids {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		s.evalFaultClass(cctx, id)
		cancel()
	}
}

func (s *Server) evalFaultClass(ctx context.Context, ticketID string) {
	alerts, err := s.tickets.Alerts(ctx, ticketID)
	if err != nil {
		logx.Errorf("求值：读取告警失败 ticket=%s: %v", ticketID, err)
		return
	}
	in := make([]faulttree.EvalAlert, 0, len(alerts))
	for _, a := range alerts {
		_, notify, _ := s.faultTree.Route(ctx, a.RuleName)
		in = append(in, faulttree.EvalAlert{Rule: a.RuleName, Notify: notify})
	}

	res := s.faultTree.Evaluate(ctx, in, vmScalar{c: s.vm})
	_, err = s.db.Exec(ctx, `
		UPDATE core_tickets
		SET fault_class = $2, fault_runbook = $3, updated_at = now()
		WHERE id = $1`, ticketID, res.Class, res.Runbook)
	if err != nil {
		logx.Errorf("求值：写回类别失败 ticket=%s: %v", ticketID, err)
		return
	}
	if res.Class == "" {
		// 有分支满足但指标查不到 → 证据不足，隔 5 分钟再试一次；
		// 纯粹没命中分支（规则不在任何分支里）就不重试，避免无意义轮询。
		if len(res.Skipped) > 0 {
			_, _ = s.db.Exec(ctx, `
				UPDATE core_tickets SET needs_eval = true, needs_eval_at = now() + interval '5 minutes'
				WHERE id = $1`, ticketID)
		}
		logx.Infof("求值：未判定 ticket=%s skipped=%v excluded=%v", ticketID, res.Skipped, res.Excluded)
		return
	}
	logx.Infof("求值：ticket=%s class=%s excluded=%v", ticketID, res.Class, res.Excluded)
}

// vmScalar 把 vmClient 包成 faulttree.MetricQuery。
type vmScalar struct{ c *vmClient }

func (v vmScalar) Scalar(ctx context.Context, expr string) (float64, error) {
	if v.c == nil || !v.c.ok() {
		return 0, errors.New("未配置 VictoriaMetrics")
	}
	samples, err := v.c.query(ctx, expr)
	if err != nil {
		return 0, err
	}
	if len(samples) == 0 {
		return 0, errors.New("查询无数据")
	}
	return samples[0].Value, nil
}
