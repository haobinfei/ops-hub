package core

// 故障实例的只读接口（方案 B · M1）。
//
// 先只做"看"：值班需要在工单页上知道"这次故障还有别的单吗、根因是哪个类别"，
// 现在这个信息藏在 core_incidents 里没人能看到。合并/拆分等写操作留到有页面时再做
// —— 合并决策已经落 merge_decision，可视化之后才有意义。

import (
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
	// MergeDecision 是最近一次归并判断：候选数、依据的边、是否升级锚点。
	// 合并错的时候，这是唯一能复盘"凭什么并的"的东西。
	MergeDecision json.RawMessage  `json:"merge_decision"`
	Tickets       []incidentTicket `json:"tickets"`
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
		err := s.db.QueryRow(r.Context(), `
			SELECT id::text, fault_class, anchor_level, dims, scope, status, alert_count,
			       opened_at, updated_at, resolved_at, merge_decision
			FROM core_incidents WHERE id = $1`, incID).
			Scan(&v.ID, &v.FaultClass, &v.AnchorLevel, &dims, &v.Scope, &v.Status,
				&v.AlertCount, &v.OpenedAt, &v.UpdatedAt, &v.ResolvedAt, &decision)
		if err != nil {
			writeErr(w, http.StatusNotFound, "没有这个故障实例")
			return
		}
		_ = json.Unmarshal(dims, &v.Dims)
		v.MergeDecision = json.RawMessage(decision)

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
			       opened_at, updated_at,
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
				&v.Status, &v.AlertCount, &v.OpenedAt, &v.UpdatedAt, &ticketCount); err != nil {
				break
			}
			_ = json.Unmarshal(dims, &v.Dims)
			v.Tickets = make([]incidentTicket, 0, ticketCount) // 只给数量，列表不展开
			out = append(out, v)
		}
		writeJSON(w, http.StatusOK, map[string]any{"incidents": out})
	})(w, r)
}
