package model

// M8 补洞：US-804（多候选消歧）/ US-805（verdict 处置建议）/ US-806（误报识别）。
//
// 三者的共同点：**输入是平台已有的判断结果**，模型做的是"把结果翻译成人能用的下一步"。
// 与 M7 的区别在这里 —— M7 是凭空生成配置，M8 是加工既有事实。
// 所以 M8 的 payload 里必须带**指向既有对象的 id**（候选序号 / 工单 id / 规则名），
// 否则建议与事实脱钩，页面上看不出它说的是哪一条。

import (
	"context"
	"fmt"
	"strings"
)

// ---------- US-804：多候选消歧 ----------

// disambigSystem 是 US-804 的输出契约。
//
// US-804 的要点是"给候选与理由，**人工确认**"—— 没有机器可落地的出口
// （合并/拆分是 PRD 定的禁区）。所以 payload 的重点是"选哪个 + 为什么"，
// 供人做决定，而不是供代码直接执行。
const disambigSystem = `你在运维平台里帮值班人做「多候选消歧」。合并引擎遇到平局时会放弃自动归属（ambiguous），把候选列出来交给人判断 —— 你的任务是给出倾向与依据。

只输出一个 JSON 对象，不要 markdown 代码块，不要 JSON 以外的任何文字：
{"payload": {"ticket_id": "被判断的工单 id",
             "chosen": "你倾向哪个候选（原样抄候选的 merge_key 或序号，必须来自下面的候选清单）",
             "rejected": [{"candidate": "另一个候选", "why": "为什么不选它，≤60 字"}],
             "confidence_level": "high | medium | low"},
 "rationale": "综合依据，≤150 字",
 "confidence": 0.0~1.0}

要求：
- chosen **必须来自候选清单**，不能自创；
- 依据只能用下面给出的数据（候选的合并键、维度、告警、时间先后），**不要编造**你没看到的证据；
- 候选确实分不出高下时，confidence_level 填 low 并在 rationale 里说明「建议保持人工判断」——
  硬选一个错的归属比说不知道危害大得多（会并出错误实例且很难发现）。`

// DisambigInput US-804 的输入。
type DisambigInput struct {
	TicketID   string
	Alerts     []string // 这张单的告警摘要（规则名 + 值 + 时间）
	Candidates []Candidate
}

// Candidate 一个候选归属。
type Candidate struct {
	// Key 合并键（`dep:xxx` / 维度组合），原样给模型看。
	Key string
	// Dims 维度描述（cluster/node/service...）。
	Dims string
	// Note 为什么它成为候选（锚点、在响告警数）。
	Note string
}

// DisambigAsk 拼 US-804 的提问。纯函数。
func DisambigAsk(in DisambigInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "这张工单的归属出现了平局，需要判断它更应该并到哪个实例。\n工单 id：%s\n", orNA(in.TicketID))
	if len(in.Alerts) > 0 {
		fmt.Fprintf(&b, "\n本单的告警：\n%s", bullet(in.Alerts, 20))
	}
	b.WriteString("\n候选实例（chosen 只能从这里选）：\n")
	if len(in.Candidates) == 0 {
		b.WriteString("  （没有候选 —— 若真如此，请把 chosen 留空并说明）\n")
	}
	for i, c := range in.Candidates {
		fmt.Fprintf(&b, "  [%d] key=%s\n      维度：%s\n      依据：%s\n",
			i+1, orNA(c.Key), orNA(c.Dims), orNA(c.Note))
	}
	return b.String()
}

// GenerateDisambiguation US-804。
func (s *Service) GenerateDisambiguation(ctx context.Context, in DisambigInput) (string, error) {
	req := genRequest{
		kind:   KindDisambiguation,
		system: disambigSystem,
		ask:    DisambigAsk(in),
		inputs: Payload{"ticket_id": in.TicketID, "candidates": candidateSnapshot(in.Candidates)},
	}
	gen, err := runGenerate(ctx, s.gen, req)
	if err != nil {
		return "", err
	}
	// 消歧的 payload 必须有 ticket_id：没有它这条建议不知道该挂在谁身上，
	// 也没法落 target（去重会退化成"所有消歧建议互相取代"）。
	if str(gen.Payload, "ticket_id") == "" {
		gen.Payload["ticket_id"] = in.TicketID
	}
	// chosen 必须来自候选清单：模型自创一个 key 的话，人照它去并会并到一个
	// 不存在的实例上 —— 而"候选清单里没有这个 key"这件事页面不会提示。
	if err := checkChosenInCandidates(gen.Payload, in.Candidates); err != nil {
		return "", err
	}
	return s.store.Upsert(ctx, KindDisambiguation, gen.Payload, gen.Rationale, gen.Confidence, gen.Inputs)
}

// checkChosenInCandidates 校验 chosen 在候选清单内。
//
// 空候选时跳过校验（那种情况本就该由模型说明"分不出来"）。
func checkChosenInCandidates(p Payload, cands []Candidate) error {
	if len(cands) == 0 {
		return nil
	}
	chosen := str(p, "chosen")
	if chosen == "" {
		// 允许留空 —— prompt 里明说了"分不出来就说明"。这不是错误，
		// 硬要求一个值会逼模型瞎选（那正是 US-804 要避免的）。
		return nil
	}
	for _, c := range cands {
		if c.Key == chosen {
			return nil
		}
	}
	// 也接受序号写法（[1] / 1）。
	for i, c := range cands {
		if chosen == fmt.Sprintf("%d", i+1) || chosen == fmt.Sprintf("[%d]", i+1) {
			p["chosen"] = c.Key // 归一成 key，页面与后续处理只用一种表示
			return nil
		}
	}
	return fmt.Errorf("模型选的候选 %q 不在候选清单里（自创的候选会让人并到一个不存在的实例上）", chosen)
}

func candidateSnapshot(in []Candidate) []map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, c := range in {
		out = append(out, map[string]any{"key": c.Key, "dims": c.Dims})
	}
	return out
}

// ---------- US-805：verdict 处置建议 ----------

// verdictSystem 是 US-805 的输出契约。
//
// 这是全项目**唯一**一个能产出"加静默"建议的地方，而静默是禁区。
// 所以 prompt 里必须把三种动作的后果写清，并且明确"没有实际影响才谈得上加静默"。
const verdictSystem = `你在运维平台里把根因分析的结论转成可执行的处置动作。结论里的 verdict 有三档，处置方式完全不同。

只输出一个 JSON 对象，不要 markdown 代码块，不要 JSON 以外的任何文字：
{"payload": {"ticket_id": "工单 id",
             "action": "tune_threshold | add_silence | change_notify",
             "rule_name": "要处置的告警规则名",
             "threshold_hint": "调阈值时给出建议的目标值或方向（如「错误率阈值 5%% → 10%%」）",
             "notify_to": "改通知时给出目标级别 ticket | evidence",
             "reason": "为什么这么处置，≤100 字"},
 "rationale": "总体依据，≤150 字",
 "confidence": 0.0~1.0}

verdict 与处置的对应：
- threshold（指标越界但没有实际影响 → 阈值配错了）：首选 tune_threshold；
  **只有在确认这条规则的告警永远不需要人看时**才选 add_silence；
- data_missing（证据不足，判不出来）：**不要**选 add_silence ——
  信息不足时压掉告警是最坏的选择。只选 change_notify 降级为 evidence，或 confidence 给很低；
- real_incident（确实有影响）：**不应该出现处置建议**。若走到这里，
  请把 action 留空、在 reason 里说明「应人工处理，无需调整配置」。

要求：
- rule_name 必须是给出的规则名之一，不能自创；
- 拿不准就降低 confidence，**不要为了给出动作而编一个动作**。`

// VerdictInput US-805 的输入。
type VerdictInput struct {
	TicketID string
	Verdict  string // real_incident / threshold / data_missing
	// RuleNames 这张单关联的规则名（rule_name 的值域）。
	RuleNames []string
	// Conclusion 结论正文摘要（人话），给模型判断用。
	Conclusion string
	// ExistingSilence 已有的静默（避免重复建议）。
	ExistingSilence []string
}

// VerdictAsk 拼 US-805 的提问。纯函数。
func VerdictAsk(in VerdictInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "把这单的分析结论转成可执行处置。\n\n工单 id：%s\nverdict：%s\n",
		orNA(in.TicketID), orNA(in.Verdict))
	if in.Conclusion != "" {
		fmt.Fprintf(&b, "\n结论：%s\n", truncateRunes(in.Conclusion, 800))
	}
	if len(in.RuleNames) > 0 {
		fmt.Fprintf(&b, "\n涉及的告警规则（rule_name 只能从这里选）：\n%s", bullet(in.RuleNames, 10))
	}
	if len(in.ExistingSilence) > 0 {
		fmt.Fprintf(&b, "\n已有静默（不要重复建议）：%s\n", strings.Join(capList(in.ExistingSilence, 10), "、"))
	}
	return b.String()
}

// GenerateVerdictAction US-805。
func (s *Service) GenerateVerdictAction(ctx context.Context, in VerdictInput) (string, error) {
	req := genRequest{
		kind:   KindVerdictAction,
		system: verdictSystem,
		ask:    VerdictAsk(in),
		inputs: Payload{"ticket_id": in.TicketID, "verdict": in.Verdict,
			"rule_names": capList(in.RuleNames, 20)},
	}
	gen, err := runGenerate(ctx, s.gen, req)
	if err != nil {
		return "", err
	}
	if str(gen.Payload, "ticket_id") == "" {
		gen.Payload["ticket_id"] = in.TicketID
	}
	// rule_name 必须在给过的清单里：自创的规则名会写进静默表的 rule_name，
	// 而那条静默永远不命中（静默看起来"加上了"，实际什么也没压住）。
	if names := strSet(in.RuleNames); len(names) > 0 {
		if rn := str(gen.Payload, "rule_name"); rn != "" {
			if _, ok := names[rn]; !ok {
				return "", fmt.Errorf("模型给的规则名 %q 不在本单的告警里（自创的规则名会让处置落空）", rn)
			}
		}
	}
	// real_incident 不该产出处置：prompt 里写了，这里硬拦一次。
	// 拦的理由是**方向性风险** —— 真故障被建议加静默，等于把正在烧的火压掉。
	if in.Verdict == "real_incident" && Action(str(gen.Payload, "action")) == ActionAddSilence {
		return "", fmt.Errorf("verdict 是 real_incident，不应建议加静默（会把正在发生的故障压掉）")
	}
	return s.store.Upsert(ctx, KindVerdictAction, gen.Payload, gen.Rationale, gen.Confidence, gen.Inputs)
}

// ---------- US-806：误报识别 ----------

const falsePosSystem = `你在运维平台里识别告警规则级的误报。误报 = 这条规则反复触发但每次都没有实际问题。

只输出一个 JSON 对象，不要 markdown 代码块，不要 JSON 以外的任何文字：
{"payload": {"rule_name": "规则名（必须来自给出的清单）",
             "false_positive": true,
             "suggested_action": "tune_threshold | add_silence | keep",
             "why": "判断依据，要引用具体数字（触发次数、其中无人处理的比例等），≤120 字"},
 "rationale": "总体说明，≤150 字",
 "confidence": 0.0~1.0}

判断口径：
- 触发很多次、但建单后长时间无人处理（或直接被关闭没写结论）→ 倾向误报；
- 触发次数少（< 5）或数据窗口太短 → **不要**判误报，confidence 给低；
- suggested_action 选 keep 表示"这条规则看起来正常，不要动它"——
  **这个结论是有价值的**，不要为了给出动作而硬报误报。

要求：
- 依据必须引用下面给出的数字，不要用"可能""也许"这类推测量；
- false_positive 为 true 时，why 里必须写清"多少次触发里多少次没跟进"。`

// FalsePosInput US-806 的输入。
type FalsePosInput struct {
	RuleName string
	// Triggered 窗口内触发次数。
	Triggered int
	// TicketN 其中建了单的次数。
	TicketN int
	// Ignored 建单后未在 SLA 内被处理（或直接关闭无结论）的次数。
	Ignored int
	// Window 统计窗口（人话，如「最近 7 天」）。
	Window string
	// RuleNote 规则自带的说明（模型可参考）。
	RuleNote string
}

// FalsePosAsk 拼 US-806 的提问。纯函数。
func FalsePosAsk(in FalsePosInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "判断这条规则是否在产生误报。\n\n规则名：%s\n统计窗口：%s\n",
		orNA(in.RuleName), orNA(in.Window))
	fmt.Fprintf(&b, "触发次数：%d\n建单次数：%d\n建单后未跟进次数：%d\n",
		in.Triggered, in.TicketN, in.Ignored)
	if in.RuleNote != "" {
		fmt.Fprintf(&b, "\n规则说明：%s\n", truncateRunes(in.RuleNote, 500))
	}
	// 把"样本太少"直接摆出来：不摆的话模型会拿 2 次触发判误报。
	if in.Triggered < 5 {
		fmt.Fprintf(&b, "\n⚠️ 本窗口只触发了 %d 次 —— 样本太少，不建议判误报。\n", in.Triggered)
	}
	return b.String()
}

// GenerateFalsePositive US-806。
func (s *Service) GenerateFalsePositive(ctx context.Context, in FalsePosInput) (string, error) {
	req := genRequest{
		kind:   KindFalsePositive,
		system: falsePosSystem,
		ask:    FalsePosAsk(in),
		inputs: Payload{"rule_name": in.RuleName, "triggered": in.Triggered,
			"ticket_n": in.TicketN, "ignored": in.Ignored, "window": in.Window},
	}
	gen, err := runGenerate(ctx, s.gen, req)
	if err != nil {
		return "", err
	}
	if str(gen.Payload, "rule_name") == "" {
		gen.Payload["rule_name"] = in.RuleName
	}
	// 样本太少时**拒绝**误报结论：prompt 里写了，但这是本项目最容易被
	// "看起来很有道理的一段话"说服的地方 —— 2 次触发、0 次跟进，
	// 比例上是 100% 没跟进，而它什么都说明不了。
	if in.Triggered < 5 && truthy(gen.Payload["false_positive"]) {
		return "", fmt.Errorf("触发次数只有 %d 次，样本不足，不接受误报结论（比例再高也不构成证据）", in.Triggered)
	}
	return s.store.Upsert(ctx, KindFalsePositive, gen.Payload, gen.Rationale, gen.Confidence, gen.Inputs)
}

// truthy 容忍模型给 true / "true" / 1。
func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.EqualFold(strings.TrimSpace(x), "true")
	case float64:
		return x != 0
	}
	return false
}
