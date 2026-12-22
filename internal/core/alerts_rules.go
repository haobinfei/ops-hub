package core

// 告警规则列表（GET /api/v1/alerts/rules）。
//
// ADR 0003：规则唯一真相源是数据库里的生效版本。这里直接读 alert_rule_releases
// 的 active_version 对应快照，不再挂目录、不再读 ALERT_RULES_DIR。

import (
	"net/http"
	"sort"

	"github.com/haobinfei/ops-hub/internal/core/authz"
)

type RuleView struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Severity   string            `json:"severity"`
	TeamName   string            `json:"team"`
	Datasource string            `json:"datasource"`
	Expr       string            `json:"expr"`
	ForSec     int               `json:"for_sec"`
	RecoverSec int               `json:"recover_sec"`
	Enabled    bool              `json:"enabled"`
	Summary    string            `json:"summary"`
	Notify     string            `json:"notify"`
	Scope      string            `json:"scope,omitempty"`
	Signal     string            `json:"signal,omitempty"`
	Runbook    string            `json:"runbook,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
}

func (s *Server) handleAlertRules(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		snap, version, err := s.rules.LoadActive(r.Context())
		if err != nil {
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "读取规则失败")
			return
		}
		out := make([]RuleView, 0, len(snap.Rules))
		for _, rr := range snap.Rules {
			out = append(out, RuleView{
				ID: rr.ID, Name: rr.Name, Severity: rr.Severity, TeamName: rr.Team,
				Datasource: rr.Datasource, Expr: rr.Expr,
				ForSec: rr.ForSeconds, RecoverSec: rr.RecoverSeconds,
				Enabled: rr.Enabled, Summary: rr.Annotations["summary"],
				Notify: rr.Notify, Scope: rr.Scope, Signal: rr.Signal,
				Runbook: rr.Runbook, Labels: rr.Labels,
			})
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].TeamName != out[j].TeamName {
				return out[i].TeamName < out[j].TeamName
			}
			return out[i].Name < out[j].Name
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"rules": out, "total": len(out), "version": version,
		})
	})(w, r)
}
