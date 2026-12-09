package alertengine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// LogSink 影子模式的出口：照常评估、照常判 for，但事件只留痕不建单。
//
// 用途是与夜莺双跑对比：同一批规则、同一段时间，两边的触发集合应该高度
// 重合。差异集中的规则就是"我们的 for 语义和夜莺不一致"的地方，
// 必须在切换前搞清楚。
//
// 切到正式模式只需把 Sink 换成 TicketSink——评估逻辑一行不改。
type LogSink struct {
	DB     *sql.DB
	DryRun bool // 写进 dry_run 列，便于区分影子期的数据和切换后的审计
}

func (s *LogSink) Fire(ctx context.Context, ev Event) error {
	return s.record(ctx, ev, "firing")
}

func (s *LogSink) Resolve(ctx context.Context, ev Event) error {
	return s.record(ctx, ev, "resolved")
}

func (s *LogSink) record(ctx context.Context, ev Event, status string) error {
	labels, _ := json.Marshal(ev.Labels)
	_, err := s.DB.ExecContext(ctx, `
		INSERT INTO alertengine_event_log
			(rule_id, rule_name, team_name, severity, status, fingerprint, target, labels, dry_run)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		ev.Rule.ID, ev.Rule.Name, ev.Rule.TeamName, ev.Rule.Severity,
		status, ev.Fingerprint, ev.Target, labels, s.DryRun)
	if err != nil {
		return fmt.Errorf("写事件留痕失败 %s: %w", ev.Rule.ID, err)
	}
	if s.DryRun {
		logx.Infof("[dry-run] %s %s @ %s（%s）", status, ev.Rule.Name, ev.Target, ev.Rule.Severity)
	}
	return nil
}
