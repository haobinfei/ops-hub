package ticket

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// AlertEvent 是 alertengine 投过来的一次评估结果。
type AlertEvent struct {
	Fingerprint string
	RuleName    string
	BusiGroup   string // 业务组名，必须已存在
	Status      string // firing | resolved
	Severity    string
	Title       string
	Description string
	Target      string
	Value       float64
	Labels      map[string]string
	At          time.Time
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
// 并单规则：同一个 fingerprint 只保持一张未关闭的工单。
// 用唯一索引（status <> 'closed'）保证并发下也只有一个 insert 成功，
// 不需要 portal 那种业务组级别的 advisory lock。
//
// 返回 (工单 id, 是否新建, error)。
func (s *Store) Ingest(ctx context.Context, ev AlertEvent) (string, bool, error) {
	labels, err := json.Marshal(ev.Labels)
	if err != nil {
		return "", false, err
	}

	appID, appService, appOwner, appTier := appOf(ev.Labels)

	// 事件流先记，失败不阻断建单 —— 事件是证据，工单是动作
	_, _ = s.pool.Exec(ctx, `
		INSERT INTO core_alert_events (fingerprint, rule_name, busi_group_id, status, value, target, labels, at,
			app_id, app_service, app_owner, app_tier)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		ev.Fingerprint, ev.RuleName, ev.BusiGroup, ev.Status, ev.Value, ev.Target, labels, ev.At,
		appID, appService, appOwner, appTier)

	if ev.Status == "resolved" {
		tag, err := s.pool.Exec(ctx, `
			UPDATE core_tickets
			SET status = 'resolved', resolved_at = now(), updated_at = now()
			WHERE alert_fingerprint = $1 AND status <> 'closed'`, ev.Fingerprint)
		if err != nil {
			return "", false, err
		}
		if tag.RowsAffected() == 0 {
			return "", false, nil // 没有对应的未关闭工单，正常：可能已人工关掉
		}
		return "", false, nil
	}

	// firing：先试插入，冲突说明已有未关闭的同源工单 → 更新它
	var id string
	var inserted bool
	err = s.pool.QueryRow(ctx, `
		INSERT INTO core_tickets (id, code, title, description, status, severity, source,
			busi_group_id, creator_name, alert_fingerprint, alert_labels, alert_value, rule_name,
			app_id, app_service, app_tier)
		VALUES (gen_random_uuid(),
		        'INC-' || to_char(now(), 'YYYYMMDD') || '-' || lpad(nextval('core_ticket_code_seq')::text, 3, '0'),
		        $1, $2, 'open', $3, 'alert', $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (alert_fingerprint) WHERE alert_fingerprint IS NOT NULL AND status <> 'closed'
		DO UPDATE SET
			updated_at = now(),
			alert_value = EXCLUDED.alert_value,
			alert_labels = EXCLUDED.alert_labels
		RETURNING id::text, (xmax = 0) AS inserted`,
		ev.Title, ev.Description, ev.Severity, ev.BusiGroup, "告警系统",
		ev.Fingerprint, labels, ev.Value, ev.RuleName, appID, appService, appTier).Scan(&id, &inserted)
	if err != nil {
		return "", false, fmt.Errorf("并单失败: %w", err)
	}
	// xmax = 0 表示这行是本次 INSERT 产生的；非 0 说明命中了冲突分支走了 UPDATE
	return id, inserted, nil
}
