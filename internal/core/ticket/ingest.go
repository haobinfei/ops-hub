package ticket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// AlertEvent 是 alertengine 投过来的一次评估结果。
type AlertEvent struct {
	Fingerprint string
	RuleName    string // 人读的名字
	RuleID      string // 规则标识
	TeamName    string // 团队名，必须已存在
	Status      string // firing | resolved
	Severity    string
	Title       string
	Description string
	Target      string
	Value       float64
	Labels      map[string]string
	At          time.Time
	// RuleFor / RuleNote 给根因分析用：反推症状起点要知道规则持续了多久，
	// 模型判断「是不是误报」要看规则原文说明。
	RuleFor  time.Duration
	RuleNote string
}

// classify 用故障树给规则名分类。没有注入分类器时返回空串。
func (s *Store) classify(ctx context.Context, ruleName string) string {
	if s.faultTree == nil {
		return ""
	}
	return s.faultTree.Classify(ctx, ruleName)
}

// appOf 从样本标签里取 catalog 身份。
//
// 标签名有两套写法：KSM 导出后是 label_platform_io_app_id，
// 有些应用指标自己带 app_id。都认，取到第一个非空的。
func appOf(labels map[string]string) (appID, service, owner, tier string) {
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v := labels[k]; v != "" {
				return v
			}
		}
		return ""
	}
	return pick("label_platform_io_app_id", "platform_io_app_id", "app_id"),
		pick("label_platform_io_service", "platform_io_service", "app_service"),
		pick("label_platform_io_owner", "platform_io_owner", "app_owner"),
		pick("label_platform_io_tier", "platform_io_tier", "app_tier")
}

// Ingest 把告警落成工单。
//
// **状态由人决定，告警只记事实**：
//   - 触发：没有未关闭的单就建；已解决的单（resolved）自动重开为 open 并记一笔 reopen；
//     正在处理的单只更新触发值与标签，不刷事件（否则每 30 秒一条）。
//   - 恢复：只在工单上加一条评论「告警已恢复，待确认」，**不改状态**。
//     告警恢复不等于问题解决 —— 指标回落可能只是流量走了，根因还在。
//
// 并单靠唯一索引（status <> 'closed' + fingerprint）保证并发下只有一张。
func (s *Store) Ingest(ctx context.Context, ev AlertEvent) (string, bool, error) {
	labels, err := json.Marshal(ev.Labels)
	if err != nil {
		return "", false, err
	}
	appID, appService, appOwner, appTier := appOf(ev.Labels)

	// 事件流先记，失败不阻断建单 —— 事件是证据，工单是动作
	_, _ = s.pool.Exec(ctx, `
		INSERT INTO core_alert_events (fingerprint, rule_name, rule_id, team_name, status, value, target, labels, at,
			app_id, app_service, app_owner, app_tier)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		ev.Fingerprint, ev.RuleName, ev.RuleID, ev.TeamName, ev.Status, ev.Value, ev.Target, labels, ev.At,
		appID, appService, appOwner, appTier)

	if ev.Status == "resolved" {
		// 恢复照走：静默前建的单也要被标 resolved，否则会留一张永远在响的单。
		return "", false, s.onResolved(ctx, ev)
	}

	// 静默检查放在建单前、事件记录后：
	// 命中静默 → 事件已记（core_alert_events，证据不丢），但不建单。
	if s.silences != nil {
		if hit, reason := s.silences.Match(ctx, ev.RuleName, ev.TeamName, ev.Labels); hit {
			return "", false, s.noteSilenced(ctx, ev, reason)
		}
	}

	return s.onFiring(ctx, ev, labels, appID, appService, appTier)
}

// openTicketOf 取该 fingerprint 下唯一一张未关闭的工单（加行锁）。
func openTicketOf(ctx context.Context, tx pgx.Tx, fingerprint string) (id, status string, err error) {
	err = tx.QueryRow(ctx, `
		SELECT id::text, status FROM core_tickets
		WHERE alert_fingerprint = $1 AND status <> 'closed'
		FOR UPDATE`, fingerprint).Scan(&id, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return id, status, err
}

func (s *Store) onFiring(ctx context.Context, ev AlertEvent, labels []byte,
	appID, appService, appTier string) (string, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id, status, err := openTicketOf(ctx, tx, ev.Fingerprint)
	if err != nil {
		return "", false, err
	}

	if id == "" {
		var newID string
		err = tx.QueryRow(ctx, `
			INSERT INTO core_tickets (id, code, title, description, status, severity, source,
				team_name, creator_name, alert_fingerprint, alert_labels, alert_value, rule_name, rule_id,
				app_id, app_service, app_tier)
			VALUES (gen_random_uuid(),
			        'INC-' || to_char(now(), 'YYYYMMDD') || '-' || lpad(nextval('core_ticket_code_seq')::text, 3, '0'),
			        $1, $2, 'open', $3, 'alert', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			RETURNING id::text`,
			ev.Title, ev.Description, ev.Severity, ev.TeamName, "告警系统",
			ev.Fingerprint, labels, ev.Value, ev.RuleName, ev.RuleID, appID, appService, appTier).Scan(&newID)
		if err != nil {
			return "", false, fmt.Errorf("建单失败: %w", err)
		}
		if err := addEvent(ctx, tx, newID, "create", "", "告警系统", "", "", "open"); err != nil {
			return "", false, err
		}
		if err := s.linkAlert(ctx, tx, newID, ev, appID, appService, s.classify(ctx, ev.RuleName)); err != nil {
			return "", false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return newID, true, nil
	}

	if status == "resolved" {
		// 人工已解决的单又被触发 → 重开，但记一笔，让人知道是「复发」
		if _, err := tx.Exec(ctx, `
			UPDATE core_tickets
			SET status = 'open', resolved_at = NULL, updated_at = now(),
			    alert_value = $2, alert_labels = $3
			WHERE id = $1`, id, ev.Value, labels); err != nil {
			return "", false, err
		}
		if err := addEvent(ctx, tx, id, "reopen", "", "告警系统",
			"同一告警再次触发，自动重开（原处理过程保留在下方）", "resolved", "open"); err != nil {
			return "", false, err
		}
	} else {
		// 还在处理中：只更新证据，不刷事件
		if _, err := tx.Exec(ctx, `
			UPDATE core_tickets SET updated_at = now(), alert_value = $2, alert_labels = $3
			WHERE id = $1`, id, ev.Value, labels); err != nil {
			return "", false, err
		}
	}
	if err := s.linkAlert(ctx, tx, id, ev, appID, appService, s.classify(ctx, ev.RuleName)); err != nil {
		return "", false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return id, false, nil
}

// linkAlert 把告警挂到工单上（关联告警表）。
//
// 同一张单、同一条告警重复触发只更新状态和触发值 —— 这张表是「当前这单
// 牵扯到哪些告警」的快照，不是事件流水（流水在 core_alert_events）。
func (s *Store) linkAlert(ctx context.Context, tx pgx.Tx, ticketID string, ev AlertEvent, appID, appService, faultClass string) error {
	role := "root"
	// 归因：app 层告警如果同团队有 infra 层告警在响，降为证据
	if s.faultTree != nil && !s.faultTree.IsRoot(ctx, faultClass) {
		if hasInfraFiring(ctx, tx, ev.TeamName) {
			role = "evidence"
		}
	}
	// 标签单独序列化：RCA 靠它定位 pod / 节点 / namespace，
	// 传空 map 时 pgx 会写成 'null'，查询侧要当心。
	labels, err := json.Marshal(ev.Labels)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO core_ticket_alerts (ticket_id, fingerprint, rule_id, rule_name, app_id, app_service,
			status, value, fault_class, role,
			severity, target, labels, fired_at, rule_for_seconds, rule_note)
		VALUES ($1,$2,$3,$4,$5,$6,'firing',$7,$8,$9,$10,$11,$12,$13,$14,$15)
		ON CONFLICT (ticket_id, fingerprint) DO UPDATE
		SET status = 'firing', value = EXCLUDED.value, last_seen = now(), recovered_at = NULL,
		    rule_name = EXCLUDED.rule_name, fault_class = EXCLUDED.fault_class, role = EXCLUDED.role,
		    severity = EXCLUDED.severity, target = EXCLUDED.target, labels = EXCLUDED.labels,
		    fired_at = COALESCE(core_ticket_alerts.fired_at, EXCLUDED.fired_at),
		    rule_for_seconds = EXCLUDED.rule_for_seconds,
		    rule_note = EXCLUDED.rule_note`,
		ticketID, ev.Fingerprint, ev.RuleID, ev.RuleName, appID, appService, ev.Value, faultClass, role,
		ev.Severity, ev.Target, labels, ev.At, int(ev.RuleFor.Seconds()), ev.RuleNote)
	return err
}

// hasInfraFiring 同一团队 30 分钟内有 infra 层告警在响（排除自己）。
// 有 → app 层的告警是连锁症状，降为 evidence。
func hasInfraFiring(ctx context.Context, tx pgx.Tx, teamName string) bool {
	var n int
	err := tx.QueryRow(ctx, `
		SELECT count(*) FROM core_ticket_alerts a
		JOIN fault_classes fc ON fc.id = a.fault_class
		WHERE a.status = 'firing'
		  AND fc.layer = 'infra'
		  AND a.last_seen > now() - interval '30 minutes'
		  AND a.ticket_id IN (SELECT id FROM core_tickets WHERE team_name = $1)`,
		teamName).Scan(&n)
	return err == nil && n > 0
}

// onResolved 只在工单上留一条评论，不改状态。
func (s *Store) onResolved(ctx context.Context, ev AlertEvent) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id, status, err := openTicketOf(ctx, tx, ev.Fingerprint)
	if err != nil {
		return err
	}
	// 不管有没有提示，关联告警的状态都要更新：它已经恢复了
	if _, err := tx.Exec(ctx, `
		UPDATE core_ticket_alerts SET status = 'resolved', last_seen = now(), recovered_at = now()
		WHERE fingerprint = $1`, ev.Fingerprint); err != nil {
		return err
	}

	if id == "" || status == "resolved" {
		// 没有单，或人已经标了解决 —— 都不需要再提示
		return tx.Commit(ctx)
	}
	body := fmt.Sprintf("告警已恢复（规则 %s，触发值 %.2f）。状态未自动变更，请确认是否真的解决。", ev.RuleName, ev.Value)
	if err := addEvent(ctx, tx, id, "comment", "", "告警系统", body, status, status); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
