package core

// 告警规则列表。
//
// 规则是 alertd 的输入，来自 gitops 的 ConfigMap（alertd-rules）。
// 这里把同一份 ConfigMap 也挂进 core 只读解析 —— 不走 alertd 的 HTTP：
// alertd 重启时页面照样能看规则，少一个依赖。
// 解析用 alertengine.LoadRules，格式校验与 alertd 完全一致。

import (
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/haobinfei/ops-hub/internal/alertengine"
	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

type RuleView struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Severity   string `json:"severity"`
	TeamName   string `json:"team"`
	Datasource string `json:"datasource"`
	Expr       string `json:"expr"`
	ForSec     int    `json:"for_sec"`
	Enabled    bool   `json:"enabled"`
	Summary    string `json:"summary"`
}

type rulesCache struct {
	mu    sync.Mutex
	at    time.Time
	rules []RuleView
	err   string
}

func (s *Server) loadRules() ([]RuleView, string) {
	s.rCache.mu.Lock()
	defer s.rCache.mu.Unlock()
	if s.rCache.rules != nil && time.Since(s.rCache.at) < 60*time.Second {
		return s.rCache.rules, s.rCache.err
	}

	dir := os.Getenv("ALERT_RULES_DIR")
	if dir == "" {
		dir = "/etc/alerts"
	}
	rr, err := alertengine.LoadRules(dir)
	if err != nil {
		logx.Errorf("读取告警规则失败（%s）: %v", dir, err)
		s.rCache.err = err.Error()
		// 读失败保留上一份，不让页面突然空掉
		if s.rCache.rules != nil {
			s.rCache.at = time.Now()
			return s.rCache.rules, s.rCache.err
		}
		return nil, s.rCache.err
	}

	out := make([]RuleView, 0, len(rr))
	for _, r := range rr {
		out = append(out, RuleView{
			ID: r.ID, Name: r.Name, Severity: r.Severity, TeamName: r.TeamName,
			Datasource: r.Datasource, Expr: r.Expr,
			ForSec:  int(r.For.Seconds()),
			Enabled: r.Enabled,
			Summary: r.Annotations["summary"],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TeamName != out[j].TeamName {
			return out[i].TeamName < out[j].TeamName
		}
		return out[i].Name < out[j].Name
	})
	s.rCache.rules = out
	s.rCache.err = ""
	s.rCache.at = time.Now()
	return out, ""
}

func (s *Server) handleAlertRules(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		rules, errMsg := s.loadRules()
		resp := map[string]any{"rules": rules, "total": len(rules)}
		if errMsg != "" {
			resp["error"] = errMsg
		}
		writeJSON(w, http.StatusOK, resp)
	})(w, r)
}
