package core

import (
	"errors"
	"log"
	"net/http"
	"strconv"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

// visibleGroups 是这个人能看的业务组列表。
// 有全局 ticket:read 就是全部组；否则只算绑了 ticket:read 的那几个组。
func (s *Server) visibleGroups(r *http.Request, id *Identity) ([]string, error) {
	groups, err := s.groups.ListGroups(r.Context())
	if err != nil {
		return nil, err
	}
	// 全局通配或全局带 ticket:read → 全都可见
	if id.Can(authz.TicketRead) {
		out := make([]string, 0, len(groups))
		for _, g := range groups {
			out = append(out, g.ID)
		}
		return out, nil
	}
	// 否则逐个组判定：范围绑定只对所属组生效
	var out []string
	for _, g := range groups {
		ok, err := s.authz.CanGroup(r.Context(), id.subject(), authz.TicketRead, g.ID)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, g.ID)
		}
	}
	return out, nil
}

func (s *Server) handleListTickets(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		allowed, err := s.visibleGroups(r, id)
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
		writeJSON(w, http.StatusOK, t)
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
