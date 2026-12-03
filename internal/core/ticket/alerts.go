package ticket

// 工单关联的告警。
//
// 建单仍然是 1 个 fingerprint 一张单，但一张单可以挂多条告警：
//   - 触发它的那条（role=root）
//   - 只能解释"为什么响"、不该单独建单的证据告警（role=evidence，故障树接入后才有）
//
// 这样值班在一张单上就能看到「这个毛病牵扯到哪几条告警、还有几条没恢复」。

import (
	"context"
	"encoding/json"
	"time"
)

type TicketAlert struct {
	Fingerprint string    `json:"fingerprint"`
	RuleID      string    `json:"rule_id"`
	RuleName    string    `json:"rule_name"`
	AppID       string    `json:"app_id"`
	AppService  string    `json:"app_service"`
	Status      string    `json:"status"`
	Value       float64   `json:"value"`
	Role        string    `json:"role"`
	FaultClass  string    `json:"fault_class"`
	FirstSeen   time.Time `json:"first_seen"`
	LastSeen    time.Time `json:"last_seen"`

	// 以下是给根因分析用的证据字段，页面不依赖（缺了只是降级）。
	Severity    string            `json:"severity"`
	Target      string            `json:"target"`
	Labels      map[string]string `json:"labels,omitempty"`
	FiredAt     *time.Time        `json:"fired_at,omitempty"`
	RecoveredAt *time.Time        `json:"recovered_at,omitempty"`
	// RuleForSeconds 规则要求条件持续多久才触发。反推症状起点失败时，
	// 模型至少要按「触发时间 - for」估算，所以这个值本身就有用。
	RuleForSeconds int    `json:"rule_for_seconds"`
	RuleNote       string `json:"rule_note"`
	// SymptomStartedAt 反推出来的指标真实起点；nil 表示没反推出来。
	// SymptomSource=persistent 表示指标在可信窗口之前就已越界，不是本次故障起点。
	SymptomStartedAt *time.Time `json:"symptom_started_at,omitempty"`
	SymptomSource    string     `json:"symptom_source"`
}

// Alerts 取一张单关联的告警，正在响的排前面。
func (s *Store) Alerts(ctx context.Context, ticketID string) ([]TicketAlert, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT fingerprint, rule_id, rule_name, app_id, app_service, status, value,
		       role, fault_class, first_seen, last_seen,
		       severity, target, labels, fired_at, recovered_at,
		       rule_for_seconds, rule_note, symptom_started_at, symptom_source
		FROM core_ticket_alerts
		WHERE ticket_id = $1
		ORDER BY (status = 'firing') DESC, first_seen`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]TicketAlert, 0, 4)
	for rows.Next() {
		var a TicketAlert
		var labels []byte
		if err := rows.Scan(&a.Fingerprint, &a.RuleID, &a.RuleName, &a.AppID, &a.AppService,
			&a.Status, &a.Value, &a.Role, &a.FaultClass, &a.FirstSeen, &a.LastSeen,
			&a.Severity, &a.Target, &labels, &a.FiredAt, &a.RecoveredAt,
			&a.RuleForSeconds, &a.RuleNote, &a.SymptomStartedAt, &a.SymptomSource); err != nil {
			return nil, err
		}
		a.Labels = decodeLabels(labels)
		out = append(out, a)
	}
	return out, rows.Err()
}

// decodeLabels 把 jsonb 解成 map。解析失败当空：标签是增强信息，
// 坏了不该让整张工单打不开。
func decodeLabels(b []byte) map[string]string {
	if len(b) == 0 {
		return nil
	}
	var m map[string]string
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

// AlertCounts 批量取「关联告警总数 / 其中还在响的」。列表页据此显示 1/3。
func (s *Store) AlertCounts(ctx context.Context, ticketIDs []string) (map[string][2]int, error) {
	out := map[string][2]int{}
	if len(ticketIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT ticket_id::text,
		       count(*) AS total,
		       count(*) FILTER (WHERE status = 'firing') AS firing
		FROM core_ticket_alerts
		WHERE ticket_id = ANY($1::uuid[])
		GROUP BY ticket_id`, ticketIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var total, firing int
		if err := rows.Scan(&id, &total, &firing); err != nil {
			return nil, err
		}
		out[id] = [2]int{total, firing}
	}
	return out, rows.Err()
}
