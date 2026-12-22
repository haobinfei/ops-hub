package rca

// 与本机模型服务（Holmes）的交互，以及「模型输出 → 页面文本」的加工。
//
// 单独成一个文件的原因：调用约束（超时、方言、收口）和渲染规则（结构化
// JSON → 固定 markdown）都是踩过坑才定下来的，混在业务流程里改一处容易
// 碰坏另一处。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// systemPrompt 根因分析的输出契约。
//
// 读者是正在处理故障的值班工程师，他只有几十秒。所以强制 JSON：字段固定，
// 页面和「采纳写 root_cause」都能按同一套规则加工，不依赖模型自觉。
const systemPrompt = `你在运维平台的工单里做根因分析。读者是正在处理故障的值班工程师，他只有几十秒。

只输出一个 JSON 对象，不要输出 JSON 以外的任何文字，也不要用 markdown 代码块包裹：
{"conclusion": "一句话结论，≤40 字",
 "candidates": [
   {"cause": "候选根因，≤120 字",
    "evidence": "支撑它的具体指标名/数值/日志原文/Pod，写清时间窗；最多 3 句，不要只写指标名不写数值",
    "verify": "如何排除或验证，≤60 字"}
 ],
 "verdict": "real_incident | threshold | data_missing",
 "history_consistency": "match | conflict | none（本轮证据与「历史候选结论」的关系；没给历史就填 none）",
 "verify_first": "建议先验证什么，≤40 字"}

要求：
- candidates 给 1-3 条，按可能性从高到低排序，不要为了凑数编造；
- evidence 必须是本次调查真实取到的数据；没有证据就在 cause 里写明「猜测」；
- **verdict 必须三选一，不能省略**：
  - real_incident：确实有异常且有实际影响（错误率/延迟/可用性真的变差），需要处理；
  - threshold：指标本身在越界，但**没有实际影响**，或异常在告警触发前很久就已存在
    （看「指标至少在最近 N 内一直越界」这类标注）→ 这是阈值配得不对，不是故障；
  - data_missing：证据不足以判断是上面哪一种，不要硬选一个；
- **历史结论只是假设**：必须用本轮数据验证，与本轮证据冲突时以本轮为准并在 history_consistency 里写 conflict，不能照抄；
- **现象不是机制**：只说到「某组件重启了」「某服务在报错」这类现象时，那是还没定位。真找到机制才写机制
  （如「Pod 重建后集群配置里仍是旧地址，节点间失联」）；机制没确认就在 cause 末尾加「（机制未确认）」，
  不要把它写成看起来已经查清的样子——值班人会据此收工。
- 不要复述你查了什么、不要写排查过程、不要在 JSON 里加注释。`

// errToolMarkup 模型把工具调用写成了正文（DeepSeek 的 DSML 方言等）。
//
// 单独定义成 sentinel，是为了让 run 只对这一类失败重试：它来自 provider 的
// 间歇行为，重跑大概率正常；而超时、连接失败重试只是白花时间。
var errToolMarkup = errors.New("模型返回了原生工具调用方言，不是结论")

// holmesAsk 一次调查的输入。
type holmesAsk struct {
	Ask                    string         `json:"ask"`
	Model                  string         `json:"model"`
	AdditionalSystemPrompt string         `json:"additional_system_prompt,omitempty"`
	Meta                   map[string]any `json:"meta,omitempty"`
	// ResponseFormat 交给下游 LLM 的解码约束。不用 json_schema：
	// deepseek 只稳定支持 json_object，schema 模式在部分版本会被静默忽略。
	ResponseFormat map[string]any `json:"response_format,omitempty"`
	// ConversationHistory 上一轮返回的对话历史，原样带回来续接。
	// 只用于收口请求：带历史 + 一句「不要再调工具」就是同一场对话的延续。
	ConversationHistory []map[string]any `json:"conversation_history,omitempty"`
}

type holmesResp struct {
	Analysis  string           `json:"analysis"`
	ToolCalls []map[string]any `json:"tool_calls"`
	// ConversationHistory 本轮完整对话（含 tool call 与结果）。
	ConversationHistory []map[string]any `json:"conversation_history"`
	// Verdict 模型对「真假故障」的判定。不是 Holmes 的字段，是我们从分析
	// 正文里解析出来的，所以不打 json tag。
	Verdict string `json:"-"`
	Detail  string `json:"detail"` // 出错时 Holmes 返回 {"detail": ...}
}

// callHolmes 调 /api/chat。
//
// 注意：Holmes 0.45 起没有 /api/investigate（返回 404），/api/chat 是唯一入口。
func (s *Service) callHolmes(ctx context.Context, ask string, meta map[string]any) (*holmesResp, error) {
	return s.callHolmesWith(ctx, holmesAsk{
		Ask:                    ask,
		Model:                  s.cfg.Model,
		AdditionalSystemPrompt: systemPrompt,
		Meta:                   meta,
		ResponseFormat:         map[string]any{"type": "json_object"},
	})
}

// callHolmesWith 发一次 /api/chat。首轮 / 收口 / 重跑共用这条路径，
// 免得三处的超时、空结论、方言判定各写一遍、慢慢走偏。
func (s *Service) callHolmesWith(ctx context.Context, in holmesAsk) (*holmesResp, error) {
	return s.callHolmesWithEndpoint(ctx, s.cfg.URL, in)
}

// callHolmesWithEndpoint 同 callHolmesWith，但显式指定服务地址。
// 反向影子（正式 multi_agent + 影子 holmes）时正式与影子指向不同服务，
// 不能都读 s.cfg.URL。
func (s *Service) callHolmesWithEndpoint(ctx context.Context, endpoint string, in holmesAsk) (*holmesResp, error) {
	payload, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(endpoint, "/") + "/api/chat"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用分析服务失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))

	var out holmesResp
	_ = json.Unmarshal(body, &out)
	if resp.StatusCode != http.StatusOK {
		msg := out.Detail
		if msg == "" {
			msg = string(body)
		}
		return nil, fmt.Errorf("分析服务返回 %d: %s", resp.StatusCode, truncate(msg, 200))
	}
	if strings.TrimSpace(out.Analysis) == "" {
		return nil, errors.New("分析服务返回空结论")
	}
	// 模型偶尔会在正文里插内部引用标记（如 `<< {"type":"promql", ...} >>`），
	// 不清掉就是给值班人看乱码。
	out.Analysis = stripInlineToolRefs(out.Analysis)
	if strings.TrimSpace(out.Analysis) == "" {
		return nil, errors.New("分析服务返回空结论")
	}
	// 模型偶尔把工具调用标记漏进最终答案。典型形态是 DeepSeek 的 DSML。
	// 这是「还没写完就被截断」的响应，不是结论，存进去会让人以为分析跑完了。
	if looksLikeToolMarkup(out.Analysis) {
		// 必须把 out 一起返回：调用方要靠 tool_calls 数量和 conversation_history
		// 区分「步数耗尽」和「格式漂移」，再用收口请求把前者救回来。
		return &out, fmt.Errorf("%w（本轮 tool_calls=%d 条）。原始片段：%s",
			errToolMarkup, len(out.ToolCalls), truncate(out.Analysis, 400))
	}
	if len(out.ToolCalls) > 64 {
		out.ToolCalls = out.ToolCalls[:64] // 证据留前 64 条，避免 JSONB 膨胀
	}
	// verdict 必须在渲染前取：renderStructuredAnalysis 把 JSON 变成文本，
	// 之后就没有 verdict 字段可读了。
	out.Verdict = verdictOf(out.Analysis)
	// 结构化输出渲染成固定文本：页面展示和「采纳写 root_cause」都按文本处理；
	// 渲染失败就保留模型原文，不丢结论。
	if rendered := renderStructuredAnalysis(out.Analysis); rendered != "" {
		out.Analysis = rendered
	}
	return &out, nil
}

// closureAsk 步数预算耗尽时的收口指令。
//
// 为什么不重跑原 ask：几十秒就失败、但 tool_calls 已经二十几条的单说明证据
// 其实已经取到了，缺的只是「停下来写结论」。重跑会以同样的方式再撞一次上限。
// 措辞三处都要硬：禁工具、只输出 JSON、不要解释为什么停。少一句模型就会
// 「再查最后一次确认」，然后继续撞墙。
const closureAsk = `查询预算已经用尽，工具调用次数达到上限。**不要再调用任何工具，不要再查任何数据。**

基于上面已经取到的全部工具结果，立即按 system prompt 要求的 JSON 格式给出最终结论。
不要解释你查了什么、不要说明预算用尽——这些都不要写进结论。
已有证据不足时，直接给最可能的 1-3 条候选，并在对应 evidence 里写明「本轮未能取到直接证据」，不要因此继续查询。`

// callHolmesClosure 带着上一轮历史让模型收口。
//
// 走的是同一场对话的续接（conversation_history 原样带回），不是重新调查：
// Holmes 会 copy 历史、更新 system prompt、把 ask 追加成最后一条 user 消息。
// 所以模型看得到自己刚查过的那些结果，只需要写结论。
func (s *Service) callHolmesClosure(ctx context.Context, history []map[string]any, sysPrompt, ask string) (*holmesResp, error) {
	return s.callHolmesClosureAt(ctx, s.cfg.URL, s.cfg.Model, history, sysPrompt, ask)
}

// callHolmesClosureAt 同 callHolmesClosure，但显式指定地址与模型（反向影子
// （正式 multi_agent + 影子 holmes）的收口请求也要发往影子地址、用影子模型）。
func (s *Service) callHolmesClosureAt(ctx context.Context, endpoint, model string, history []map[string]any, sysPrompt, ask string) (*holmesResp, error) {
	if len(history) == 0 {
		return nil, errors.New("没有可续接的对话历史")
	}
	// Holmes 硬校验 history[0]['role'] 必须是 system（422）。它自己返回的历史
	// 一定合规，但 422 是不可重试的硬失败，补一条比事后猜便宜：内容会被
	// additional_system_prompt 覆盖，不会给模型塞进额外指令。
	if role, _ := history[0]["role"].(string); role != "system" {
		history = append([]map[string]any{{"role": "system", "content": ""}}, history...)
	}
	return s.callHolmesWithEndpoint(ctx, endpoint, holmesAsk{
		Ask:                    ask,
		Model:                  model,
		AdditionalSystemPrompt: sysPrompt,
		ResponseFormat:         map[string]any{"type": "json_object"},
		ConversationHistory:    history,
	})
}

// inlineToolRefRe 匹配正文里漏出来的内部引用，例如：
//
//	<< {"type":"promql","tool_name":"execute_prometheus_range_query", ...} >>
//
// 只删这一种形态（`<<` 里必须是 JSON 对象），不碰正文里正常的尖括号。
var inlineToolRefRe = regexp.MustCompile(`<<\s*\{[^{}]*\}\s*>>`)

func stripInlineToolRefs(s string) string {
	if !strings.Contains(s, "<<") {
		return s
	}
	return strings.TrimSpace(inlineToolRefRe.ReplaceAllString(s, ""))
}

// structuredAnalysis 模型按 systemPrompt 的约定该返回的形状。
type structuredAnalysis struct {
	Conclusion string `json:"conclusion"`
	Candidates []struct {
		Cause    string `json:"cause"`
		Evidence string `json:"evidence"`
		Verify   string `json:"verify"`
	} `json:"candidates"`
	VerifyFirst string `json:"verify_first"`
	// HistoryConsistency 本轮证据与「历史相似故障结论」的关系：match / conflict / none。
	//
	// 加这个字段是为了对付锚定：历史先验一旦被当事实，模型会顺着它编，
	// 而且自己不会说「我和历史不一样」。强制它表态，至少让冲突显式暴露。
	HistoryConsistency string `json:"history_consistency"`
	// Verdict 这是不是真故障。
	//
	//	real_incident 有实际影响，值班要处理
	//	threshold     指标长期越界，是阈值问题（与 symptom_source='persistent' 互证）
	//	data_missing  证据不足
	Verdict string `json:"verdict"`
}

// parseStructured 把模型的 JSON 结论解析出来。
//
// 独立于 renderStructuredAnalysis：verdict 这类字段渲染成文本之后就丢了，
// 必须在渲染前单独取一次。两条路径共用同一套剥壳逻辑。
func parseStructured(analysis string) (structuredAnalysis, bool) {
	raw := strings.TrimSpace(analysis)
	// 个别情况下会包一层 ```json，剥掉再解析
	if strings.HasPrefix(raw, "```") {
		if i := strings.Index(raw, "\n"); i >= 0 {
			raw = raw[i+1:]
		}
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "```")
	}
	if !strings.HasPrefix(raw, "{") {
		return structuredAnalysis{}, false
	}
	var sa structuredAnalysis
	if err := json.Unmarshal([]byte(raw), &sa); err != nil {
		return structuredAnalysis{}, false
	}
	return sa, true
}

// isAuxLine 判断是不是「证据 / 验证」这类附属行（不属于候选根因本身）。
// 中英文冒号都认：渲染用全角，但历史数据里混过半角。
func isAuxLine(line string) bool {
	for _, p := range []string{"证据", "验证"} {
		if strings.HasPrefix(line, p+"：") || strings.HasPrefix(line, p+":") {
			return true
		}
	}
	return false
}

// verdictOf 取模型给的判定，只接受枚举内的值。
//
// 不做「猜」：猜错方向的代价是值班人不处理真事故，所以非枚举值一律当「没给」。
func verdictOf(analysis string) string {
	sa, ok := parseStructured(analysis)
	if !ok {
		return ""
	}
	switch v := strings.ToLower(strings.TrimSpace(sa.Verdict)); v {
	case "real_incident", "threshold", "data_missing":
		return v
	}
	return ""
}

// renderStructuredAnalysis 把 JSON 结论渲染成值班人读的短文本。
//
// 返回空串表示「这不是约定的 JSON 或字段全空」，调用方保留原文。
// 这里的 truncate 是**最后一道**截断点：数据库存的就是本函数的输出，
// 砍掉的内容在别处也没有，所以上限按「够用」给，不按「页面好看」给。
func renderStructuredAnalysis(analysis string) string {
	sa, ok := parseStructured(analysis)
	if !ok {
		return ""
	}
	var sb strings.Builder
	if c := strings.TrimSpace(sa.Conclusion); c != "" {
		fmt.Fprintf(&sb, "**结论**：%s\n\n", truncate(c, 200))
	}
	n := 0
	for _, cd := range sa.Candidates {
		cause := strings.TrimSpace(cd.Cause)
		if cause == "" {
			continue
		}
		n++
		fmt.Fprintf(&sb, "%d. %s\n", n, truncate(cause, 500))
		if ev := strings.TrimSpace(cd.Evidence); ev != "" {
			fmt.Fprintf(&sb, "   证据：%s\n", truncate(ev, 2000))
		}
		if v := strings.TrimSpace(cd.Verify); v != "" {
			fmt.Fprintf(&sb, "   验证：%s\n", truncate(v, 500))
		}
	}
	if n == 0 {
		return ""
	}
	// 只在模型明确表态时展示：none 代表本次没有可参考的历史，写出来是噪声。
	switch strings.ToLower(strings.TrimSpace(sa.HistoryConsistency)) {
	case "match":
		sb.WriteString("\n**与历史结论**：一致\n")
	case "conflict":
		sb.WriteString("\n**与历史结论**：冲突（本轮证据推翻了历史候选）\n")
	}
	if v := strings.TrimSpace(sa.VerifyFirst); v != "" {
		fmt.Fprintf(&sb, "\n**建议先验证**：%s", truncate(v, 200))
	}
	return strings.TrimSpace(sb.String())
}

// rootCauseChars 采纳时写进 core_tickets.root_cause 的字符上限。
//
// 根因是「结论」不是「分析过程」。实测人工填写的平均 122 字，而 analysis
// 全文 900~1400 字——整篇塞进结论字段会挤占工单页展示，也会让历史根因
// 召回时抓不到重点。
const rootCauseChars = 400

var (
	reConclusionLine = regexp.MustCompile(`^\*\*结论\*\*[:：]\s*(.+)$`)
	reCandidateLine  = regexp.MustCompile(`^\d+[.、]\s*(.+)$`)
	// 行尾的括号块，允许一层嵌套（证据里常写成「（kube_pod_created=…（11-11 22:41）…）」）
	reEvidenceBlock = regexp.MustCompile(`（[^（）]*(?:(?:（[^（）]*）)[^（）]*)*）\s*$`)
)

// conclusionParts 从渲染后的分析里抽出的「结论 + 候选根因」（不含证据行）。
//
// Structured 表示**识别出了渲染格式**（至少有一行结论或候选根因）。
// 自由文本（模型没遵守 JSON 契约 / 老数据）时它为 false，且 Conclusion/Causes
// 都为空 —— 调用方据此决定「原样截断」还是「按结构处理」。
//
// 抽成结构体而不是直接拼字符串，是因为有两个用途：
//   - condenseAnalysis：拼成给人读的摘要（写进 core_tickets.root_cause）
//   - classifyConclusion：把结论行 + 候选根因行当关键词源（判结论类型）
//
// 这两个用途**必须用同一条行判据**：如果各自实现一份「哪一行算结论」，
// 摘要把某行当证据剔掉了、判定却把它当结论拿去匹配关键词，两边就会不一致，
// 而页面上看不出任何异常（摘要对、豁免理由错）。所以要拆就拆成它俩共用的。
type conclusionParts struct {
	Structured bool
	Conclusion string
	Causes     []string
}

// splitConclusion 按渲染格式切出结论行与候选根因行。
//
// 这里**不截断**（截断是各调用方自己的事：摘要受 rootCauseChars 约束，
// 判定不需要）。causes 里保留完整原文，由调用方决定要不要 stripEvidenceTail
// 之外的裁剪。
//
// 两条剔行规则，都是「一行怎么才算正文」这条判据的一部分：
//
//  1. **缩进行一律不是正文**。渲染格式里结论与候选根因都顶格写（`**结论**：`、
//     `1. `），而证据/验证是缩进的（`   证据：…`）。光靠「前缀是不是证据」
//     挡不住一种真实情况：模型给的 evidence 字符串里带换行，渲染出来就是
//     `   证据：第一行` 后面跟一行 `   1. xxx` —— 那一行会被 reCandidateLine
//     当成候选根因。对摘要来说是多了一段不该有的文字；对 classifyConclusion
//     来说是**拿证据内容去匹配关键词**，而证据里满地是指标名与 capacity /
//     resource 字样，足以把一条机制类结论误豁免（该复核的没标 → 危险方向）。
//     按缩进判，比按前缀判可靠：证据块的续行也一定带缩进。
//
//  2. 顶格的「证据：/验证：」行仍按前缀剔（老数据、手写内容里可能是顶格的）。
//
// 为什么不用「遇到证据行就开始跳、跳到下一个顶格行」的状态机：那要求行序严格，
// 而渲染顺序（结论 → 候选1 → 证据 → 验证 → 候选2）下，证据后面紧跟的
// `   验证：` 也是缩进的，再后面才回到顶格。缩进判据天然覆盖这个结构，
// 且对「没有证据块的结论」同样成立。
func splitConclusion(s string) conclusionParts {
	var out conclusionParts
	s = strings.TrimSpace(s)
	if s == "" {
		return out
	}
	for _, line := range strings.Split(s, "\n") {
		// 缩进行 = 附属内容（证据/验证及其续行），不是结论本身
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "" || isAuxLine(line) || strings.HasPrefix(line, "**建议先验证**") {
			continue
		}
		if m := reConclusionLine.FindStringSubmatch(line); m != nil {
			out.Conclusion = strings.TrimSpace(m[1])
			out.Structured = true
			continue
		}
		if m := reCandidateLine.FindStringSubmatch(line); m != nil {
			c := strings.TrimSpace(m[1])
			// 匹配上了编号，但内容本身是「证据：/验证：」——老数据、或有人
			// 手抄结论时把证据也编了号（`1. 证据：capacity 100%`）。
			// 编号前缀骗过了按前缀剔行的判据，所以这里再按内容拦一道。
			// 不拦的后果和缩进那条一样：拿证据内容当关键词源。
			if isAuxLine(c) {
				continue
			}
			if c = stripEvidenceTail(c); c != "" {
				out.Causes = append(out.Causes, c)
				out.Structured = true
			}
		}
	}
	return out
}

// condenseAnalysis 从渲染后的分析里抽出「结论 + 各条候选根因」，
// 丢掉证据与验证方法。
//
// 输入是我们自己渲染的固定格式，也可能是自由文本（模型没遵守 JSON 契约）。
// 后者解析不出结构，直接按 limit 截断。
func condenseAnalysis(s string, limit int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	parts := splitConclusion(s)
	if !parts.Structured {
		return truncate(s, limit) // 自由文本：原样截断
	}
	var b strings.Builder
	if parts.Conclusion != "" {
		b.WriteString("结论：" + parts.Conclusion + "\n")
	}
	for i, c := range parts.Causes {
		// 单条限 110 字：三条候选 + 结论要能塞进 rootCauseChars，
		// 否则最后一条会被总长度截成半句。
		fmt.Fprintf(&b, "%d. %s\n", i+1, truncate(c, 110))
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		// Structured 但两段都空（理论上不可达，除非正则改了）——
		// 退回原样截断，不返回空串：空串会让采纳写进一个空的 root_cause。
		return truncate(s, limit)
	}
	return truncate(out, limit)
}

// stripEvidenceTail 去掉候选根因末尾那段「括号里全是证据」的尾巴。
//
// 括号不一定是证据——「（request 0.02）」「（exit code 1）」是有用信息，
// 而「（kube_pod_container_resource_limits{container="exporter"}=0.1；…)」是证据串。
// 判据取强信号：含 { } = 或指标名前缀。
//
// 只处理「到行尾都是括号」的形态：`（证据…），因此节流` 这种后面还有正文的不动，
// 否则会把结论本身砍掉。
func stripEvidenceTail(s string) string {
	m := reEvidenceBlock.FindString(s)
	if m == "" {
		return s
	}
	if !looksLikeEvidence(m) {
		return s
	}
	return strings.TrimSpace(strings.TrimSuffix(s, m))
}

func looksLikeEvidence(bracket string) bool {
	for _, marker := range []string{"{", "}", "=", "_total", "_seconds", "_bytes",
		"kube_", "container_", "node_", "redis_"} {
		if strings.Contains(bracket, marker) {
			return true
		}
	}
	return false
}

// looksLikeToolMarkup 判断一段「结论」是不是漏出来的工具调用标记。
//
// 只认强信号，避免把真有 XML 示例的正常回答误判。
func looksLikeToolMarkup(s string) bool {
	for _, marker := range []string{"<｜｜DSML｜｜", "<|DSML|", "<function_calls>", "<invoke name="} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

func truncate(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

// humanizeSeconds 把 for 时长写成 1m / 90s，模型和人都好读。
func humanizeSeconds(n int) string {
	if n <= 0 {
		return "0s"
	}
	if n%60 == 0 {
		return fmt.Sprintf("%dm", n/60)
	}
	return fmt.Sprintf("%ds", n)
}

// humanizeDuration 把时长写成「23.3 小时」这种，用于在 prompt 里标「距告警多久」。
// 只给日期不够：模型引用时会省略日期，读结论的人容易把 23 小时前当成当天。
func humanizeDuration(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%.1f 小时", d.Hours())
	default:
		return fmt.Sprintf("%.1f 天", d.Hours()/24)
	}
}
