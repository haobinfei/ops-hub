package rca

// shadow.go —— 影子引擎（holmes | multi_agent 双向）的实现。
//
// 影子模式 = 正式结论仍由正式引擎产出并照常走采纳/通知/自愈链路，同时把
// 同一份事实包发给另一个引擎再算一遍，结果单独落 rca_shadow_finding，
// 只用于对照验证（前端在正式结论下挂一块只读的影子结论）。
// 过渡期方向：正式 multi_agent + 影子 holmes；旧方向（正式 holmes + 影子
// multi_agent）保留可用，由 New() 的「影子 ≠ 正式」规则统一约束。
//
// 三条不可让步的约束：
//  1. 影子不写 rca_finding：正式分析、verdict、自愈提案、生命周期状态一个
//     字节都不碰；影子失败/超时/服务没起都不影响正式调查的结局；
//  2. 影子在独立 goroutine + 独立 context 里跑（run() 里 go s.runShadow），
//     不占正式调查的时间预算；
//  3. 影子结论的「自愈提案」只存在影子表里，不进 rca_finding.remediation，
//     因而不会出现在审批卡片、不会被 sweep 推进、也不会触发通知。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// ShadowFinding 影子引擎对同一次调查的并行结论（rca_shadow_finding 一行）。
type ShadowFinding struct {
	ID          string           `json:"id"`
	FindingID   string           `json:"finding_id"`
	Engine      string           `json:"engine"`
	Status      string           `json:"status"` // running | done | failed
	Model       string           `json:"model"`
	Analysis    string           `json:"analysis"`
	Brief       string           `json:"summary"`
	Verdict     string           `json:"verdict"`
	Evidence    []map[string]any `json:"evidence"`
	Remediation *RemediationPlan `json:"remediation,omitempty"`
	AgentTrace  *AgentTrace      `json:"agent_trace,omitempty"`
	Error       string           `json:"error"`
	DurationMs  int              `json:"duration_ms"`
	StartedAt   time.Time        `json:"started_at"`
	FinishedAt  *time.Time       `json:"finished_at,omitempty"`
}

// ShadowEnabled 影子模式是否生效。New() 已把不合法/无意义的组合归一化成
// ShadowEngine=""，这里再判一次 URL 是为了让测试里直接构造的 Service 也安全。
func (s *Service) ShadowEnabled() bool {
	return s != nil && s.cfg.ShadowEngine != "" && s.cfg.ShadowURL != ""
}

// runShadow 执行一次影子调查并落库。全程不返回错误（失败写进影子记录 + 日志）。
//
// 在独立 goroutine 里跑：不要在这里 panic，也不要依赖调用方 ctx（正式调查
// 跑完返回时 ctx 可能已取消，影子还在等模型）。
func (s *Service) runShadow(findingID, ticketID, incidentID, ask string, meta map[string]any) {
	started := time.Now()
	engine := s.cfg.ShadowEngine
	if engine == "" {
		engine = EngineMultiAgent
	}
	// 先占一行 running：页面能看到「影子调查中」，重跑同一 finding 时覆盖旧结论。
	if _, err := s.db.Exec(context.Background(), `
		INSERT INTO rca_shadow_finding (finding_id, engine, status, model, started_at)
		VALUES ($1, $2, 'running', $3, now())
		ON CONFLICT (finding_id, engine) DO UPDATE
		SET status = 'running', model = EXCLUDED.model, analysis = '', verdict = '',
		    evidence = '[]'::jsonb, remediation = NULL, agent_trace = NULL,
		    error = '', duration_ms = 0, started_at = now(), finished_at = NULL`,
		findingID, engine, s.cfg.ShadowModel); err != nil {
		// 最常见的失败是 0064 迁移还没跑（rcad 的 waitForSchema 会先拦住进程，
		// 所以正常部署不会到这里）。记一条 warn 即可，绝不影响正式调查。
		logx.Warnf("影子调查占位失败 finding=%s: %v", findingID, err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Timeout+30*time.Second)
	defer cancel()

	fail := func(msg string) {
		_, _ = s.db.Exec(context.Background(), `
			UPDATE rca_shadow_finding
			SET status = 'failed', error = $3, duration_ms = $4, finished_at = now()
			WHERE finding_id = $1 AND engine = $2`,
			findingID, engine, truncate(msg, 500), time.Since(started).Milliseconds())
		logx.Warnf("影子调查失败 finding=%s incident=%s: %s", findingID, incidentID, msg)
	}

	var out *agentOutcome
	var err error
	if engine == EngineHolmes {
		// Holmes 影子：同一份事实包走 /api/chat，只取结论/verdict/工具调用；
		// 无自愈提案（Holmes 没有），也不产出 agent_trace。
		// 与正式 Holmes 路径同样处理 DSML 方言（实测影子直接调 71~72 次工具后
		// 返回工具调用方言，不救的话反向影子永远 failed）：步数耗尽带历史收口，
		// 未消耗工具预算则重试一次。收口/重试必须发往影子地址、用影子模型。
		askOnce := func() (*holmesResp, error) {
			return s.callHolmesWithEndpoint(ctx, s.cfg.ShadowURL, holmesAsk{
				Ask:                    ask,
				Model:                  s.cfg.ShadowModel,
				AdditionalSystemPrompt: systemPrompt,
				Meta:                   meta,
				ResponseFormat:         map[string]any{"type": "json_object"},
			})
		}
		var res *holmesResp
		res, err = askOnce()
		if err != nil && errors.Is(err, errToolMarkup) {
			if res != nil && res.toolCallCount() > 0 && len(res.ConversationHistory) > 0 {
				res, err = s.callHolmesClosureAt(ctx, s.cfg.ShadowURL, s.cfg.ShadowModel,
					res.ConversationHistory, systemPrompt, closureAsk)
				if err != nil && errors.Is(err, errToolMarkup) {
					err = fmt.Errorf("影子收口请求仍返回工具调用方言：%w", err)
				}
			} else {
				res, err = askOnce()
				if err != nil && errors.Is(err, errToolMarkup) {
					err = fmt.Errorf("影子重试一次后仍然失败：%w", err)
				}
			}
		}
		if err != nil {
			fail(err.Error())
			return
		}
		out = &agentOutcome{Analysis: res.Analysis, Verdict: res.Verdict, Evidence: res.ToolCalls}
	} else {
		out, err = s.callAgentAt(ctx, s.cfg.ShadowURL, s.cfg.ShadowToken, s.cfg.ShadowModel,
			findingID, ticketID, ask, meta)
		if err != nil {
			fail(err.Error())
			return
		}
	}

	evidence := out.Evidence
	if evidence == nil {
		evidence = []map[string]any{}
	}
	evidenceJSON, _ := json.Marshal(evidence)
	var remediationJSON []byte
	if out.Remediation != nil {
		remediationJSON, _ = json.Marshal(out.Remediation)
	}
	var traceJSON []byte
	if engine != EngineHolmes {
		traceJSON, _ = json.Marshal(out.Trace)
	}

	dur := time.Since(started).Milliseconds()
	if _, err := s.db.Exec(context.Background(), `
		UPDATE rca_shadow_finding
		SET status = 'done', analysis = $3, verdict = $4, evidence = $5,
		    remediation = $6, agent_trace = $7, duration_ms = $8, finished_at = now()
		WHERE finding_id = $1 AND engine = $2`,
		findingID, engine, out.Analysis, out.Verdict, evidenceJSON,
		remediationJSON, traceJSON, dur); err != nil {
		logx.Warnf("影子调查落库失败 finding=%s: %v", findingID, err)
		return
	}
	logx.Infof("影子调查完成 finding=%s incident=%s engine=%s 耗时=%dms verdict=%s",
		findingID, incidentID, engine, dur, out.Verdict)
}

// attachShadows 给列表里的每条正式结论挂上影子结论（没有就不挂）。
//
// 影子是附加展示信息：查询失败只记日志、不返回错误 —— 否则影子表本身的问题
// 会把正式 RCA 列表接口打成 500，那就变成「影子影响了正式」。
func (s *Service) attachShadows(ctx context.Context, findings []Finding) {
	if len(findings) == 0 {
		return
	}
	ids := make([]string, 0, len(findings))
	for _, f := range findings {
		ids = append(ids, f.ID)
	}
	rows, err := s.db.Query(ctx, `
		SELECT id::text, finding_id::text, engine, status, model, analysis, verdict,
		       evidence, remediation, agent_trace, error, duration_ms, started_at, finished_at
		FROM rca_shadow_finding
		WHERE finding_id::text = ANY($1)
		ORDER BY started_at DESC`, ids)
	if err != nil {
		logx.Error("查询影子结论失败", "err", err)
		return
	}
	defer rows.Close()

	byFinding := make(map[string]*ShadowFinding, len(findings))
	for rows.Next() {
		var sf ShadowFinding
		var evidence, remediation, trace []byte
		if err := rows.Scan(&sf.ID, &sf.FindingID, &sf.Engine, &sf.Status, &sf.Model,
			&sf.Analysis, &sf.Verdict, &evidence, &remediation, &trace,
			&sf.Error, &sf.DurationMs, &sf.StartedAt, &sf.FinishedAt); err != nil {
			logx.Error("读取影子结论失败", "err", err)
			return
		}
		if len(evidence) > 0 && string(evidence) != "null" {
			_ = json.Unmarshal(evidence, &sf.Evidence)
		}
		if sf.Evidence == nil {
			sf.Evidence = []map[string]any{}
		}
		if len(remediation) > 0 && string(remediation) != "null" {
			var plan RemediationPlan
			if e := json.Unmarshal(remediation, &plan); e == nil {
				sf.Remediation = &plan
			}
		}
		if len(trace) > 0 && string(trace) != "null" {
			var tr AgentTrace
			if e := json.Unmarshal(trace, &tr); e == nil {
				sf.AgentTrace = &tr
			}
		}
		sf.Brief = condenseAnalysis(sf.Analysis, summaryChars)
		// 一条 finding 目前只有一个影子引擎；将来多引擎时保留最新的一条（ORDER BY 已按时间倒序）。
		if _, exists := byFinding[sf.FindingID]; !exists {
			cp := sf
			byFinding[sf.FindingID] = &cp
		}
	}
	if err := rows.Err(); err != nil {
		logx.Error("遍历影子结论失败", "err", err)
		return
	}
	for i := range findings {
		if sf, ok := byFinding[findings[i].ID]; ok {
			findings[i].Shadow = sf
		}
	}
}
