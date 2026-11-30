package core

import (
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

// canWrite 判定「能不能在这个业务组上写工单」。
func (s *Server) canWrite(r *http.Request, id *Identity, groupID string) bool {
	ok, err := s.authz.CanGroup(r.Context(), id.subject(), authz.TicketWrite, groupID)
	if err != nil {
		log.Printf("判定 ticket:write 失败: %v", err)
		return false
	}
	return ok
}

type createTicketReq struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	BusiGroupID string `json:"busi_group_id"`
	Severity    string `json:"severity"`
}

func (s *Server) handleCreateTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var req createTicketReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if len([]rune(req.Title)) < 4 {
			writeErr(w, http.StatusBadRequest, "标题至少 4 个字")
			return
		}
		if req.BusiGroupID == "" {
			writeErr(w, http.StatusBadRequest, "必须选业务组")
			return
		}
		// 业务组必须存在，否则外键直接报 500，这里给个明确的话
		groups, err := s.groups.ListGroups(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询业务组失败")
			return
		}
		found := false
		for _, g := range groups {
			if g.ID == req.BusiGroupID {
				found = true
				break
			}
		}
		if !found {
			writeErr(w, http.StatusBadRequest, "业务组不存在: "+req.BusiGroupID)
			return
		}
		if !s.canWrite(r, id, req.BusiGroupID) {
			writeErr(w, http.StatusForbidden, "缺少该业务组的 ticket:write")
			return
		}

		t, err := s.tickets.Create(r.Context(), ticket.NewTicket{
			Title: req.Title, Description: req.Description, BusiGroupID: req.BusiGroupID,
			Severity: req.Severity, CreatorMail: id.Email, CreatorName: id.Name,
		})
		if err != nil {
			log.Printf("建单失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "建单失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "ticket.create", "ticket", t.ID,
			map[string]any{"code": t.Code, "group": t.BusiGroupID, "severity": t.Severity})
		writeJSON(w, http.StatusCreated, t)
	})(w, r)
}

// withWritableTicket 取单 → 判权限 → 交给业务函数。
func (s *Server) withWritableTicket(w http.ResponseWriter, r *http.Request, id *Identity,
	fn func(t *ticket.Ticket) (*ticket.Ticket, error)) {
	t, err := s.tickets.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, ticket.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "工单不存在")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "查询失败")
		return
	}
	if !s.canWrite(r, id, t.BusiGroupID) {
		writeErr(w, http.StatusForbidden, "缺少该业务组的 ticket:write")
		return
	}
	updated, err := fn(t)
	switch {
	case errors.Is(err, ticket.ErrBadState):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, ticket.ErrNotFound):
		writeErr(w, http.StatusNotFound, "工单不存在")
	case err != nil:
		// 校验类错误（如"处理过程至少 4 个字"）直接回给用户
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeJSON(w, http.StatusOK, updated)
	}
}

func (s *Server) handleClaimTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		s.withWritableTicket(w, r, id, func(t *ticket.Ticket) (*ticket.Ticket, error) {
			return s.tickets.Claim(r.Context(), t.ID, id.Email, id.Name)
		})
	})(w, r)
}

type resolveReq struct {
	RootCause  string `json:"root_cause"`
	Resolution string `json:"resolution"`
}

func (s *Server) handleResolveTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var req resolveReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		s.withWritableTicket(w, r, id, func(t *ticket.Ticket) (*ticket.Ticket, error) {
			return s.tickets.Resolve(r.Context(), t.ID, id.Email, id.Name, req.RootCause, req.Resolution)
		})
	})(w, r)
}

type closeReq struct {
	Review string `json:"review"`
}

func (s *Server) handleCloseTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var req closeReq
		_ = readJSON(r, &req) // 备注可选
		s.withWritableTicket(w, r, id, func(t *ticket.Ticket) (*ticket.Ticket, error) {
			return s.tickets.Close(r.Context(), t.ID, id.Email, id.Name, req.Review)
		})
	})(w, r)
}

type assignReq struct {
	AssigneeEmail string `json:"assignee_email"`
	AssigneeName  string `json:"assignee_name"`
}

// handleAssignTicket 指派 / 转派。状态不变，等人确认接手。
func (s *Server) handleAssignTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var req assignReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		s.withWritableTicket(w, r, id, func(t *ticket.Ticket) (*ticket.Ticket, error) {
			return s.tickets.Assign(r.Context(), t.ID, id.Email, id.Name, req.AssigneeEmail, req.AssigneeName)
		})
	})(w, r)
}

// handleAcknowledgeTicket 确认接手。只有被指派人自己可以确认（管理员除外）。
func (s *Server) handleAcknowledgeTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		s.withWritableTicket(w, r, id, func(t *ticket.Ticket) (*ticket.Ticket, error) {
			isAdmin := id.Can("iam:write")
			if t.AssigneeEmail != "" && t.AssigneeEmail != id.Email && !isAdmin {
				return nil, fmt.Errorf("%w（这张单指派给了 %s，需要对方确认或由管理员转派）",
					ticket.ErrBadState, t.AssigneeEmail)
			}
			return s.tickets.Acknowledge(r.Context(), t.ID, id.Email, id.Name)
		})
	})(w, r)
}

type reopenReq struct {
	Reason string `json:"reason"`
}

func (s *Server) handleReopenTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var req reopenReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		s.withWritableTicket(w, r, id, func(t *ticket.Ticket) (*ticket.Ticket, error) {
			return s.tickets.Reopen(r.Context(), t.ID, id.Email, id.Name, req.Reason)
		})
	})(w, r)
}

type commentReq struct {
	Body string `json:"body"`
}

func (s *Server) handleCommentTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var req commentReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		t, err := s.tickets.Get(r.Context(), r.PathValue("id"))
		if errors.Is(err, ticket.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "工单不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		if !s.canWrite(r, id, t.BusiGroupID) {
			writeErr(w, http.StatusForbidden, "缺少该业务组的 ticket:write")
			return
		}
		if err := s.tickets.Comment(r.Context(), t.ID, id.Email, id.Name, req.Body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}

func (s *Server) handleTicketEvents(w http.ResponseWriter, r *http.Request) {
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
		if err != nil || !ok {
			writeErr(w, http.StatusForbidden, "无权查看该工单")
			return
		}
		events, err := s.tickets.Events(r.Context(), t.ID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": events})
	})(w, r)
}
