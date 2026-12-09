package core

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// handleListSilences GET /api/v1/silences —— 全部静默（含已过期）。
func (s *Server) handleListSilences(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AlertRead)
			return
		}
		list, err := s.tickets.ListSilences(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("查询静默失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"silences": list})
	})(w, r)
}

type silenceReq struct {
	RulePattern string `json:"rule_pattern"`
	Team        string `json:"team"`
	LabelKey    string `json:"label_key"`
	LabelValue  string `json:"label_value"`
	Duration    string `json:"duration"` // 1h / 4h / 24h / today
	Reason      string `json:"reason"`
}

// handleCreateSilence POST /api/v1/silences
func (s *Server) handleCreateSilence(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AlertSilence)
			return
		}
		var req silenceReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		ends, err := parseDuration(req.Duration)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		sid, err := s.tickets.CreateSilence(r.Context(), ticket.Silence{
			RulePattern: strings.TrimSpace(req.RulePattern),
			Team:        strings.TrimSpace(req.Team),
			LabelKey:    strings.TrimSpace(req.LabelKey),
			LabelValue:  strings.TrimSpace(req.LabelValue),
			EndsAt:      ends,
			Reason:      strings.TrimSpace(req.Reason),
			CreatedBy:   id.Email,
		})
		if err != nil {
			if errors.Is(err, ticket.ErrSilenceTooBroad) {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if strings.Contains(err.Error(), "结束时间") {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			logx.Ctx(r.Context()).Error("建静默失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "创建失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "alert.silence", "silence", sid,
			map[string]any{"rule_pattern": req.RulePattern, "team": req.Team, "duration": req.Duration, "reason": req.Reason})
		writeJSON(w, http.StatusCreated, map[string]any{"id": sid})
	})(w, r)
}

// handleDeleteSilence DELETE /api/v1/silences/{id} —— 提前解除。
func (s *Server) handleDeleteSilence(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AlertSilence)
			return
		}
		sid := r.PathValue("id")
		if err := s.tickets.DeleteSilence(r.Context(), sid); err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "alert.unsilence", "silence", sid, nil)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}

// parseDuration 把 1h/4h/24h/today 转成结束时间。
func parseDuration(d string) (time.Time, error) {
	now := time.Now()
	switch strings.TrimSpace(d) {
	case "1h":
		return now.Add(time.Hour), nil
	case "4h":
		return now.Add(4 * time.Hour), nil
	case "24h", "today":
		return now.Add(24 * time.Hour), nil
	case "7d":
		return now.Add(7 * 24 * time.Hour), nil
	}
	return time.Time{}, errors.New("duration 只能是 1h/4h/24h/7d")
}
