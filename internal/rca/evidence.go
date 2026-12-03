package rca

import (
	"encoding/json"
	"regexp"
	"strings"
)

// 证据链还原。
//
// 背景（2026-11-18 排查 k8s-test 全站 5xx 时发现）：Holmes 的 /api/chat 返回里
// 顶层 `tool_calls` 恒为空，真正的工具调用记录只存在于 `conversation_history`：
//
//	{"role":"assistant","tool_calls":[{"id":"call_x","type":"function",
//	  "function":{"name":"list_pods","arguments":"{\"namespace\":\"serving\"}"}}]}
//	{"role":"tool","name":"list_pods","content":"...输出..."}
//
// 之前直接 `json.Marshal(res.ToolCalls)` 落库，导致 rca_finding.evidence
// 上线以来**一直是空数组**：页面上那张「证据 N 条」永远显示 0，复盘时
// 完全看不出模型查了什么。同一个字段还被用来判断「步数是否耗尽」，所以
// 走收口请求的分支也从来没被触发过（恒走「重试一次」）。
//
// 这里把两件事都从对话历史还原，不再依赖那个顶层字段。

// pendingCall 一条工具调用声明，等后面的 tool 消息补上输出。
type pendingCall struct {
	ID   string
	Name string
	Args string
}

// toolCallMetadataRe 从 tool 消息开头抠出元信息块，剩下的才是工具输出。
var toolCallMetadataRe = regexp.MustCompile(`tool_call_metadata=\{[^}]*\}`)

// paramsPrefixRe 剥掉工具消息里的 "Params used for the tool call: ..." 前缀。
// 这段内容与 assistant 的 arguments 重复，留着只会让证据展示页看到两遍查询。
var paramsPrefixRe = regexp.MustCompile(`(?s)^Params used for the tool call:.*?\n`)

// conversationToolCalls 抽出本轮所有工具调用声明（按出现顺序）。
func (r *holmesResp) conversationToolCalls() []pendingCall {
	if r == nil {
		return nil
	}
	var out []pendingCall
	for _, m := range r.ConversationHistory {
		if role, _ := m["role"].(string); role != "assistant" {
			continue
		}
		calls, ok := m["tool_calls"].([]any)
		if !ok {
			continue
		}
		for _, raw := range calls {
			c, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			var pc pendingCall
			pc.ID, _ = c["id"].(string)
			if fn, ok := c["function"].(map[string]any); ok {
				pc.Name, _ = fn["name"].(string)
				pc.Args, _ = fn["arguments"].(string)
			}
			if pc.Name != "" {
				out = append(out, pc)
			}
		}
	}
	return out
}

// toolCallCount 本轮实际发起了多少次工具调用。
//
// 顶层 ToolCalls 有值就用它（老版本 Holmes 会返回），否则数对话历史。
// 这个数字决定「步数耗尽」时是走收口请求还是整体重跑——数错一次就白花
// 40 多秒重跑一遍，最后以同样的方式再撞一次上限。
func (r *holmesResp) toolCallCount() int {
	if r == nil {
		return 0
	}
	if n := len(r.ToolCalls); n > 0 {
		return n
	}
	return len(r.conversationToolCalls())
}

// evidence 把本轮的工具调用还原成页面展示用的证据链。
//
// 形状沿用 Holmes 原来的 tool_calls 数组（toolset_name / tool_name /
// description / result{status, params{query}}），这样 EvidenceRows 与
// 老数据都不用改。
func (r *holmesResp) evidence() []map[string]any {
	if r == nil {
		return nil
	}
	// 老版本 Holmes 会直接给 tool_calls，直接用它，别丢信息。
	if len(r.ToolCalls) > 0 {
		return r.ToolCalls
	}
	if len(r.ConversationHistory) == 0 {
		return []map[string]any{}
	}

	// assistant 声明 → tool 消息按顺序配对（OpenAI 保证同一轮 tool 消息的
	// 顺序与 tool_calls 一致，并行调用也是如此）。
	var pending []pendingCall
	out := make([]map[string]any, 0, 16)

	for _, m := range r.ConversationHistory {
		role, _ := m["role"].(string)
		switch role {
		case "assistant":
			calls, ok := m["tool_calls"].([]any)
			if !ok {
				continue
			}
			for _, raw := range calls {
				c, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				var pc pendingCall
				pc.ID, _ = c["id"].(string)
				if fn, ok := c["function"].(map[string]any); ok {
					pc.Name, _ = fn["name"].(string)
					pc.Args, _ = fn["arguments"].(string)
				}
				if pc.Name != "" {
					pending = append(pending, pc)
				}
			}
		case "tool":
			content, _ := m["content"].(string)
			var pc pendingCall
			if len(pending) > 0 {
				pc = pending[0]
				pending = pending[1:]
			} else {
				// 历史被截断（只留了后半段）时仍尽量展示，总比整条丢了好
				pc.Name, _ = m["name"].(string)
			}
			out = append(out, evidenceRow(pc, content))
		}
	}
	// 声明了但没有输出的（被步数上限截断），照样列出来并标成未完成——
	// 「它想查但没查成」本身就是复盘时要看的信息。
	for _, pc := range pending {
		out = append(out, evidenceRow(pc, ""))
	}
	return out
}

// evidenceRow 拼一条证据行。
func evidenceRow(pc pendingCall, content string) map[string]any {
	row := map[string]any{
		"toolset_name": toolsetOf(pc.Name),
		"tool_name":    pc.Name,
	}
	params := decodeToolArgs(pc.Args)
	if d, ok := params["description"].(string); ok && strings.TrimSpace(d) != "" {
		row["description"] = d
	}
	row["result"] = map[string]any{
		"status": toolStatus(content),
		"params": params,
	}
	return row
}

// toolsetOf 按工具名推断它属于哪个工具集。只用于页面分组标签，
// 猜错不影响任何逻辑判断。
func toolsetOf(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "prometheus") || strings.Contains(n, "metric"):
		return "prometheus"
	case strings.Contains(n, "loki") || strings.Contains(n, "log"):
		return "loki"
	case strings.Contains(n, "trace") || strings.Contains(n, "tempo"):
		return "tempo"
	case strings.Contains(n, "pod") || strings.Contains(n, "event") ||
		strings.Contains(n, "deploy") || strings.Contains(n, "node") ||
		strings.Contains(n, "k8s"):
		return "kubernetes"
	}
	return ""
}

// decodeToolArgs 解析工具参数。解析失败返回空 map，让页面只显示工具名。
func decodeToolArgs(s string) map[string]any {
	out := map[string]any{}
	if strings.TrimSpace(s) == "" {
		return out
	}
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return map[string]any{}
	}
	return out
}

// toolStatus 判定这次工具调用算成功、失败还是空结果。
//
// 空结果单列一档，因为它是"白烧一次工具预算"的直接证据——2026-11-18 那次
// 调查 40 次调用里有 30 次是空结果，模型在同一个指标上换 step 反复重试。
// 区分出来，复盘时一眼能看到预算烧在哪。
func toolStatus(content string) string {
	body := paramsPrefixRe.ReplaceAllString(content, "")
	if loc := toolCallMetadataRe.FindStringIndex(body); loc != nil {
		body = body[loc[1]:]
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return "empty"
	}
	low := strings.ToLower(body)
	for _, p := range []string{
		"error executing tool", "tool call failed", "failed to execute",
		"exception:", "permission denied", "connection refused",
	} {
		if strings.Contains(low, p) {
			return "error"
		}
	}
	// 明确的空集：模型拿到这个等于白查一次，标出来
	for _, p := range []string{"no data", "empty result", "returned 0 series", "未找到"} {
		if strings.Contains(low, p) {
			return "empty"
		}
	}
	return "success"
}
