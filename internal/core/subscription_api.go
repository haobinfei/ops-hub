package core

// 订阅视图接口（US-301）：GET /api/v1/my-incidents
//
// 一次查询拿到"我团队名下 app 受影响的故障"，不走 N+1：
//   core_incidents ← core_tickets (incident_id) ← core_ticket_alerts (labels.namespace)
//   再与 core_team_ns / 我所属团队比对。
//
// 权限：需要 `ticket:read`（订阅者档）。**不需要 alert:read** ——
// 研发不该被判为"没有告警域权限"从而看不到自己的故障（PRD 02 §0 #9：
// 一线只有一个运维值班面，研发只在升级时被通知，但订阅视图是他的入口）。
//
// 只读：这个接口不出任何写操作。订阅者能做的三个动作（评论/关注/接手）
// 走已有的工单接口，权限由 ActionsForSubscriber 下发给前端做按钮显隐，
// **接口层仍是各自判权**（前端藏按钮不是权限边界）。

import (
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// subscriptionPage 是订阅视图的返回体。
type subscriptionPage struct {
	Incidents []SubscriptionRow `json:"incidents"`
	// MyTeams 是判定"我的"所用的团队列表。
	// **必须回显**：研发看到空列表时，第一个问题就是"是没故障还是我被算成没团队"。
	// 不回显的话，这两种情况在页面上长得一模一样。
	MyTeams []string `json:"my_teams"`
	// ScopeNote 是一句给用户看的口径说明（后端拼，前端只显示）。
	ScopeNote string `json:"scope_note"`
}

func (s *Server) handleMyIncidents(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.TicketRead) {
			writeErr(w, http.StatusForbidden, "需要 ticket:read")
			return
		}
		// 我的团队来自 authd 的 groups（与"有权限看"正交，见 Identity.Groups）。
		myTeams := id.Groups
		page := subscriptionPage{
			Incidents: []SubscriptionRow{},
			MyTeams:   myTeams,
			ScopeNote: scopeNote(len(myTeams)),
		}
		if len(myTeams) == 0 {
			// 不属于任何团队：空列表 + 说明。
			// **不是错误**（新同事还没加团队很正常），但绝不能退化成"看全部"。
			writeJSON(w, http.StatusOK, page)
			return
		}

		scopes, err := s.loadTeamScopes(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("读取 namespace 归属失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}

		rows, err := s.db.Query(r.Context(), `
			SELECT i.id::text, i.anchor_rule_id, i.status, i.opened_at, i.resolved_at,
			       COALESCE(t.severity, ''),
			       COALESCE(t.namespaces, '[]'::jsonb), COALESCE(t.app_ids, '{}'), COALESCE(t.owners, '{}'),
			       COALESCE(t.open_tickets, '[]'::jsonb)
			FROM core_incidents i
			LEFT JOIN LATERAL (
			    SELECT MIN(tk.severity) FILTER (WHERE tk.status IN ('open','in_progress')) AS severity,
			           -- 带集群维度收集受影响对象：同名 namespace 在不同集群可能归不同团队
			           jsonb_agg(DISTINCT jsonb_build_object(
			               'cluster', COALESCE(ta.labels->>'cluster', ''),
			               'namespace', ta.labels->>'namespace'))
			             FILTER (WHERE ta.labels->>'namespace' IS NOT NULL) AS namespaces,
			           array_agg(DISTINCT ta.app_id) FILTER (WHERE ta.app_id <> '') AS app_ids,
			           array_agg(DISTINCT tk.app_owner) FILTER (WHERE tk.app_owner <> '') AS owners,
			           -- 还开着的单（id/code/团队）：订阅者的"申请接手"与"看时间线"
			           -- 要有落点。已关闭的单不列 —— 申请了也没人会处理。
			           jsonb_agg(jsonb_build_object(
			               'id', tk.id::text, 'code', tk.code, 'team', tk.team_name))
			             FILTER (WHERE tk.status IN ('open','in_progress')) AS open_tickets
			    FROM core_tickets tk
			    LEFT JOIN core_ticket_alerts ta ON ta.ticket_id = tk.id
			    WHERE tk.incident_id = i.id
			) t ON true
			WHERE i.status <> 'closed'
			ORDER BY i.opened_at DESC
			LIMIT 200`)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询我的受影响故障失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		defer rows.Close()

		now := time.Now()
		for rows.Next() {
			var incID, class, status, severity string
			var openedAt time.Time
			var resolvedAt *time.Time
			var nsRaw []byte
			var appIDs, owners []string
			var openTickets []byte
			if err := rows.Scan(&incID, &class, &status, &openedAt, &resolvedAt,
				&severity, &nsRaw, &appIDs, &owners, &openTickets); err != nil {
				// 单行失败不整页失败 —— 但要记日志，
				// 静默跳过会让人以为"这次故障本来就不关我的事"。
				logx.Ctx(r.Context()).Warn("扫我的受影响故障失败，该行跳过", "err", err)
				continue
			}
			var namespaces []clusterNS
			if err := json.Unmarshal(nsRaw, &namespaces); err != nil {
				logx.Ctx(r.Context()).Warn("解析受影响 namespace 失败，该行跳过", "err", err, "incident", incID)
				continue
			}
			// 只留下与我团队有关的
			if incidentScopeBy(scopes, myTeams, namespaces, appIDs, owners) != ScopeMine {
				continue
			}
			myAff := myAffectedBy(scopes, myTeams, namespaces, appIDs)
			tid, tcode, tteam, err := pickMyTicket(openTickets, myTeams)
			if err != nil {
				// 解析失败与"没我的单"在页面上长得一样（按钮都不显示），
				// 不留痕的话上游数据坏了会被当成"这次故障与我无关"。
				logx.Ctx(r.Context()).Warn("解析实例下开着的单失败，本行操作按钮将不可用",
					"err", err, "incident", incID)
			}
			// 我在这张落点单的**团队**上有没有写权限（ticket:write 或 ticket:comment）。
			//
			// ⚠️ 这一维不能漏，而且是"只读角色会拿到点了 403 的按钮"那个真实缺陷的修法：
			// ActionsForSubscriber 的前两个前提（关他的事、有落点单）只描述
			// "这一行是什么"，推不出"他本人能不能动手"。readonly 角色有 ticket:read，
			// 能进这一页、能看到行，但**没有** ticket:comment。
			//
			// 必须按**这张单的团队**（tteam）判，不能按"我所属的任意团队"判：
			// 权限是按团队授的，"团队 A 有 comment、单却属于团队 B"时按 A 判就会
			// 给出一个点下去 403 的按钮 —— 与落点单挑法（pickMyTicket 按 tteam）
			// 口径不一致，正是"一份判据两处实现"。
			//
			// 没有落点单（tid 空）就不判权限：此时 hasTicket=false，
			// ActionsForSubscriber 无论 canWrite 是什么都会关掉全部按钮，
			// 理由是"没有你团队还开着的单"（更贴近用户能理解的那件事）。
			canWrite := false
			if tid != "" {
				canWrite = s.canComment(r, id, tteam)
			}
			page.Incidents = append(page.Incidents, BuildSubscriptionRow(
				incID, class, s.ruleNameOrID(r.Context(), class), status, severity, openedAt, resolvedAt, now, myAff, tid, tcode, canWrite))
		}
		if err := rows.Err(); err != nil {
			logx.Ctx(r.Context()).Error("遍历我的受影响故障失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}

		// 仍在受影响的排前面（研发最该先看"现在还在烧的"），
		// 同状态按开始时间倒序 —— 与值班侧"该先看哪个"的理由一致。
		sort.SliceStable(page.Incidents, func(i, j int) bool {
			oi, oj := page.Incidents[i].Status == IncidentOpen, page.Incidents[j].Status == IncidentOpen
			if oi != oj {
				return oi
			}
			return page.Incidents[i].OpenedAt.After(page.Incidents[j].OpenedAt)
		})

		writeJSON(w, http.StatusOK, page)
	})(w, r)
}

// scopeNote 是按"我有没有团队"给的说明。后端拼、前端只显示（PRD 02 §0 #11）。
func scopeNote(teamCount int) string {
	if teamCount == 0 {
		return "你还不属于任何团队，所以这里没有内容 —— 先让管理员把你加进团队，或去 Iam 页确认归属。"
	}
	return "这里只列你所属团队名下的 app 受影响的故障；处置操作请在工单详情页做。"
}
