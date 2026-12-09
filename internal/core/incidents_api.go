package core

// 故障实例的只读接口（方案 B · M1）。
//
// 先只做"看"：值班需要在工单页上知道"这次故障还有别的单吗、根因是哪个类别"，
// 现在这个信息藏在 core_incidents 里没人能看到。合并/拆分等写操作留到有页面时再做
// —— 合并决策已经落 merge_decision，可视化之后才有意义。

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

type incidentView struct {
	ID          string            `json:"id"`
	FaultClass  string            `json:"fault_class"`
	AnchorLevel string            `json:"anchor_level"`
	Dims        map[string]string `json:"dims"`
	Scope       string            `json:"scope"`
	Status      string            `json:"status"`
	AlertCount  int               `json:"alert_count"`
	OpenedAt    time.Time         `json:"opened_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	ResolvedAt  *time.Time        `json:"resolved_at,omitempty"`
	// EscalatedAt 非空 = 已升级给研发（只升一次）。
	EscalatedAt *time.Time `json:"escalated_at,omitempty"`
	// Escalation 是"这单会不会/已经被升级"的说明，给值班看的。
	Escalation *escalationView `json:"escalation,omitempty"`
	// MergeDecision 是最近一次归并判断：候选数、依据的边、是否升级锚点。
	// 合并错的时候，这是唯一能复盘"凭什么并的"的东西。
	MergeDecision json.RawMessage  `json:"merge_decision"`
	Tickets       []incidentTicket `json:"tickets"`
}

// escalationView 让值班在页面上就能看出"还有多久会被升级"，
// 而不是等研发收到通知才发现自己被略过了。
type escalationView struct {
	Severity      string `json:"severity"`
	AfterMinutes  int    `json:"after_minutes"` // 0 = 该级别不升级
	Acked         bool   `json:"acked"`
	Escalated     bool   `json:"escalated"`
	RemainingSecs int    `json:"remaining_seconds"` // 距离升级还剩多少秒；<=0 表示已到期
}

type incidentTicket struct {
	ID       string `json:"id"`
	Code     string `json:"code"`
	Title    string `json:"title"`
	Status   string `json:"status"`
	Severity string `json:"severity"`
	Source   string `json:"source"`
}

// handleGetIncident GET /api/v1/incidents/{id}
func (s *Server) handleGetIncident(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("alert:read") {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		incID := r.PathValue("id")
		var v incidentView
		var dims, decision []byte
		var severity string
		var ackedAt *time.Time
		var elapsed int
		err := s.db.QueryRow(r.Context(), `
			SELECT i.id::text, i.fault_class, i.anchor_level, i.dims, i.scope, i.status, i.alert_count,
			       i.opened_at, i.updated_at, i.resolved_at, i.merge_decision, i.escalated_at,
			       COALESCE((SELECT MIN(t.severity) FROM core_tickets t
			                 WHERE t.incident_id = i.id AND t.status IN ('open','in_progress')), ''),
			       (SELECT MAX(t.acknowledged_at) FROM core_tickets t
			        WHERE t.incident_id = i.id AND t.status IN ('open','in_progress')),
			       GREATEST(0, EXTRACT(EPOCH FROM (now() - i.opened_at))::int)
			FROM core_incidents i WHERE i.id = $1`, incID).
			Scan(&v.ID, &v.FaultClass, &v.AnchorLevel, &dims, &v.Scope, &v.Status,
				&v.AlertCount, &v.OpenedAt, &v.UpdatedAt, &v.ResolvedAt, &decision,
				&v.EscalatedAt, &severity, &ackedAt, &elapsed)
		if err != nil {
			writeErr(w, http.StatusNotFound, "没有这个故障实例")
			return
		}
		_ = json.Unmarshal(dims, &v.Dims)
		v.MergeDecision = json.RawMessage(decision)
		v.Escalation = s.escalationView(r.Context(), severity, ackedAt, v.EscalatedAt, v.OpenedAt, elapsed)

		v.Tickets = []incidentTicket{}
		rows, err := s.db.Query(r.Context(), `
			SELECT id::text, code, title, status, severity, source
			FROM core_tickets WHERE incident_id = $1
			ORDER BY created_at`, incID)
		if err != nil {
			logx.Ctx(r.Context()).Error("读取实例下工单失败", "err", err, "incident", incID)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		defer rows.Close()
		for rows.Next() {
			var t incidentTicket
			if err := rows.Scan(&t.ID, &t.Code, &t.Title, &t.Status, &t.Severity, &t.Source); err != nil {
				break
			}
			v.Tickets = append(v.Tickets, t)
		}
		writeJSON(w, http.StatusOK, map[string]any{"incident": v})
	})(w, r)
}

// handleListIncidents GET /api/v1/incidents?status=open&limit=50
func (s *Server) handleListIncidents(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("alert:read") {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		status := r.URL.Query().Get("status")
		rows, err := s.db.Query(r.Context(), `
			SELECT id::text, fault_class, anchor_level, dims, scope, status, alert_count,
			       opened_at, updated_at, escalated_at,
			       (SELECT count(*) FROM core_tickets t WHERE t.incident_id = core_incidents.id)::int
			FROM core_incidents
			WHERE ($1 = '' OR status = $1)
			ORDER BY updated_at DESC LIMIT 100`, status)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询故障实例失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		defer rows.Close()
		out := make([]incidentView, 0, 16)
		for rows.Next() {
			var v incidentView
			var dims []byte
			var ticketCount int
			if err := rows.Scan(&v.ID, &v.FaultClass, &v.AnchorLevel, &dims, &v.Scope,
				&v.Status, &v.AlertCount, &v.OpenedAt, &v.UpdatedAt, &v.EscalatedAt, &ticketCount); err != nil {
				break
			}
			_ = json.Unmarshal(dims, &v.Dims)
			v.Tickets = make([]incidentTicket, 0, ticketCount) // 只给数量，列表不展开
			out = append(out, v)
		}
		writeJSON(w, http.StatusOK, map[string]any{"incidents": out})
	})(w, r)
}

// escalationView 把"会不会/什么时候升级"算成一个页面能直接显示的结论。
//
// 用 GREATEST/EXTRACT 在 SQL 里算 elapsed，是因为升级判据的另一半在
// notify.Policy.Due 里；两处都按"从 opened_at 起算"保持一致。
func (s *Server) escalationView(ctx context.Context, severity string, ackedAt, escalatedAt *time.Time,
	openedAt time.Time, elapsedSecs int) *escalationView {
	policies, _ := s.escalationPolicies(ctx)
	p := policies.For(severity)
	v := &escalationView{
		Severity:     severity,
		Acked:        ackedAt != nil,
		Escalated:    escalatedAt != nil,
		AfterMinutes: int(p.After.Minutes()),
	}
	if p.After > 0 {
		v.RemainingSecs = int(p.After.Seconds()) - elapsedSecs
	}
	// 已确认或该级别不升级时，remaining 没有意义（页面据此不显示倒计时）
	if v.Acked || p.After == 0 || v.Escalated {
		v.RemainingSecs = 0
	}
	return v
}
