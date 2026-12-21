package core

// 根因分析的 HTTP 入口。执行在 rcad，这里只有三个短动作：
// 读结果、手动触发（插一行 pending）、采纳。
//
// 权限上刻意分了两级：
//   - 看结论要 ticket:read（值班都能看）
//   - 发起调查 / 采纳要 rca:analyze（会消耗模型额度、会改工单结论）
//
// 只读审计角色能看到历史结论，但不该顺手点一下就把钱花掉。

import (
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
	"github.com/haobinfei/ops-hub/internal/rca"
)

// rcaConfig 从环境变量装配。core 只用到 URL（判断是否启用）与读接口，
// 其余参数是给 rcad 的，这里保持一致以免两边默认值不同。
//
// URL 必须按引擎解析：切换到 multi_agent 后 HOLMES_URL 可能为空，若这里仍只读
// HOLMES_URL，cored 会把 RCA 判成「未启用」，前端入口消失、接口返回 503——
// 而 rcad 那边明明跑得好好的。两边读同一套判据（引擎 → 地址）才不会分叉。
func rcaConfig() rca.Config {
	engine := os.Getenv("RCA_ENGINE")
	if engine != rca.EngineMultiAgent {
		engine = rca.EngineHolmes
	}
	url := os.Getenv("HOLMES_URL")
	// 模型别名与共享密钥同样按引擎解析，理由与 URL 一致：
	// 多 Agent 的模型名走 litellm 全名（如 deepseek/deepseek-chat），
	// 套用 Holmes 的裸别名（deepseek）会让每次调用都报 provider 未找到；
	// 而 AgentToken 必须与 rcad 读同一个变量，否则 cored 调 /v1/verify
	// 时被 401 拒掉，表现为「司命从不回执、自愈永远停在执行中」。
	model := envOr("HOLMES_MODEL", "deepseek")
	var token string
	if engine == rca.EngineMultiAgent {
		url = os.Getenv("AGENT_URL")
		model = envOr("AGENT_MODEL", "")
		token = os.Getenv("AGENT_SHARED_SECRET")
	}
	return rca.Config{
		URL:         url,
		Engine:      engine,
		AgentToken:  token,
		Model:       model,
		Timeout:     durEnv("RCA_TIMEOUT", 180*time.Second),
		MinSeverity: envOr("RCA_MIN_SEVERITY", "S2"),
		MetricsURL:  os.Getenv("VICTORIAMETRICS_URL"),
		LokiURL:     os.Getenv("LOKI_URL"),
		RulesDir:    envOr("ALERT_RULES_DIR", "/etc/alerts"),
		Delay:       durEnv("RCA_DELAY", 90*time.Second),
	}
}

// durEnv 读时长环境变量，非法值退回默认——配置错不该让 core 起不来。
func durEnv(k string, def time.Duration) time.Duration {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		logx.Infof("%s=%q 不是合法时长，用默认 %s", k, v, def)
		return def
	}
	return d
}

func (s *Server) handleListRCA(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		t, ok := s.rcaTicket(w, r, id, authz.TicketRead)
		if !ok {
			return
		}
		findings, err := s.rca.List(r.Context(), t.ID)
		if err != nil {
			logx.Ctx(r.Context()).Errorf("查询根因分析失败 ticket=%s: %v", t.ID, err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":  s.rca.Enabled(),
			"findings": findings,
		})
	})(w, r)
}

func (s *Server) handleTriggerRCA(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		t, ok := s.rcaTicket(w, r, id, authz.RCAnalyze)
		if !ok {
			return
		}
		fid, err := s.rca.Trigger(r.Context(), t.ID, id.Email)
		if err != nil {
			switch {
			case errors.Is(err, rca.ErrDisabled):
				writeErr(w, http.StatusServiceUnavailable, "根因分析服务未配置")
			case errors.Is(err, rca.ErrBusy):
				writeErr(w, http.StatusConflict, "该工单已有调查在进行")
			default:
				logx.Ctx(r.Context()).Errorf("触发根因分析失败 ticket=%s: %v", t.ID, err)
				writeErr(w, http.StatusInternalServerError, "触发失败")
			}
			return
		}
		// 发起调查会消耗模型额度，必须留审计：谁、什么时候、在哪张单上点的
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "rca.trigger", "ticket", t.ID,
			map[string]any{"finding_id": fid})
		writeJSON(w, http.StatusOK, map[string]any{"id": fid})
	})(w, r)
}

func (s *Server) handleAcceptRCA(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		t, ok := s.rcaTicket(w, r, id, authz.RCAnalyze)
		if !ok {
			return
		}
		err := s.rca.Accept(r.Context(), t.ID, r.PathValue("fid"), id.Email, id.DisplayName())
		if err != nil {
			switch {
			case errors.Is(err, rca.ErrNotFound):
				writeErr(w, http.StatusNotFound, "调查记录不存在")
			case errors.Is(err, rca.ErrNoConclusion):
				writeErr(w, http.StatusConflict, "该调查没有可用结论")
			case errors.Is(err, rca.ErrAccepted):
				writeErr(w, http.StatusConflict, "该候选根因已被采纳")
			case errors.Is(err, rca.ErrScopeMismatch):
				// 实例级调查不能在工单页采纳：那会把覆盖整组的结论只写进这一张单
				writeErr(w, http.StatusConflict, "这是一次覆盖整组的实例级调查，请到故障实例上采纳")
			default:
				logx.Ctx(r.Context()).Errorf("采纳根因失败 ticket=%s: %v", t.ID, err)
				writeErr(w, http.StatusInternalServerError, "采纳失败")
			}
			return
		}
		// 采纳会改工单结论字段，审计里要能看到是采纳了哪一次调查
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "rca.accept", "ticket", t.ID,
			map[string]any{"finding_id": r.PathValue("fid")})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// rcaTicket 取工单并按团队判权。返回 false 表示已经写过响应。
func (s *Server) rcaTicket(w http.ResponseWriter, r *http.Request, id *Identity, cap string) (*ticket.Ticket, bool) {
	t, err := s.tickets.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, ticket.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "工单不存在")
		return nil, false
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "查询失败")
		return nil, false
	}
	ok, err := s.authz.CanGroup(r.Context(), id.subject(), cap, t.TeamName)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "判定失败")
		return nil, false
	}
	if !ok {
		writeErr(w, http.StatusForbidden, "无权访问该工单的根因分析")
		return nil, false
	}
	return t, true
}

// ---------------------------------------------------------------
// 实例级根因分析（ADR 0002 Q6 第三条）
//
// 一次调查覆盖整个故障实例下的全部成员工单，所以入口挂在实例上而不是
// 某张工单上。结果仍然落在一行 rca_finding 上（宿主单 + incident_id
// 标记覆盖面，见 0062 迁移头注释），这里的三个 handler 只是换了个
// 校验对象：校验实例存在 + 对实例下任一工单团队有权。
//
// 权限口径与工单入口一致（读 ticket:read、触发/采纳 rca:analyze），
// 不能因为入口在实例上就放宽——实例下挂着多个团队的单，放宽等于
// 让 A 团队的人花 B 团队的模型额度、改 B 团队的结论。
// ---------------------------------------------------------------

// rcaIncident 校验实例存在并按团队判权。返回 false 表示已写过响应。
//
// 团队取自该实例下的**全部**工单（含已关闭）：RCA 结论在工单关闭后
// 仍要可读，只取 open/in_progress 会出现「故障已关、历史结论看不了」。
func (s *Server) rcaIncident(w http.ResponseWriter, r *http.Request, id *Identity, cap string) bool {
	incID := r.PathValue("id")
	var exists bool
	if err := s.db.QueryRow(r.Context(),
		`SELECT EXISTS (SELECT 1 FROM core_incidents WHERE id = $1::uuid)`, incID).Scan(&exists); err != nil {
		writeErr(w, http.StatusBadRequest, "无效的实例 id")
		return false
	}
	if !exists {
		writeErr(w, http.StatusNotFound, "没有这个故障实例")
		return false
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT DISTINCT team_name FROM core_tickets
		WHERE incident_id = $1::uuid`, incID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "查询失败")
		return false
	}
	defer rows.Close()
	var teams []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return false
		}
		teams = append(teams, t)
	}
	if err := rows.Err(); err != nil {
		writeErr(w, http.StatusInternalServerError, "查询失败")
		return false
	}
	allowed := false
	for _, team := range teams {
		ok, err := s.authz.CanGroup(r.Context(), id.subject(), cap, team)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "判定失败")
			return false
		}
		if ok {
			allowed = true
			break
		}
	}
	if !allowed {
		writeErr(w, http.StatusForbidden, "无权访问该实例的根因分析")
		return false
	}
	return true
}

func (s *Server) handleListIncidentRCA(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !s.rcaIncident(w, r, id, authz.TicketRead) {
			return
		}
		findings, err := s.rca.ListByIncident(r.Context(), r.PathValue("id"))
		if err != nil {
			logx.Ctx(r.Context()).Errorf("查询实例根因分析失败 incident=%s: %v", r.PathValue("id"), err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":  s.rca.Enabled(),
			"findings": findings,
		})
	})(w, r)
}

func (s *Server) handleTriggerIncidentRCA(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		incID := r.PathValue("id")
		if !s.rcaIncident(w, r, id, authz.RCAnalyze) {
			return
		}
		fid, err := s.rca.TriggerIncident(r.Context(), incID, id.Email)
		if err != nil {
			switch {
			case errors.Is(err, rca.ErrDisabled):
				writeErr(w, http.StatusServiceUnavailable, "根因分析服务未配置")
			case errors.Is(err, rca.ErrBusy):
				writeErr(w, http.StatusConflict, "该实例已有调查在进行")
			case errors.Is(err, rca.ErrNotFound):
				writeErr(w, http.StatusNotFound, "该实例没有未关闭的工单，无法分析")
			default:
				logx.Ctx(r.Context()).Errorf("触发实例根因分析失败 incident=%s: %v", incID, err)
				writeErr(w, http.StatusInternalServerError, "触发失败")
			}
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "rca.trigger", "incident", incID,
			map[string]any{"finding_id": fid})
		writeJSON(w, http.StatusOK, map[string]any{"id": fid})
	})(w, r)
}

func (s *Server) handleAcceptIncidentRCA(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		incID := r.PathValue("id")
		fid := r.PathValue("fid")
		if !s.rcaIncident(w, r, id, authz.RCAnalyze) {
			return
		}
		err := s.rca.AcceptIncident(r.Context(), incID, fid, id.Email, id.DisplayName())
		if err != nil {
			switch {
			case errors.Is(err, rca.ErrNotFound):
				writeErr(w, http.StatusNotFound, "调查记录不存在")
			case errors.Is(err, rca.ErrNoConclusion):
				writeErr(w, http.StatusConflict, "该调查没有可用结论")
			case errors.Is(err, rca.ErrAccepted):
				writeErr(w, http.StatusConflict, "该候选根因已被采纳")
			case errors.Is(err, rca.ErrScopeMismatch):
				writeErr(w, http.StatusConflict, "这是一次工单级调查，请到对应工单上采纳")
			default:
				logx.Ctx(r.Context()).Errorf("采纳实例根因失败 incident=%s: %v", incID, err)
				writeErr(w, http.StatusInternalServerError, "采纳失败")
			}
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "rca.accept", "incident", incID,
			map[string]any{"finding_id": fid})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}
