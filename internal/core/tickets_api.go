package core

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/faulttree"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// visibleGroups 是这个人能看的团队列表（按指定能力过滤）。
// 有全局能力就是全部组；否则只算在这个组上被授予该能力的那几个。
func (s *Server) visibleGroups(r *http.Request, id *Identity, cap string) ([]string, error) {
	groups, err := s.groups.ListTeams(r.Context())
	if err != nil {
		return nil, err
	}
	if id.Can(cap) {
		out := make([]string, 0, len(groups))
		for _, g := range groups {
			out = append(out, g.Name)
		}
		return out, nil
	}
	// 否则逐个组判定：范围绑定只对所属组生效
	var out []string
	for _, g := range groups {
		ok, err := s.authz.CanGroup(r.Context(), id.subject(), cap, g.Name)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, g.Name)
		}
	}
	return out, nil
}

func (s *Server) handleListTickets(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		allowed, err := s.visibleGroups(r, id, authz.TicketRead)
		if err != nil {
			logx.Ctx(r.Context()).Error("计算可见团队失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "判定失败")
			return
		}
		q := r.URL.Query()
		status := q.Get("status")
		limit := atoiDefault(q.Get("limit"), 50)
		offset := atoiDefault(q.Get("offset"), 0)

		// 按团队过滤：只在该人可见范围内收窄，不能借它越权。
		// team 为空 = 全部可见团队；传了值且不在可见范围 = 返回空。
		allAllowed := allowed // 筛选前的全部可见团队，给「新建工单」下拉用
		if team := q.Get("team"); team != "" {
			allowed = intersect(allowed, []string{team})
		}

		list, err := s.tickets.List(r.Context(), allowed, status, limit, offset)
		if err != nil {
			// 日志里带上失败原因；响应里带上 request_id —— 用户截图即可定位
			logx.Ctx(r.Context()).Error("查询工单失败", "err", err, "status", status,
				"limit", limit, "offset", offset)
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询失败")
			return
		}
		total, err := s.tickets.CountVisible(r.Context(), allowed, status)
		if err != nil {
			logx.Ctx(r.Context()).Error("统计工单失败", "err", err, "status", status)
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询失败")
			return
		}
		// 关联告警计数：列表上显示「1/3 在响」，否则要逐张点开才知道还剩几条
		ids := make([]string, 0, len(list))
		for _, t := range list {
			ids = append(ids, t.ID)
		}
		if counts, err := s.tickets.AlertCounts(r.Context(), ids); err == nil {
			for _, t := range list {
				if c, ok := counts[t.ID]; ok {
					t.AlertTotal, t.AlertFiring = c[0], c[1]
				}
			}
		}

		// 故障实例徽标（#13）：让列表上能看出"这几张单是同一次故障"。
		// 一次查询查完全部实例，绝不按行逐个查（50 行就是 50 个请求）。
		incIDs := make([]string, 0, len(list))
		for _, t := range list {
			if t.IncidentID != "" {
				incIDs = append(incIDs, t.IncidentID)
			}
		}
		badges := map[string]IncidentBadge{}
		if len(incIDs) > 0 {
			if b, err := s.fetchIncidentBadges(r.Context(), incIDs); err != nil {
				// 徽标是附加信息：查不到不该让整个工单列表 500。
				// 但必须记日志 —— 静默降级成"没有徽标"看起来与"本来就没有实例"一样。
				logx.Ctx(r.Context()).Warn("批量读取故障实例失败，列表将不带实例徽标", "err", err)
			} else {
				badges = b
			}
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"tickets":    withIncidentBadges(list, badges),
			"groups":     allowed,    // 当前筛选后可见的团队
			"all_groups": allAllowed, // 全部可见团队（新建工单下拉）
			"my_teams":   id.Groups,  // 我所属的团队（默认值给前端）
			"total":      total,
			"offset":     offset,
		})
	})(w, r)
}

// intersect 取交集，保持 a 的顺序。
func intersect(a, b []string) []string {
	set := make(map[string]bool, len(b))
	for _, v := range b {
		set[v] = true
	}
	out := make([]string, 0, len(a))
	for _, v := range a {
		if set[v] {
			out = append(out, v)
		}
	}
	return out
}

func (s *Server) handleGetTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		t, err := s.tickets.Get(r.Context(), r.PathValue("id"))
		if errors.Is(err, ticket.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "工单不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		ok, err := s.authz.CanGroup(r.Context(), id.subject(), authz.TicketRead, t.TeamName)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "判定失败")
			return
		}
		if !ok {
			// 不区分「不存在」和「无权看」：都是 403，避免探测
			writeErr(w, http.StatusForbidden, "无权查看该工单")
			return
		}
		alerts, _ := s.tickets.Alerts(r.Context(), t.ID)
		// 重启汇总（US-204）：只有重启类告警才有，不是重启类时该字段不出现
		// （而不是给一个 0 —— "0 次"会被读成"查过了、确实没重启"）。
		resp := map[string]any{
			"ticket": t,
			"alerts": alerts,
		}
		if fp, rule := restartAlertOf(alerts); rule != "" {
			restart, hasRestart, rerr := s.tickets.RestartSummary(r.Context(), fp, rule)
			if rerr != nil {
				// 拿不到就少一块，不该让整张单打不开（与父子关联同一处置）
				logx.Ctx(r.Context()).Warn("读取重启汇总失败，页面将不显示该块", "err", rerr, "ticket", t.ID)
			} else if hasRestart {
				resp["restart"] = restart
			}
		}
		writeJSON(w, http.StatusOK, resp)
	})(w, r)
}

// restartAlertOf 在该单的告警里找一条「重启类」，返回它的指纹与规则名。
//
// 为什么要找而不是用单上的 rule_name：一张单可能牵涉多条告警
// （linkAlert 会把后续并入的告警都挂上），而 t.RuleName 只记**第一条**建单的规则。
// 若建单那条不是重启类、后并入的才是（或反过来），拿 t.RuleName 判就会
// 整块漏掉 —— 而页面上什么都不显示，看起来与"这条规则不是重启类"一模一样。
//
// 指纹也必须用**命中那条告警**的：事件统计是按 fingerprint 数的，
// 拿别的告警的指纹去数，数出来的是另一条告警的重启次数。
//
// 判据来自 faulttree.IsRestartRule（单一实现），这里只负责"在已有数据里找一条"。
func restartAlertOf(alerts []ticket.TicketAlert) (fingerprint, ruleName string) {
	for _, a := range alerts {
		if faulttree.IsRestartRule(a.RuleName) {
			return a.Fingerprint, a.RuleName
		}
	}
	return "", ""
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}
