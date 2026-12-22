package rca

// agent_client.go 负责与独立 Python 多 Agent 服务（ops-rca-agent）通信。
//
// 设计约束：
// 1. 输出直接复用现有的 structuredAnalysis / renderStructuredAnalysis / EvidenceRows，
//    保证前端工单页、采纳写 root_cause、历史结论分类（conclusion.go）零改动兼容；
// 2. 额外透传 RemediationPlan（神农自愈提案）与 AgentTrace（诸神调用轨迹），
//    供后续接通工单自愈审批卡片。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// agentInvestigateReq 发往 Python 多 Agent 服务 POST /v1/investigate 的请求体。
type agentInvestigateReq struct {
	RequestID      string         `json:"request_id"`
	TicketID       string         `json:"ticket_id"`
	Model          string         `json:"model,omitempty"`
	TimeoutSeconds int            `json:"timeout_seconds"`
	Ask            string         `json:"ask"`
	SystemPrompt   string         `json:"system_prompt,omitempty"`
	Meta           map[string]any `json:"meta,omitempty"`
}

// agentVerifyReq 发往 POST /v1/verify 的请求体（司命验收）。
type agentVerifyReq struct {
	RequestID       string              `json:"request_id"`
	TicketID        string              `json:"ticket_id"`
	FindingID       string              `json:"finding_id"`
	ExecutedActions []RemediationAction `json:"executed_actions"`
	OriginalAsk     string              `json:"original_ask"`
	// WaitSeconds 让服务端等一会儿再查指标。自愈动作刚下发时指标还没反映过来，
	// 立刻验收等于给司命看的是「动作前」的状态，它必然判未恢复 → 触发一次
	// 没必要的回滚。等待放在服务端做（不是本地 sleep）：那次等待期间 Go 侧
	// 不占连接池也不占用 sweep 轮次。
	WaitSeconds int `json:"wait_seconds"`
}

// VerifyRequest 一次自愈后验收的输入（对应 Python 端的 VerifyRequest）。
type VerifyRequest struct {
	RequestID       string              `json:"request_id"`
	TicketID        string              `json:"ticket_id"`
	FindingID       string              `json:"finding_id"`
	ExecutedActions []RemediationAction `json:"executed_actions"`
	// OriginalAsk 是当初那次调查的事实包。司命要在它之上判断「恢复没有」，
	// 所以必须原样带上 —— 只给动作列表的话，它无从知道原来坏的是什么。
	OriginalAsk string `json:"original_ask"`
	WaitSeconds int    `json:"-"`
}

// VerifyResponse 司命的验收回执。
//
// Decision 的三个取值直接对应三种后续动作，**不要**在调用方再发明一套判断：
//
//	close_ticket  指标回来了 → 可以收口（Go 侧写根因+处理过程并置 resolved）
//	rollback      没回来 → 按提案里的 rollback 说明处理（回滚本身仍要再走审批）
//	escalate_s1   没回来且判断压不住 → 提级到 S1 并叫人
type VerifyResponse struct {
	Recovered bool             `json:"recovered"`
	Decision  string           `json:"decision"`
	Summary   string           `json:"summary"`
	Evidence  []map[string]any `json:"evidence,omitempty"`
}

// defaultVerifyWait 司命默认等多久再查指标。
//
// 60 秒是个折中：太短则指标还没反映自愈动作的结果（司命必然判未恢复，
// 触发一次没必要的回滚）；太长则故障的真实恢复被白白延后。
// 与服务端 VerifyRequest.wait_seconds 的默认值保持一致 —— 两边不一致时
// Go 传过去的数说了算，但默认值分叉会让「本地不起服务端也能读懂的契约文档」失效。
const defaultVerifyWait = 60

// Verify 调司命（POST /v1/verify）做自愈后验收。
//
// 只在多 Agent 引擎下可用：Holmes 引擎没有验收能力，也没有自愈提案可验。
// 这种「能力不存在」与「服务调用失败」必须分开返回两个错误 ——
// 前者是配置事实（不该重试），后者是暂时故障（该重试）。
func (s *Service) Verify(ctx context.Context, req VerifyRequest) (*VerifyResponse, error) {
	if s.cfg.Engine != EngineMultiAgent {
		return nil, ErrVerifyUnsupported
	}
	if !s.Enabled() {
		return nil, ErrDisabled
	}
	if len(req.ExecutedActions) == 0 {
		// 一个动作都没执行却要验收，说明上游的「已批准动作子集」是空的。
		// 这不该走到模型面前 —— 它只会基于 prompt 里的原故障背景编一个结论出来。
		return nil, ErrVerifyNoActions
	}

	wait := req.WaitSeconds
	if wait <= 0 {
		wait = defaultVerifyWait
	}
	payload, err := json.Marshal(agentVerifyReq{
		RequestID:       req.RequestID,
		TicketID:        req.TicketID,
		FindingID:       req.FindingID,
		ExecutedActions: req.ExecutedActions,
		OriginalAsk:     req.OriginalAsk,
		WaitSeconds:     wait,
	})
	if err != nil {
		return nil, err
	}

	// 超时按「服务端自身等待 + 模型调用」算，且**不能**沿用 s.client 的全局
	// Timeout：那个客户端是给调查用的（cfg.Timeout），而司命光等待就 60 秒。
	// 客户端早于服务端放弃的话，司命还在 sleep，我们这边已经判失败转 rollback ——
	// 一个本来会恢复的故障被我们自己的超时改写成「需要回滚」。
	// 所以这里复用 transport、但按请求给 deadline。
	vctx, cancel := context.WithTimeout(ctx, time.Duration(wait)*time.Second+s.cfg.Timeout)
	defer cancel()

	url := strings.TrimRight(s.cfg.URL, "/") + "/v1/verify"
	r, err := http.NewRequestWithContext(vctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	if s.cfg.AgentToken != "" {
		r.Header.Set("X-Agent-Token", s.cfg.AgentToken)
	}

	vc := &http.Client{Transport: s.client.Transport}
	resp, err := vc.Do(r)
	if err != nil {
		return nil, fmt.Errorf("调用自愈验收服务失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("自愈验收服务异常 (%d): %s", resp.StatusCode, truncate(string(body), 200))
	}
	var out VerifyResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("解析自愈验收响应失败: %w", err)
	}
	// decision 的兜底放在这里而不是各调用方：服务端已经做过一次归一化，
	// 但跨版本升级（老 Python 服务端不认识新 decisions）时这里再兜一次，
	// 免得调用方拿到空字符串后既没有分支命中、又静默当成「成功」。
	switch out.Decision {
	case "close_ticket", "rollback", "escalate_s1":
	default:
		out.Decision = "escalate_s1"
	}
	if len(out.Evidence) > 64 {
		out.Evidence = out.Evidence[:64]
	}
	return &out, nil
}

// RemediationAction 对应神农（shennong）产出的单步受控自愈动作。
type RemediationAction struct {
	Step     int            `json:"step"`
	Executor string         `json:"executor"` // host_agent | tfrun | k8s_api
	Action   string         `json:"action"`   // 枚举白名单动作，严禁自由命令
	Target   string         `json:"target"`
	Params   map[string]any `json:"params,omitempty"`
	Precheck string         `json:"precheck"`
	Rollback string         `json:"rollback"`
}

// RemediationPlan 神农生成的自愈方案提案。
type RemediationPlan struct {
	Eligible         bool                `json:"eligible"`
	RiskLevel        string              `json:"risk_level"` // low | medium | high
	RequiresApproval bool                `json:"requires_approval"`
	Summary          string              `json:"summary"`
	Actions          []RemediationAction `json:"actions"`
}

// AgentTrace 记录本次调查参与的诸神节点与开销。
type AgentTrace struct {
	AgentsInvoked []string `json:"agents_invoked"`
	ReviewRounds  int      `json:"review_rounds"`
	TotalTokens   int      `json:"total_tokens"`
	DurationMs    int      `json:"duration_ms"`
}

type agentInvestigateResp struct {
	Status      string             `json:"status"`
	Analysis    structuredAnalysis `json:"analysis"`
	Evidence    []map[string]any   `json:"evidence"`
	Remediation *RemediationPlan   `json:"remediation,omitempty"`
	AgentTrace  AgentTrace         `json:"agent_trace"`
	Error       string             `json:"error"`
}

// invoke 按配置的引擎分发一次调查：Holmes 或多 Agent 服务。
//
// 返回的 RemediationPlan 仅多 Agent 引擎会给出（神农开方）；Holmes 引擎恒 nil。
// 放在这里而不是散在 run() 里，是为了让「引擎切换」只有一个判定点——
// 将来加第三个引擎（比如本地 vLLM 直连）只改这一个函数。
func (s *Service) invoke(ctx context.Context, findingID, ticketID, ask string, meta map[string]any) (*holmesResp, *RemediationPlan, error) {
	if s.cfg.Engine == EngineMultiAgent {
		return s.callMultiAgent(ctx, findingID, ticketID, ask, meta)
	}
	res, err := s.callHolmes(ctx, ask, meta)
	return res, nil, err
}

// agentOutcome 一次多 Agent 调查的完整结果，供正式引擎（callMultiAgent）与
// 影子引擎（shadow.go）共用同一套协议解析。
type agentOutcome struct {
	Analysis    string
	Verdict     string
	Evidence    []map[string]any
	Remediation *RemediationPlan
	Trace       AgentTrace
}

// callMultiAgent 调用 Python 多 Agent 服务并返回与 holmesResp 兼容的结果。
func (s *Service) callMultiAgent(ctx context.Context, findingID, ticketID, ask string, meta map[string]any) (*holmesResp, *RemediationPlan, error) {
	out, err := s.callAgentAt(ctx, s.cfg.URL, s.cfg.AgentToken, s.cfg.Model, findingID, ticketID, ask, meta)
	if err != nil {
		return nil, nil, err
	}
	return &holmesResp{
		Analysis:  out.Analysis,
		ToolCalls: out.Evidence,
		Verdict:   out.Verdict,
	}, out.Remediation, nil
}

// callAgentAt 按 /v1/investigate 契约调一次多 Agent 服务。
//
// 地址/密钥/模型显式传入而不是读 s.cfg：正式引擎与影子引擎可能指向不同配置
// （正式是 multi_agent 时走 cfg.URL，影子是 Holmes 为主时走 cfg.ShadowURL），
// 而且一次调查的正式调用与影子调用是并发的，不能靠改共享状态分流。
func (s *Service) callAgentAt(ctx context.Context, endpoint, token, model, findingID, ticketID, ask string, meta map[string]any) (*agentOutcome, error) {
	timeoutSec := int(s.cfg.Timeout.Seconds())
	if timeoutSec <= 0 {
		timeoutSec = 180
	}
	payload, err := json.Marshal(agentInvestigateReq{
		RequestID:      findingID,
		TicketID:       ticketID,
		Model:          model,
		TimeoutSeconds: timeoutSec,
		Ask:            ask,
		SystemPrompt:   systemPrompt,
		Meta:           meta,
	})
	if err != nil {
		return nil, err
	}

	url := strings.TrimRight(endpoint, "/") + "/v1/investigate"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// 内部鉴权：与 Python 服务的 AGENT_SHARED_SECRET 对齐。服务端留空则不校验，
	// 所以这里也允许为空（本地联调场景）。
	if token != "" {
		req.Header.Set("X-Agent-Token", token)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用多 Agent 分析服务失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))

	var out agentInvestigateResp
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("解析多 Agent 响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK || out.Status == "failed" {
		msg := out.Error
		if msg == "" {
			msg = truncate(string(body), 200)
		}
		return nil, fmt.Errorf("多 Agent 服务异常 (%d): %s", resp.StatusCode, msg)
	}

	// 序列化为 JSON 字符串复用 renderStructuredAnalysis，保证页面展示格式完全一致
	rawJSON, err := json.Marshal(out.Analysis)
	if err != nil {
		return nil, err
	}
	analysisStr := string(rawJSON)
	verdict := verdictOf(analysisStr)
	if rendered := renderStructuredAnalysis(analysisStr); rendered != "" {
		analysisStr = rendered
	}
	if strings.TrimSpace(analysisStr) == "" {
		return nil, errors.New("多 Agent 服务返回空结论")
	}

	if len(out.Evidence) > 64 {
		out.Evidence = out.Evidence[:64]
	}

	return &agentOutcome{
		Analysis:    analysisStr,
		Verdict:     verdict,
		Evidence:    out.Evidence,
		Remediation: out.Remediation,
		Trace:       out.AgentTrace,
	}, nil
}
