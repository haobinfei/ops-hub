package core

// 规则中心 HTTP 接口（ADR 0003）。
//
// 读：alert:read；写：alert:write（按 team 边界拦截，全局权限例外）。
// 发布校验只在 alertengine.ValidateRules 一处；这里只做判权、状态码翻译与审计。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/alertengine"
	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/rules"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

func (s *Server) registerRuleRoutes() {
	s.mux.HandleFunc("GET /api/v1/rules", s.requireRuleRead(s.handleListRules))
	s.mux.HandleFunc("GET /api/v1/rules/graph", s.requireRuleRead(s.handleRuleGraph))
	s.mux.HandleFunc("GET /api/v1/rules/gaps", s.requireRuleRead(s.handleRuleGaps))
	s.mux.HandleFunc("GET /api/v1/rules/versions", s.requireRuleRead(s.handleRuleVersions))
	s.mux.HandleFunc("GET /api/v1/rules/versions/{version}", s.requireRuleRead(s.handleRuleVersion))
	s.mux.HandleFunc("GET /api/v1/rules/versions/{version}/export", s.requireRuleRead(s.handleRuleExport))
	s.mux.HandleFunc("POST /api/v1/rules/try", s.requireRuleWrite(s.handleRuleTry))
	s.mux.HandleFunc("POST /api/v1/rules/publish", s.requireRuleWrite(s.handleRulePublish))
	s.mux.HandleFunc("POST /api/v1/rules/rollback", s.requireRuleWrite(s.handleRuleRollback))
	s.mux.HandleFunc("GET /api/v1/rules/{id}", s.requireRuleRead(s.handleRuleDetail))
	s.mux.HandleFunc("POST /api/v1/rules/{id}/checkout", s.requireRuleWrite(s.handleRuleCheckout))
	s.mux.HandleFunc("POST /api/v1/rules/{id}/release", s.requireRuleWrite(s.handleRuleRelease))
	s.mux.HandleFunc("POST /api/v1/rules/{id}/draft", s.requireRuleWrite(s.handleSaveDraft))
	s.mux.HandleFunc("DELETE /api/v1/rules/{id}/draft", s.requireRuleWrite(s.handleDiscardDraft))
}

func actorOf(id *Identity) string {
	if strings.TrimSpace(id.Email) != "" {
		return strings.TrimSpace(id.Email)
	}
	return id.ID
}

func (s *Server) requireRuleRead(next func(http.ResponseWriter, *http.Request, *Identity)) http.HandlerFunc {
	return s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		next(w, r, id)
	})
}

func (s *Server) requireRuleWrite(next func(http.ResponseWriter, *http.Request, *Identity)) http.HandlerFunc {
	return s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertWrite) && len(id.Scopes) == 0 {
			writeErr(w, http.StatusForbidden, "需要 alert:write")
			return
		}
		next(w, r, id)
	})
}

// canEditRule 按 team 边界判权：全局 alert:write 放行，否则该规则所属团队需有 alert:write。
func (s *Server) canEditRule(ctx context.Context, id *Identity, ruleID string) (bool, string, error) {
	detail, err := s.rules.Detail(ctx, ruleID, actorOf(id))
	if err != nil {
		return false, "", err
	}
	team := detail.Rule.Team
	if id.Can(authz.AlertWrite) {
		return true, team, nil
	}
	ok, err := s.authz.CanGroup(ctx, id.subject(), authz.AlertWrite, team)
	return ok, team, err
}

func (s *Server) handleListRules(w http.ResponseWriter, r *http.Request, id *Identity) {
	items, version, err := s.rules.List(r.Context(), actorOf(id))
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询规则失败")
		return
	}
	snap, _, _ := s.rules.LoadActive(r.Context())
	q := r.URL.Query()
	teamF, notifyF, dsF, nextF := q.Get("team"), q.Get("notify"), q.Get("datasource"), q.Get("has_downstream")
	filtered := make([]rules.RuleListItem, 0, len(items))
	for _, it := range items {
		if teamF != "" && it.Team != teamF {
			continue
		}
		if notifyF != "" && it.Notify != notifyF {
			continue
		}
		if dsF != "" && it.Datasource != dsF {
			continue
		}
		if nextF != "" {
			has := false
			for _, e := range snap.Edges {
				if e.Kind == alertengine.EdgeCauses && e.From == it.ID {
					has = true
					break
				}
			}
			if (nextF == "true" || nextF == "1") != has {
				continue
			}
		}
		filtered = append(filtered, it)
	}
	teams := map[string]bool{}
	for _, it := range items {
		teams[it.Team] = true
	}
	teamList := make([]string, 0, len(teams))
	for t := range teams {
		teamList = append(teamList, t)
	}
	sort.Strings(teamList)
	writeJSON(w, http.StatusOK, map[string]any{
		"version": version,
		"rules":   filtered,
		"total":   len(filtered),
		"edges":   snap.Edges,
		"teams":   teamList,
	})
}

func (s *Server) handleRuleDetail(w http.ResponseWriter, r *http.Request, id *Identity) {
	ruleID := r.PathValue("id")
	d, err := s.rules.Detail(r.Context(), ruleID, actorOf(id))
	if errors.Is(err, rules.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询规则失败")
		return
	}
	canEdit := id.Can(authz.AlertWrite)
	if !canEdit {
		canEdit, _ = s.authz.CanGroup(r.Context(), id.subject(), authz.AlertWrite, d.Rule.Team)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rule": d.Rule, "draft": d.Draft, "lock": d.Lock,
		"out_edges": d.OutEdges, "in_edges": d.InEdges,
		"version": d.Version, "can_edit": canEdit,
	})
}

func (s *Server) handleRuleCheckout(w http.ResponseWriter, r *http.Request, id *Identity) {
	ruleID := r.PathValue("id")
	ok, _, err := s.canEditRule(r.Context(), id, ruleID)
	if errors.Is(err, rules.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "判定权限失败")
		return
	}
	if !ok {
		writeErr(w, http.StatusForbidden, "没有该规则所属团队的 alert:write")
		return
	}
	lock, err := s.rules.Checkout(r.Context(), ruleID, actorOf(id), id.Email, id.DisplayName())
	if errors.Is(err, rules.ErrLockedByOther) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "规则正被他人编辑", "lock": lock})
		return
	}
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "检出失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lock": lock})
}

func (s *Server) handleRuleRelease(w http.ResponseWriter, r *http.Request, id *Identity) {
	ruleID := r.PathValue("id")
	ok, _, err := s.canEditRule(r.Context(), id, ruleID)
	if errors.Is(err, rules.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if err != nil || !ok {
		writeErr(w, http.StatusForbidden, "无权操作该规则")
		return
	}
	err = s.rules.ReleaseLock(r.Context(), ruleID, actorOf(id))
	if errors.Is(err, rules.ErrLockedByOther) {
		writeErr(w, http.StatusConflict, "锁不在你手上")
		return
	}
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "释放检出失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSaveDraft(w http.ResponseWriter, r *http.Request, id *Identity) {
	ruleID := r.PathValue("id")
	var body struct {
		BaseRev int                    `json:"base_rev"`
		Rule    rules.RuleJSON         `json:"rule"`
		Edges   []alertengine.RuleEdge `json:"edges"`
		Deleted bool                   `json:"deleted"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不合法")
		return
	}
	body.Rule.ID = ruleID
	ok, team, err := s.canEditRule(r.Context(), id, ruleID)
	if errors.Is(err, rules.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "判定权限失败")
		return
	}
	if !ok {
		writeErr(w, http.StatusForbidden, "没有该规则所属团队的 alert:write")
		return
	}
	// 不允许把规则改到别人团队（除非全局写权限）
	if strings.TrimSpace(body.Rule.Team) != "" && body.Rule.Team != team && !id.Can(authz.AlertWrite) {
		writeErr(w, http.StatusForbidden, "不能把规则改到其他团队")
		return
	}
	for _, e := range body.Edges {
		if e.From != "" && e.From != ruleID {
			writeErr(w, http.StatusBadRequest, "只能编辑本规则的出边")
			return
		}
	}
	d, err := s.rules.SaveDraft(r.Context(), actorOf(id), id.ID, ruleID, body.BaseRev, body.Rule, body.Edges, body.Deleted)
	if err != nil {
		var cf *rules.ConflictError
		var ve *rules.ValidationError
		switch {
		case errors.As(err, &cf):
			writeErr(w, http.StatusConflict, cf.Error())
		case errors.As(err, &ve):
			writeErr(w, http.StatusBadRequest, ve.Error())
		case errors.Is(err, rules.ErrNotCheckedOut):
			writeErr(w, http.StatusConflict, "请先检出该规则再保存")
		case errors.Is(err, rules.ErrLockedByOther):
			writeErr(w, http.StatusConflict, "规则正被他人编辑")
		case errors.Is(err, rules.ErrLockExpired):
			writeErr(w, http.StatusConflict, "检出已过期，请重新检出")
		default:
			logx.Ctx(r.Context()).Error("保存规则草稿失败", "rule", ruleID, "err", err)
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "保存草稿失败")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"draft": d})
}

func (s *Server) handleDiscardDraft(w http.ResponseWriter, r *http.Request, id *Identity) {
	ruleID := r.PathValue("id")
	ok, _, err := s.canEditRule(r.Context(), id, ruleID)
	if errors.Is(err, rules.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "规则不存在")
		return
	}
	if err != nil || !ok {
		writeErr(w, http.StatusForbidden, "无权操作该规则")
		return
	}
	err = s.rules.DiscardDraft(r.Context(), actorOf(id), id.ID, ruleID)
	if errors.Is(err, rules.ErrLockedByOther) {
		writeErr(w, http.StatusConflict, "规则正被他人检出，无法丢弃草稿")
		return
	}
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "丢弃草稿失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRulePublish(w http.ResponseWriter, r *http.Request, id *Identity) {
	var body struct {
		Note string `json:"note"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不合法")
		return
	}
	// team 边界：非全局写权限只能发布自己团队有草稿的规则
	if !id.Can(authz.AlertWrite) {
		items, _, err := s.rules.List(r.Context(), actorOf(id))
		if err != nil {
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询草稿失败")
			return
		}
		for _, it := range items {
			if it.Draft == nil {
				continue
			}
			ok, err := s.authz.CanGroup(r.Context(), id.subject(), authz.AlertWrite, it.Team)
			if err != nil || !ok {
				writeErr(w, http.StatusForbidden, "没有团队 "+it.Team+" 的 alert:write")
				return
			}
		}
	}
	v, warnings, err := s.rules.Publish(r.Context(), actorOf(id), id.ID, strings.TrimSpace(body.Note))
	if err != nil {
		var cf *rules.ConflictError
		var ve *rules.ValidationError
		switch {
		case errors.As(err, &cf):
			writeErr(w, http.StatusConflict, cf.Error())
		case errors.As(err, &ve):
			writeErr(w, http.StatusBadRequest, ve.Error())
		case errors.Is(err, rules.ErrNoDrafts):
			writeErr(w, http.StatusBadRequest, "没有待发布的草稿")
		default:
			logx.Ctx(r.Context()).Error("发布规则版本失败", "err", err)
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "发布失败")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": v, "warnings": warnings})
}

func (s *Server) handleRuleRollback(w http.ResponseWriter, r *http.Request, id *Identity) {
	var body struct {
		Version int    `json:"version"`
		Note    string `json:"note"`
	}
	if err := readJSON(r, &body); err != nil || body.Version <= 0 {
		writeErr(w, http.StatusBadRequest, "需要目标版本号 version")
		return
	}
	if !id.Can(authz.AlertWrite) {
		writeErr(w, http.StatusForbidden, "回滚需要全局 alert:write")
		return
	}
	v, warnings, err := s.rules.Rollback(r.Context(), actorOf(id), id.ID, body.Version, body.Note)
	if err != nil {
		var ve *rules.ValidationError
		switch {
		case errors.Is(err, rules.ErrVersionMissing):
			writeErr(w, http.StatusNotFound, "版本不存在")
		case errors.As(err, &ve):
			writeErr(w, http.StatusBadRequest, ve.Error())
		default:
			logx.Ctx(r.Context()).Error("回滚规则版本失败", "err", err)
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "回滚失败")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": v, "warnings": warnings})
}

func (s *Server) handleRuleGraph(w http.ResponseWriter, r *http.Request, _ *Identity) {
	g, err := s.rules.Graph(r.Context())
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询因果图失败")
		return
	}
	writeJSON(w, http.StatusOK, g)
}

func (s *Server) handleRuleGaps(w http.ResponseWriter, r *http.Request, _ *Identity) {
	g, err := s.rules.Gaps(r.Context())
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询覆盖缺口失败")
		return
	}
	writeJSON(w, http.StatusOK, g)
}

func (s *Server) handleRuleVersions(w http.ResponseWriter, r *http.Request, _ *Identity) {
	list, err := s.rules.History(r.Context())
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询版本历史失败")
		return
	}
	v, _ := s.rules.ActiveVersion(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"active_version": v, "releases": list})
}

func (s *Server) handleRuleVersion(w http.ResponseWriter, r *http.Request, _ *Identity) {
	v, err := strconv.Atoi(r.PathValue("version"))
	if err != nil || v <= 0 {
		writeErr(w, http.StatusBadRequest, "版本号非法")
		return
	}
	snap, err := s.rules.LoadRelease(r.Context(), v)
	if errors.Is(err, rules.ErrVersionMissing) {
		writeErr(w, http.StatusNotFound, "版本不存在")
		return
	}
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "读取版本失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": v, "snapshot": snap})
}

func (s *Server) handleRuleExport(w http.ResponseWriter, r *http.Request, _ *Identity) {
	v, err := strconv.Atoi(r.PathValue("version"))
	if err != nil || v <= 0 {
		writeErr(w, http.StatusBadRequest, "版本号非法")
		return
	}
	raw, err := s.rules.ExportYAML(r.Context(), v)
	if errors.Is(err, rules.ErrVersionMissing) {
		writeErr(w, http.StatusNotFound, "版本不存在")
		return
	}
	if err != nil {
		writeErrCtx(r.Context(), w, http.StatusInternalServerError, "导出失败")
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="alert-rules-v%d.yaml"`, v))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// handleRuleTry 试跑：用 expr 打真实数据源，返回命中 series 与当前值。
func (s *Server) handleRuleTry(w http.ResponseWriter, r *http.Request, id *Identity) {
	var body struct {
		Expr       string `json:"expr"`
		Datasource string `json:"datasource"`
	}
	if err := readJSON(r, &body); err != nil || strings.TrimSpace(body.Expr) == "" {
		writeErr(w, http.StatusBadRequest, "expr 不能为空")
		return
	}
	ds := strings.TrimSpace(body.Datasource)
	if ds == "" {
		ds = "vm"
	}
	actor := actorOf(id)
	_ = s.audit.Record(r.Context(), actor, id.ID, "alert_rule.try_run", "alert_rule", "", map[string]any{
		"expr": body.Expr, "datasource": ds,
	})
	if ds == "loki" {
		writeJSON(w, http.StatusOK, map[string]any{
			"datasource": ds, "series": []any{}, "count": 0,
			"message": "core 未配置 Loki 试跑客户端，请到告警引擎侧验证 LogQL",
		})
		return
	}
	if !s.vm.ok() {
		writeErr(w, http.StatusServiceUnavailable, "未配置 VICTORIAMETRICS_URL，无法试跑")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	samples, err := s.vm.query(ctx, body.Expr)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			writeJSON(w, http.StatusOK, map[string]any{
				"datasource": ds, "series": []any{}, "count": 0,
				"message": "试跑超时（10s），表达式可能过重或数据源无响应",
			})
			return
		}
		writeErr(w, http.StatusBadGateway, "查询数据源失败："+err.Error())
		return
	}
	series := make([]map[string]any, 0, len(samples))
	for _, smp := range samples {
		series = append(series, map[string]any{"labels": smp.Metric, "value": smp.Value})
	}
	msg := fmt.Sprintf("命中 %d 条 series", len(series))
	if len(series) == 0 {
		msg = "未命中任何 series（表达式可能写错，或该数据源当前无匹配数据）"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"datasource": ds, "series": series, "count": len(series), "message": msg,
	})
}
