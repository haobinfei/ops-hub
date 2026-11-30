package core

import (
	"errors"
	"log"
	"net/http"
	"strconv"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

// visibleGroups 是这个人能看的业务组列表（按指定能力过滤）。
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
			log.Printf("计算可见业务组失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "判定失败")
			return
		}
		q := r.URL.Query()
		status := q.Get("status")
		limit := atoiDefault(q.Get("limit"), 50)
		offset := atoiDefault(q.Get("offset"), 0)

		list, err := s.tickets.List(r.Context(), allowed, status, limit, offset)
		if err != nil {
			log.Printf("查询工单失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		total, err := s.tickets.CountVisible(r.Context(), allowed, status)
		if err != nil {
			log.Printf("统计工单失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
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

		writeJSON(w, http.StatusOK, map[string]any{
			"tickets": list,
			"groups":  allowed,
			"total":   total,
			"offset":  offset,
		})
	})(w, r)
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
		ok, err := s.authz.CanGroup(r.Context(), id.subject(), authz.TicketRead, t.BusiGroupID)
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
		writeJSON(w, http.StatusOK, map[string]any{
			"ticket": t,
			"alerts": alerts,
		})
	})(w, r)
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
