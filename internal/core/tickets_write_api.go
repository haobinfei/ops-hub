package core

import (
	"errors"
	"net/http"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// canWrite 判定「能不能在这个团队上写工单」。
func (s *Server) canWrite(r *http.Request, id *Identity, groupID string) bool {
	ok, err := s.authz.CanGroup(r.Context(), id.subject(), authz.TicketWrite, groupID)
	if err != nil {
		logx.Ctx(r.Context()).Error("判定 ticket:write 失败", "err", err)
		return false
	}
	return ok
}

// canComment 判定「能不能在这个团队上评论工单」（US-302 的订阅者档）。
//
// 接受 ticket:write **或** ticket:comment —— 前者天然涵盖后者：
// 能改状态的人当然也能评论，要求运维额外再配一个 comment 能力是荒唐的。
//
// 反向不成立：ticket:comment 只能评论与申请接手，认领 / 解决 / 关闭 / 拆分
// 仍然走 canWrite。这条边界是 US-302「不能改状态」的实现点，
// 所以它必须是一个能被测试钉住的函数，而不是散落在各个 handler 里的 or 条件。
func (s *Server) canComment(r *http.Request, id *Identity, groupID string) bool {
	for _, cap := range []string{authz.TicketWrite, authz.TicketComment} {
		ok, err := s.authz.CanGroup(r.Context(), id.subject(), cap, groupID)
		if err != nil {
			logx.Ctx(r.Context()).Error("判定评论权限失败", "err", err, "cap", cap)
			return false
		}
		if ok {
			return true
		}
	}
	return false
}

type createTicketReq struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	TeamName    string `json:"team_name"`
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
		if req.TeamName == "" {
			writeErr(w, http.StatusBadRequest, "必须选团队")
			return
		}
		// 团队必须存在，否则报错，这里给个明确的话
		groups, err := s.groups.ListTeams(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询团队失败")
			return
		}
		found := false
		for _, g := range groups {
			if g.Name == req.TeamName {
				found = true
				break
			}
		}
		if !found {
			writeErr(w, http.StatusBadRequest, "团队不存在: "+req.TeamName)
			return
		}
		if !s.canWrite(r, id, req.TeamName) {
			writeErr(w, http.StatusForbidden, "缺少该团队的 ticket:write")
			return
		}

		t, err := s.tickets.Create(r.Context(), ticket.NewTicket{
			Title: req.Title, Description: req.Description, TeamName: req.TeamName,
			Severity: req.Severity, CreatorMail: id.Email, CreatorName: id.Name,
		})
		if err != nil {
			logx.Ctx(r.Context()).Error("建单失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "建单失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "ticket.create", "ticket", t.ID,
			map[string]any{"code": t.Code, "group": t.TeamName, "severity": t.Severity})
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
	if !s.canWrite(r, id, t.TeamName) {
		writeErr(w, http.StatusForbidden, "缺少该团队的 ticket:write")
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
			// 管理员可以代确认（值班换人、对方不在时不必先转派）
			return s.tickets.Acknowledge(r.Context(), t.ID, id.Email, id.Name, id.Can("iam:write"))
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

// handleCommentTicket 评论。订阅者（ticket:comment）也能评 —— 这是 US-302 里
// 「能评论」的实现点；不能改状态那部分由 canWrite 挡在认领/解决/关闭/拆分上。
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
		if !s.canComment(r, id, t.TeamName) {
			writeErr(w, http.StatusForbidden, "缺少该团队的 ticket:write / ticket:comment")
			return
		}
		if err := s.tickets.Comment(r.Context(), t.ID, id.Email, id.Name, req.Body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}

// handleClaimRequestTicket 「申请接手」（US-302）。
//
// **与 /claim 是两件事**，这是本接口存在的全部理由：
//
//	/claim          运维认领：open → in_progress + 写 acknowledged_at（升级停）
//	/claim-request  订阅者申请：**只记一条事件**，状态与 ack 都不动
//
// 如果让订阅者走 /claim，研发点一下就悄悄接管了这单并停掉升级倒计时 ——
// 运维还没看，升级已经不可能发生。申请只是「我想接」，接不接由运维定。
//
// 权限用 canComment（与评论同一档）：申请接手不改状态，本质是"在时间线上说句话"。
func (s *Server) handleClaimRequestTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var req commentReq    // 复用 body 字段：申请可以带一句"为什么想接"
		_ = readJSON(r, &req) // 可选，空申请也允许（点了按钮但不想写字）
		t, err := s.tickets.Get(r.Context(), r.PathValue("id"))
		if errors.Is(err, ticket.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "工单不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		if !s.canComment(r, id, t.TeamName) {
			writeErr(w, http.StatusForbidden, "缺少该团队的 ticket:write / ticket:comment")
			return
		}
		if err := s.tickets.ClaimRequest(r.Context(), t.ID, id.Email, id.Name, req.Body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// 申请要让**当班运维**知道，否则按钮是安慰剂：
		// 研发以为申请了，运维从来没被通知过。
		s.notifyClaimRequest(r.Context(), t.ID, t.Code, t.Title, id.DisplayName())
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
		ok, err := s.authz.CanGroup(r.Context(), id.subject(), authz.TicketRead, t.TeamName)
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
