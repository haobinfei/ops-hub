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

	"github.com/jackc/pgx/v5"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/incident"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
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
	// RecurCount / Round 是代际（ADR 0002 决定三：与 split/merge_back/anchor_up
	// 同口径，供展示与复盘）：Round 从 1 起，每复发一次 +1。
	// `omitempty` 让第一轮的实例不多一个「第 1 轮」的噪音，只有在真的复发过时
	// 页面才显示「复发第 N 轮」—— 没复发过的实例显示"第 1 轮"等于没说。
	RecurCount int `json:"recur_count,omitempty"`
	Round      int `json:"round,omitempty"`
	// MergeBackCount 是被并回过来的单数（0052）：与 SplitCount 互为反向动作，
	// 一起看能判断"引擎在这里反复动过"。
	MergeBackCount int `json:"merge_back_count,omitempty"`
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

	// ---- 父子关联（PRD 05 §#2 / US-304）----
	//
	// IsResource 与通知层用的是**同一个判据**（incident.IsResourceKey）：
	// 引擎认为它是父、而列表页不认的话，那个"覆盖 N 个症状实例"的标记
	// 会时有时无，而两处代码单看都对。
	IsResource bool `json:"is_resource,omitempty"`
	// Parents / Children 是关联的实例摘要（够列表与抽屉展示，不用再打一次请求）。
	//
	// 列表接口只填**数量**（ParentCount / ChildCount），不填明细：
	// 100 行各带一份明细意味着 100 次额外查询，而列表上只需要那个"10 症状
	// = 1 共同根因"的信号，明细点进详情才有用。
	Parents  []linkedIncident `json:"parents,omitempty"`
	Children []linkedIncident `json:"children,omitempty"`
	// ParentCount / ChildCount 是父子关联的数量（列表与详情都填）。
	ParentCount int `json:"parent_count,omitempty"`
	ChildCount  int `json:"child_count,omitempty"`
	// ImpactedApps 是子实例工单去重后的**应用个数** —— 父实例自己可能一张工单
	// 都没有（DB 告警建的是资源实例），"影响了几个应用"只能从子实例算。
	// 不填的话页面上会写"影响 0 个应用"，而实际上是 10 个。
	ImpactedApps int `json:"impacted_apps,omitempty"`

	// Restart 是该实例下重启类告警的汇总（US-204：incident 上有重启次数与时间分布）。
	//
	// 不是重启类故障时**整个字段不出现**（而不是给 0）：页面上渲染"重启 0 次"
	// 会被读成"查过了、确实没重启"，而真相可能是这个实例压根不是重启类
	// —— 这两种情况在运维眼里的意义完全不同。
	Restart *ticket.RestartView `json:"restart,omitempty"`
}

// linkedIncident 是关联实例的精简视图。
//
// 只需要"点得进去 + 看得出是什么"：id（跳转）、类别中文名、锚点中文名、
// 状态、告警数。不带 tickets —— 那是详情接口的事，塞进来会让列表接口
// 为每个父额外查一次工单表。
type linkedIncident struct {
	ID              string `json:"id"`
	FaultClass      string `json:"fault_class"`
	FaultClassLabel string `json:"fault_class_label,omitempty"`
	AnchorLevel     string `json:"anchor_level"`
	AnchorLabel     string `json:"anchor_label,omitempty"`
	Status          string `json:"status"`
	AlertCount      int    `json:"alert_count"`
	// TicketCount 让"这个子实例有几张单"一眼可见 —— 父的清单要能看出
	// 它替谁承担了什么，只有一个名字不够。
	TicketCount int `json:"ticket_count,omitempty"`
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
		var severity, mergeKey string
		var ackedAt *time.Time
		var elapsed int
		err := s.db.QueryRow(r.Context(), `
			SELECT i.id::text, i.fault_class, i.anchor_level, i.dims, i.scope, i.status, i.alert_count,
			       i.opened_at, i.updated_at, i.resolved_at, i.merge_decision, i.escalated_at,
			       i.recur_count, i.round, i.merge_back_count,
			       COALESCE((SELECT MIN(t.severity) FROM core_tickets t
			                 WHERE t.incident_id = i.id AND t.status IN ('open','in_progress')), ''),
			       (SELECT MAX(t.acknowledged_at) FROM core_tickets t
			        WHERE t.incident_id = i.id AND t.status IN ('open','in_progress')),
			       GREATEST(0, EXTRACT(EPOCH FROM (now() - i.opened_at))::int),
			       i.merge_key
			FROM core_incidents i WHERE i.id = $1`, incID).
			Scan(&v.ID, &v.FaultClass, &v.AnchorLevel, &dims, &v.Scope, &v.Status,
				&v.AlertCount, &v.OpenedAt, &v.UpdatedAt, &v.ResolvedAt, &decision,
				&v.EscalatedAt, &v.RecurCount, &v.Round, &v.MergeBackCount,
				&severity, &ackedAt, &elapsed, &mergeKey)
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
		v.IsResource = incident.IsResourceKey(mergeKey, v.Scope)
		s.fillIncidentLinks(r.Context(), &v)
		// 重启汇总（US-204）：从**该实例下所有单**的事件去重统计。
		// 失败只记日志：少了这块不该让整张实例打不开（同父子关联的处置）。
		if rv, has, err := s.tickets.IncidentRestartSummary(r.Context(), incID); err != nil {
			logx.Ctx(r.Context()).Warn("读取实例重启汇总失败，页面将不显示该块", "err", err, "incident", incID)
		} else if has {
			v.Restart = &rv
		}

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

// fillIncidentLinks 填父子关联（PRD 05 §#2 / US-304）。
//
// 两个方向都查，且**用同一张表、同一个 view 构造**（linkedOf）。
// 只查一个方向的话会出现"父看得见子、子看不见父"—— 值班从子实例点进去
// 找不到共同根因，从父点进去找得到，页面上一个方向有另一个方向没有，
// 而没有哪一处代码单看是错的。
//
// 查不到（表不存在/库异常）时只记日志、不置错：父子是**增益信息**，
// 拿不到时页面少一块，不该让整个实例详情打不开。
func (s *Server) fillIncidentLinks(ctx context.Context, v *incidentView) {
	// 子 → 父：我是谁的症状。
	if rows, err := s.db.Query(ctx, `
		SELECT p.id::text, p.fault_class, p.anchor_level, p.status, p.alert_count,
		       COALESCE(tt.ticket_count, 0)
		FROM core_incident_links l
		JOIN core_incidents p ON p.id = l.parent_id
		LEFT JOIN LATERAL (
		    SELECT count(*)::int AS ticket_count FROM core_tickets
		    WHERE incident_id = p.id
		) tt ON true
		WHERE l.child_id = $1::uuid
		ORDER BY p.opened_at`, v.ID); err != nil {
		logx.Ctx(ctx).Warn("读取父实例失败，页面将不显示共同根因", "err", err, "incident", v.ID)
	} else {
		v.Parents = scanLinked(rows)
	}

	// 父 → 子：我影响了谁。这是"10 个症状 = 1 个根因"的那一半。
	if rows, err := s.db.Query(ctx, `
		SELECT c.id::text, c.fault_class, c.anchor_level, c.status, c.alert_count,
		       COALESCE(tt.ticket_count, 0)
		FROM core_incident_links l
		JOIN core_incidents c ON c.id = l.child_id
		LEFT JOIN LATERAL (
		    SELECT count(*)::int AS ticket_count FROM core_tickets
		    WHERE incident_id = c.id
		) tt ON true
		WHERE l.parent_id = $1::uuid
		ORDER BY c.opened_at`, v.ID); err != nil {
		logx.Ctx(ctx).Warn("读取子实例失败，页面将不显示受影响实例", "err", err, "incident", v.ID)
	} else {
		v.Children = scanLinked(rows)
	}

	// 影响面只对父有意义：父自己常没有工单，直接数自己的会把"影响 10 个应用"
	// 说成"影响 0 个"。按子实例的工单去重数应用名 —— 与通知层的
	// affectedAppsOf 是同一条口径（都用 app_service/app_id 兜底）。
	if len(v.Children) > 0 {
		ids := make([]string, 0, len(v.Children))
		for _, c := range v.Children {
			ids = append(ids, c.ID)
		}
		v.ImpactedApps = s.countImpactedApps(ctx, ids)
	}
}

// scanLinked 把关联查询结果扫成摘要列表。查询失败/扫描中断时返回已读到的部分
// （而不是 nil）：列表上少几行比整块消失好定位。
func scanLinked(rows pgx.Rows) []linkedIncident {
	defer rows.Close()
	out := make([]linkedIncident, 0, 4)
	for rows.Next() {
		var l linkedIncident
		if err := rows.Scan(&l.ID, &l.FaultClass, &l.AnchorLevel, &l.Status,
			&l.AlertCount, &l.TicketCount); err != nil {
			return out
		}
		l.FaultClassLabel = FaultClassLabel(l.FaultClass)
		l.AnchorLabel, _ = AnchorLabel(l.AnchorLevel)
		out = append(out, l)
	}
	return out
}

// countImpactedApps 数一组实例下有多少个**不同的应用**。
//
// 用 COALESCE(app_service, app_id, '未知') 与通知层一致：两边口径不同的话，
// 同一时刻通知说"受影响 10 个"、页面说"9 个"，而没人知道该信哪个。
func (s *Server) countImpactedApps(ctx context.Context, incidentIDs []string) int {
	if len(incidentIDs) == 0 {
		return 0
	}
	var n int
	err := s.db.QueryRow(ctx, `
		SELECT count(DISTINCT COALESCE(NULLIF(t.app_service,''), NULLIF(t.app_id,''), '未知'))
		FROM core_tickets t
		WHERE t.incident_id = ANY($1::uuid[])`, incidentIDs).Scan(&n)
	if err != nil {
		// 与通知层同样处理：数不出来就不显示这个数，而不是显示 0
		// —— 0 会被读成"没有应用受影响"，那是相反的事实。
		logx.Ctx(ctx).Warn("统计受影响应用数失败，页面将不显示该数字", "err", err)
		return 0
	}
	return n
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
			       i.recur_count, i.round, i.merge_back_count,
			       COALESCE(t.ticket_count, 0), COALESCE(t.firing_count, 0),
			       COALESCE(t.severity, ''), COALESCE(t.acked, false),
			       GREATEST(0, EXTRACT(EPOCH FROM (now() - i.opened_at))::int),
			       (SELECT MAX(t2.acknowledged_at) FROM core_tickets t2
			        WHERE t2.incident_id = i.id AND t2.status IN ('open','in_progress')),
			       i.merge_key,
			       (SELECT count(*)::int FROM core_incident_links l WHERE l.child_id = i.id),
			       (SELECT count(*)::int FROM core_incident_links l WHERE l.parent_id = i.id)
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
			var mergeKey string
			if err := rows.Scan(&v.ID, &v.FaultClass, &v.AnchorLevel, &dims, &v.Scope,
				&v.Status, &v.AlertCount, &v.OpenedAt, &v.UpdatedAt, &v.ResolvedAt, &decision,
				&v.EscalatedAt, &v.SplitCount, &v.AnchorUpCount,
				&v.RecurCount, &v.Round, &v.MergeBackCount,
				&v.TicketCount, &v.FiringCount, &v.Severity, &acked, &elapsed, &ackedAt,
				&mergeKey, &v.ParentCount, &v.ChildCount); err != nil {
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
			// 列表上也要能看出"这行是共同根因"。判据与通知层同一个函数 ——
			// 前端按 anchor_level=='dep' 自己推的话，与引擎的
			// scope=global 那一支就漂了。
			v.IsResource = incident.IsResourceKey(mergeKey, v.Scope)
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
