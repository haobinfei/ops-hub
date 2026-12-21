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

// SettleRemediationByIncident 自愈验收通过后把一次**实例级**自愈落地到整组。
//
// 为什么收在 ticket 包而不是让 rca 的 sweep 直接 UPDATE：与 SetRootCauseByIncident
// 同一条纪律 —— 跨包不写表。而且整组写回必须在一个事务内完成（锁多行有序），
// 中途失败会留下「有的单 resolved、有的还是 open」，事后看像两台机器各做了一半。
//
// 一个事务做三件事（只动未关闭工单，与 SetRootCauseByIncident 同口径）：
//   - 所有未关闭单写 root_cause（已 resolved 但还没写根因的也补上）
//   - 仍在办（open/in_progress）的单置 resolved，写 resolution 与 resolved_at
//   - 每张单留一条 rca_remediated 时间线（含覆盖整组的说明与 summary）
//
// 不自动 closed：关单是人的收口动作（见 Resolve/Close 的注释），自愈不替人按。
// 返回本次被置为 resolved 的单数（0 表示都已被人工处理过，不算失败）。
func (s *Store) SettleRemediationByIncident(ctx context.Context,
	incidentID, actorName, rootCause, resolution, summary string) (int, error) {

	rootCause, resolution = strings.TrimSpace(rootCause), strings.TrimSpace(resolution)
	if len([]rune(rootCause)) < 4 {
		return 0, errors.New("根因分析至少写 4 个字")
	}
	if len([]rune(resolution)) < 4 {
		return 0, errors.New("处理过程至少写 4 个字")
	}
	if strings.TrimSpace(incidentID) == "" {
		return 0, ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 升序锁（ORDER BY id）与 AcknowledgeIncident / SetRootCauseByIncident 同序，
	// 避免与并发的整组操作死锁。
	rows, err := tx.Query(ctx, `
		SELECT id::text, status FROM core_tickets
		WHERE incident_id = $1::uuid AND status <> 'closed'
		ORDER BY id FOR UPDATE`, incidentID)
	if err != nil {
		return 0, err
	}
	type row struct{ id, status string }
	var targets []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.status); err != nil {
			rows.Close()
			return 0, err
		}
		targets = append(targets, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(targets) == 0 {
		return 0, nil
	}

	body := fmt.Sprintf("自愈验收通过（本次自愈覆盖整个故障实例，已同步本组 %d 张工单）：%s\n根因：%s\n处理：%s",
		len(targets), summary, rootCause, resolution)
	resolved := 0
	for _, t := range targets {
		if t.status == "open" || t.status == "in_progress" {
			if _, err := tx.Exec(ctx, `
				UPDATE core_tickets
				SET status = 'resolved', root_cause = $2, resolution = $3,
				    resolved_at = now(), updated_at = now()
				WHERE id = $1`, t.id, rootCause, resolution); err != nil {
				return 0, err
			}
			if err := addEvent(ctx, tx, t.id, "rca_remediated", "", actorName, body, t.status, "resolved"); err != nil {
				return 0, err
			}
			resolved++
			continue
		}
		// 已经 resolved：只补结论（没写根因的补上），状态不动 —— 复盘的定论不改。
		if _, err := tx.Exec(ctx, `
			UPDATE core_tickets SET root_cause = $2, updated_at = now() WHERE id = $1`,
			t.id, rootCause); err != nil {
			return 0, err
		}
		if err := addEvent(ctx, tx, t.id, "rca_remediated", "", actorName, body, t.status, t.status); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return resolved, nil
}

// EscalateByIncident 自愈验收未通过且需要升级时，把故障实例下未关闭工单提级到 S1。
//
// 已是 S1 的单不改、也不写「已提级」事件：那条事件没改任何东西，只会让
// 复盘的人以为这里发生过一次提级。返回实际改动的单数。
func (s *Store) EscalateByIncident(ctx context.Context, incidentID, actorName, summary string) (int, error) {
	if strings.TrimSpace(incidentID) == "" {
		return 0, ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT id::text, status, severity FROM core_tickets
		WHERE incident_id = $1::uuid AND status <> 'closed'
		ORDER BY id FOR UPDATE`, incidentID)
	if err != nil {
		return 0, err
	}
	type row struct{ id, status, severity string }
	var targets []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.status, &r.severity); err != nil {
			rows.Close()
			return 0, err
		}
		targets = append(targets, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	escalated := 0
	for _, t := range targets {
		if severityRank(t.severity) <= 1 {
			continue // 已是 S1
		}
		if _, err := tx.Exec(ctx, `
			UPDATE core_tickets SET severity = 'S1', updated_at = now() WHERE id = $1`,
			t.id); err != nil {
			return 0, err
		}
		body := fmt.Sprintf("自愈验收未通过，已从 %s 提级为 S1：%s", t.severity, summary)
		if err := addEvent(ctx, tx, t.id, "rca_escalate", "", actorName, body, t.status, t.status); err != nil {
			return 0, err
		}
		escalated++
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return escalated, nil
}
