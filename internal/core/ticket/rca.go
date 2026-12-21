package ticket

// 根因分析（RCA）需要工单侧提供两个写动作：把分析结果记进时间线，
// 以及把人工采纳的候选根因写回结论字段。
//
// 为什么收在 ticket 包里而不是让 rca 直接 UPDATE core_tickets：
// 这一层的约定是「跨包不读表」，写更不该跨包。rca 只调方法，表结构变了
// 也只改这里。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// IncidentSystemEvent 以系统名义往**该实例下所有未关闭工单**的时间线写一条事件。
//
// 为什么要批量写而不是逐个 SystemEvent：锚点升级发生在**实例**上，
// 而时间线挂在工单上。一次故障可能带 5 张单，逐个写就是 5 次独立事务
// （各自的 begin/commit）—— 而且中途失败会留下"有的单留了痕、有的没有"，
// 事后看像是两台不同的机器各处理了一半。一条 INSERT ... SELECT 原子完成。
//
// 只写未关闭的单：已关闭的单是历史，往上面追加"锚点升级了"会让
// 复盘的人以为那张单还在处理中。
func (s *Store) IncidentSystemEvent(ctx context.Context, incidentID, kind, body string) error {
	return s.IncidentSystemEventAs(ctx, incidentID, kind, "故障收敛", body)
}

// IncidentSystemEventAs 同 IncidentSystemEvent，但由调用方指定 actor 名称。
//
// 单独拆一个是因为「谁留的痕」在时间线上要看得出来：收敛、锚点升级写
// 「故障收敛」，根因分析写「根因分析」。共用一个硬编码名字的话，值班在
// 时间线里看到「故障收敛：根因分析完成」会以为收敛器自己在跑模型。
func (s *Store) IncidentSystemEventAs(ctx context.Context, incidentID, kind, actorName, body string) error {
	if strings.TrimSpace(incidentID) == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO core_ticket_events (ticket_id, kind, actor_email, actor_name, body,
		                                from_status, to_status)
		SELECT t.id, $2, '', $4, $3, t.status, t.status
		FROM core_tickets t
		WHERE t.incident_id = $1::uuid AND t.status <> 'closed'`,
		incidentID, kind, body, actorName)
	return err
}

// SystemEvent 以「根因分析」的名义往工单时间线写一条事件。
//
// 调查完成 / 失败都要留痕：只写库不写时间线的话，用户在页面上只看到
// 「调查中」一直不结束，不知道后台其实已经失败了。
func (s *Store) SystemEvent(ctx context.Context, id, kind, body string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur string
	if err := tx.QueryRow(ctx, `SELECT status FROM core_tickets WHERE id = $1`, id).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := addEvent(ctx, tx, id, kind, "", "根因分析", body, cur, cur); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SetRootCause 把候选根因采纳为工单结论。
//
// 不区分工单状态：解决前采纳是「按这个方向处理」，解决后采纳是「结论修正」，
// 两种都合理，事件里能看出来是谁在什么时候改的。
//
// 只写 root_cause，不动 status —— 采纳结论不等于问题解决，
// 状态仍然由人显式推进（与告警恢复同一条原则）。
func (s *Store) SetRootCause(ctx context.Context, id, email, name, rootCause string) error {
	rootCause = strings.TrimSpace(rootCause)
	if rootCause == "" {
		return errors.New("根因不能为空")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur string
	if err := tx.QueryRow(ctx, `SELECT status FROM core_tickets WHERE id = $1 FOR UPDATE`, id).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE core_tickets SET root_cause = $2, updated_at = now() WHERE id = $1`,
		id, rootCause); err != nil {
		return err
	}
	body := fmt.Sprintf("采纳 AI 候选根因为根因结论：\n%s", rootCause)
	if err := addEvent(ctx, tx, id, "rca_accepted", email, name, body, cur, cur); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SetRootCauseByIncident 把一个**实例级**调查（ADR 0002 Q6）的根因写回整组工单。
//
// 为什么不逐张调 SetRootCause：一次实例级调查的结论是「这次故障的原因」，
// 挂在实例下的每张单都该看到同一个原因（值班从任意一张单点进去都能读到）。
// 逐张调是 N 个事务，中途失败会留下「有的单写了、有的没写」——
// 事后看像是两台机器各写了一半。这里一次 UPDATE 完成。
//
// 只动未关闭的单（与 IncidentSystemEvent 同一口径：已关闭的单是历史，
// 往上面改根因会让复盘的人以为那张单的结论被改过）。
func (s *Store) SetRootCauseByIncident(ctx context.Context, incidentID, email, name, rootCause string) error {
	rootCause = strings.TrimSpace(rootCause)
	if rootCause == "" {
		return errors.New("根因不能为空")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT id::text, status FROM core_tickets
		WHERE incident_id = $1::uuid AND status <> 'closed'
		ORDER BY id FOR UPDATE`, incidentID)
	if err != nil {
		return err
	}
	type row struct{ id, status string }
	var targets []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.status); err != nil {
			rows.Close()
			return err
		}
		targets = append(targets, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(targets) == 0 {
		return ErrNotFound
	}
	body := fmt.Sprintf("采纳 AI 候选根因为根因结论（本次调查覆盖整个故障实例，已同步本组 %d 张工单）：\n%s",
		len(targets), rootCause)
	for _, t := range targets {
		if _, err := tx.Exec(ctx, `
			UPDATE core_tickets SET root_cause = $2, updated_at = now() WHERE id = $1`,
			t.id, rootCause); err != nil {
			return err
		}
		if err := addEvent(ctx, tx, t.id, "rca_accepted", email, name, body, t.status, t.status); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
