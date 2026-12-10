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
	"sort"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

type incidentView struct {
	ID         string `json:"id"`
	FaultClass string `json:"fault_class"`
	// FaultClassLabel 是类别中文名，由 FaultClassLabel() 下发。
	//
	// 前端此前在 Alert.vue 与 Tickets.vue 各自硬编码了一张表 —— 同一个类别
	// 两个页面叫法不同，只是时间问题（PRD 02 §0 #11）。
	FaultClassLabel string            `json:"fault_class_label,omitempty"`
	AnchorLevel     string            `json:"anchor_level"`
	Dims            map[string]string `json:"dims"`
	Scope           string            `json:"scope"`
	Status          string            `json:"status"`
	AlertCount      int               `json:"alert_count"`
	OpenedAt        time.Time         `json:"opened_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
	ResolvedAt      *time.Time        `json:"resolved_at,omitempty"`
	// EscalatedAt 非空 = 已升级给研发（只升一次）。
	EscalatedAt *time.Time `json:"escalated_at,omitempty"`
	// Escalation 是"这单会不会/已经被升级"的说明，给值班看的。
	Escalation *escalationView `json:"escalation,omitempty"`
	// MergeDecision 是最近一次归并判断：候选数、依据的边、是否升级锚点。
	// 合并错的时候，这是唯一能复盘"凭什么并的"的东西。
	MergeDecision json.RawMessage  `json:"merge_decision"`
	Tickets       []incidentTicket `json:"tickets"`

	// 以下字段只有列表接口填（详情页从 tickets 数组自己算）。
	// 列表页最需要的就是"这个实例严不严重、要不要现在管"，
	// 所以把工单数/在响数/最严重级别一次查完 —— 否则前端要为每行
	// 再打一次详情，100 行就是 100 个请求。
	TicketCount int    `json:"ticket_count,omitempty"`
	FiringCount int    `json:"firing_count,omitempty"`
	Severity    string `json:"severity,omitempty"`
	// SplitCount 是被拆走的单数（US-105）：列表上能看出"这个实例被人工
	// 否定过几次"，同样是"引擎在这里并错了"的信号。
	SplitCount int `json:"split_count,omitempty"`
	// AnchorUpCount 是锚点升级次数（US-703）：太多说明分诊不准。
	AnchorUpCount int `json:"anchor_up_count,omitempty"`
	// AnchorLabel / AnchorWeak 与 AnchorUpCount 一起由后端下发，理由同 Urgent：
	// 前端自己维护一张"哪些锚点是弱兜底"的表，迟早与后端的大写字母表漂移
	// （后端把未知层级如 pod 也算弱兜底，前端那张表不会认）。
	AnchorLabel string `json:"anchor_label,omitempty"`
	AnchorWeak  bool   `json:"anchor_weak,omitempty"`
	// Urgent 是"现在就该看这个实例"的结论，由 IncidentRow.Urgent() 算出。
	//
	// **刻意由后端下发**：判据牵涉升级策略（该级别是否升级、倒计时、是否 ack），
	// 前端自己再推一遍必然与后端漂移 —— 这次收尾就抓到一次：后端只看
	// remaining<=0 而没看"该级别是否升级"，把永不升级的 S3 判成"需处理"。
	// 一份判据只能有一处实现。
	Urgent bool `json:"urgent"`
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
		// 锚点标签也要下发：详情页与列表页对"同一个锚点层级"的说法必须一致，
		// 否则同一张实例在两个页面上一个标"弱兜底"一个不标。
		v.AnchorLabel, v.AnchorWeak = AnchorLabel(v.AnchorLevel)
		v.FaultClassLabel = FaultClassLabel(v.FaultClass)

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

// handleListIncidents GET /api/v1/incidents?status=open&limit=100
//
// 列表页专用：一次查完每行需要的全部信息（工单数 / 在响数 / 最严重级别 /
// 是否已确认 / 升级倒计时），前端不再为每行补一次请求。
//
// status 非法值 → 400 而不是静默不过滤（见 IncidentStatusFilter 的注释）。
func (s *Server) handleListIncidents(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		status, ok := IncidentStatusFilter(r.URL.Query().Get("status"))
		if !ok {
			writeErr(w, http.StatusBadRequest, "status 只能是 open / resolved / closed")
			return
		}
		limit := IncidentLimit(r.URL.Query().Get("limit"))

		// 权限矩阵里没有"按团队管故障实例"这一层（告警层已去团队，见 PRD 02 §0 #9），
		// 所以这里不做团队过滤 —— 但**必须记下这件事**，别让后来人以为漏了。
		rows, err := s.db.Query(r.Context(), `
			SELECT i.id::text, i.fault_class, i.anchor_level, i.dims, i.scope, i.status,
			       i.alert_count, i.opened_at, i.updated_at, i.resolved_at, i.merge_decision,
			       i.escalated_at, i.split_count, i.anchor_up_count,
			       COALESCE(t.ticket_count, 0), COALESCE(t.firing_count, 0),
			       COALESCE(t.severity, ''), COALESCE(t.acked, false),
			       GREATEST(0, EXTRACT(EPOCH FROM (now() - i.opened_at))::int),
			       (SELECT MAX(t2.acknowledged_at) FROM core_tickets t2
			        WHERE t2.incident_id = i.id AND t2.status IN ('open','in_progress'))
			FROM core_incidents i
			LEFT JOIN LATERAL (
			    SELECT count(*)::int AS ticket_count,
			           count(*) FILTER (WHERE status IN ('open','in_progress'))::int AS firing_count,
			           MIN(severity) FILTER (WHERE status IN ('open','in_progress')) AS severity,
			           bool_or(acknowledged_at IS NOT NULL) AS acked
			    FROM core_tickets
			    WHERE incident_id = i.id
			) t ON true
			WHERE ($1 = '' OR i.status = $1)
			ORDER BY i.updated_at DESC LIMIT $2`, status, limit)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询故障实例失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		defer rows.Close()

		out := make([]incidentView, 0, 16)
		// 排序用的纯函数输入：与返回的切片一一对应（同序追加）。
		order := make([]IncidentRow, 0, 16)
		for rows.Next() {
			var v incidentView
			var dims, decision []byte
			var ackedAt *time.Time
			var acked bool
			var elapsed int
			if err := rows.Scan(&v.ID, &v.FaultClass, &v.AnchorLevel, &dims, &v.Scope,
				&v.Status, &v.AlertCount, &v.OpenedAt, &v.UpdatedAt, &v.ResolvedAt, &decision,
				&v.EscalatedAt, &v.SplitCount, &v.AnchorUpCount,
				&v.TicketCount, &v.FiringCount, &v.Severity, &acked, &elapsed, &ackedAt); err != nil {
				logx.Ctx(r.Context()).Error("扫故障实例失败", "err", err)
				break
			}
			_ = json.Unmarshal(dims, &v.Dims)
			v.MergeDecision = json.RawMessage(decision)
			// 升级判定与详情页走**同一个函数** —— 两处各写一遍的话，
			// 列表显示"还有 3 分钟"、点进去说"已升级"这种事迟早发生。
			v.Escalation = s.escalationView(r.Context(), v.Severity, ackedAt, v.EscalatedAt, v.OpenedAt, elapsed)
			row := IncidentRow{
				ID: v.ID, AnchorLevel: v.AnchorLevel, AlertCount: v.AlertCount,
				TicketCount: v.TicketCount, FiringCount: v.FiringCount,
				Severity: v.Severity, Acked: acked, Escalated: v.EscalatedAt != nil,
				Remaining:          remOf(v.Escalation),
				EscalationAfterMin: afterMinOf(v.Escalation),
			}
			// 把判急的**结论**下发，而不是让前端照着 escalation 再推一遍。
			v.Urgent = row.Urgent()
			v.AnchorLabel, v.AnchorWeak = AnchorLabel(v.AnchorLevel)
			v.FaultClassLabel = FaultClassLabel(v.FaultClass)
			out = append(out, v)
			order = append(order, row)
		}
		if err := rows.Err(); err != nil {
			logx.Ctx(r.Context()).Error("遍历故障实例失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}

		// 按"该先看哪个"重排（急的在前）。纯函数在 incident_list.go，
		// 有测试钉住"已升级的必须排在告警最多的前面"。
		SortIncidents(order)
		rank := make(map[string]int, len(order))
		for i, o := range order {
			rank[o.ID] = i
		}
		sort.SliceStable(out, func(i, j int) bool { return rank[out[i].ID] < rank[out[j].ID] })

		statuses := make(map[string]string, len(out))
		for _, v := range out {
			statuses[v.ID] = v.Status
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"incidents": out,
			"summary":   SummarizeIncidents(order, statuses),
		})
	})(w, r)
}

// remOf 从升级视图里取剩余秒数（nil 安全）。
func remOf(e *escalationView) int {
	if e == nil {
		return 0
	}
	return e.RemainingSecs
}

// afterMinOf 从升级视图里取"该级别多久没确认就升级"（nil 安全）。
//
// 与 remOf 一起用：只看 RemainingSecs 无法区分"倒计时跑完"和"该级别不升级"，
// 两者的 RemainingSecs 都是 0（见 IncidentRow.Remaining 的注释）。
func afterMinOf(e *escalationView) int {
	if e == nil {
		return 0
	}
	return e.AfterMinutes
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
