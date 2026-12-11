package model

// M9 树自进化：US-807（边挖掘）/ US-808（边置信度）/ US-809（跨单合并建议）。
//
// 三者的共同基础是**已有的处置历史**：采纳/驳回的建议、verdict 分布、
// 已采纳的 root_cause。没有这些数据时 M9 只能搭架子 —— 见 Confidence 的注释。

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// ---------- US-807：因果边 / 抑制边挖掘 ----------

const edgeSystem = `你在运维平台里从历史故障数据里挖掘「因果边」。树上的因果边表示"A 类故障会导致 B 类故障"，它被用于：判断一条告警是不是别人的后果、判断抑制边、判断两个实例能不能合并。

只输出一个 JSON 对象，不要 markdown 代码块，不要 JSON 以外的任何文字：
{"payload": {"from": "上游类别 id", "to": "下游类别 id",
             "kind": "causes | suppresses",
             "evidence": "支撑这条边的具体数据（共现次数、时间先后、哪几张单的 root_cause 支持），≤150 字"},
 "rationale": "总体说明，≤150 字",
 "confidence": 0.0~1.0}

要求：
- from / to 必须是「已有类别」里列出的 id，**不能自创**；
- 边必须**有方向**，且依据里要说明为什么是这个方向 ——
  两条规则同时出现不能推出谁是因（共现是必要不充分）；时间先后的**顺序**
  才有方向性信息，要把它写出来；
- 已有边不要重复建议（下面会列出）；
- 拿不准就给低 confidence，**不要为了凑一条边而编因果**。`

// EdgeInput US-807 的输入。
type EdgeInput struct {
	// ClassIDs / ClassLabels 已有类别（值域约束）。
	ClassIDs    []string
	ClassLabels []string
	// Existing 已有边（"from>to" 形式），避免重复建议。
	Existing []string
	// CoOccur 类别共现统计（同一实例/时间窗内一起出现的类别对及次数）。
	CoOccur []ClassPair
	// AcceptedRoots 已采纳的 root_cause 记录（人确认过的因果）。
	AcceptedRoots []AcceptedRoot
}

// ClassPair 两个类别共现的统计。
type ClassPair struct {
	From  string
	To    string
	Count int
	// FromFirst 其中 From 的告警**先**出现的次数。方向性的唯一依据。
	FromFirst int
}

// AcceptedRoot 一条已采纳的根因记录。
type AcceptedRoot struct {
	TicketID string
	// RootClass / SymptomClass 人确认的根因类别与症状类别。
	RootClass    string
	SymptomClass string
	// Note 采纳的结论摘要。
	Note string
}

// EdgeAsk 拼 US-807 的提问。纯函数。
func EdgeAsk(in EdgeInput) string {
	var b strings.Builder
	b.WriteString("从下面的历史数据里挖掘值得新增的因果边。\n")
	if len(in.ClassIDs) > 0 {
		b.WriteString("\n已有类别（from/to 只能选这些）：\n")
		for i, id := range in.ClassIDs {
			label := ""
			if i < len(in.ClassLabels) {
				label = in.ClassLabels[i]
			}
			fmt.Fprintf(&b, "  %s = %s\n", id, orNA(label))
		}
	}
	if len(in.Existing) > 0 {
		fmt.Fprintf(&b, "\n已有边（不要重复建议）：%s\n", strings.Join(capList(in.Existing, 40), "、"))
	}
	if len(in.CoOccur) > 0 {
		b.WriteString("\n类别共现统计（共现次数 / 其中 from 先出现的次数）：\n")
		for i, p := range in.CoOccur {
			if i >= 20 {
				fmt.Fprintf(&b, "  …（还有 %d 对未列出）\n", len(in.CoOccur)-i)
				break
			}
			fmt.Fprintf(&b, "  %s → %s：共现 %d 次，其中 %s 先出现 %d 次\n",
				p.From, p.To, p.Count, p.From, p.FromFirst)
		}
	} else {
		b.WriteString("\n（没有可用的类别共现数据）\n")
	}
	if len(in.AcceptedRoots) > 0 {
		b.WriteString("\n已采纳的根因（人确认过的因果，权重最高）：\n")
		for i, r := range in.AcceptedRoots {
			if i >= 20 {
				break
			}
			fmt.Fprintf(&b, "  单 %s：根因 %s → 症状 %s（%s）\n",
				r.TicketID, orNA(r.RootClass), orNA(r.SymptomClass), truncateRunes(r.Note, 60))
		}
	}
	return b.String()
}

// GenerateEdgeMining US-807。
func (s *Service) GenerateEdgeMining(ctx context.Context, in EdgeInput) (string, error) {
	req := genRequest{
		kind:   KindEdgeMining,
		system: edgeSystem,
		ask:    EdgeAsk(in),
		inputs: Payload{"existing": capList(in.Existing, 50),
			"co_occur": coOccurPairSnapshot(in.CoOccur), "accepted_n": len(in.AcceptedRoots)},
	}
	gen, err := runGenerate(ctx, s.gen, req)
	if err != nil {
		return "", err
	}
	// 类别与边方向的校验。三种都要拦：
	//   ① 自创类别 → 撞 fault_edges 外键，采纳时才报错
	//   ② 自环（from == to）→ 树上一条自己指向自己的边，Depth 递归会死循环
	//   ③ 重复已有边 → 采纳时报唯一约束冲突
	if err := checkEdge(gen.Payload, in); err != nil {
		return "", err
	}
	return s.store.Upsert(ctx, KindEdgeMining, gen.Payload, gen.Rationale, gen.Confidence, gen.Inputs)
}

// checkEdge 校验边的三件事。
func checkEdge(p Payload, in EdgeInput) error {
	from, to := str(p, "from"), str(p, "to")
	ids := strSet(in.ClassIDs)
	if len(ids) > 0 {
		for _, c := range []struct{ name, v string }{{"from", from}, {"to", to}} {
			if c.v == "" {
				continue
			}
			if _, ok := ids[c.v]; !ok {
				return fmt.Errorf("模型给的 %s=%q 不是已有类别（自创的类别会撞外键，采纳时才报错）", c.name, c.v)
			}
		}
	}
	if from != "" && from == to {
		return fmt.Errorf("边的两端不能是同一个类别（%s）：\n"+
			"自环会让 Depth 的递归走不出来（树上的深度计算会在这里转圈）", from)
	}
	key := from + ">" + to
	for _, e := range in.Existing {
		if e == key {
			return fmt.Errorf("这条边 %s 已经存在（重复建议会在采纳时撞唯一约束）", key)
		}
	}
	// kind 值域：fault_edges 的 CHECK 只允许 causes / suppresses。
	if k := str(p, "kind"); k != "" && k != "causes" && k != "suppresses" {
		return fmt.Errorf("边的 kind 只能是 causes / suppresses，实际 %q", k)
	}
	return nil
}

func coOccurPairSnapshot(in []ClassPair) []map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, p := range in {
		out = append(out, map[string]any{
			"from": p.From, "to": p.To, "count": p.Count, "from_first": p.FromFirst,
		})
	}
	return out
}

// SortClassPairs 按共现次数降序（同次数按 from、to 定序保证稳定）。
func SortClassPairs(in []ClassPair) []ClassPair {
	out := append([]ClassPair(nil), in...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].From != out[j].From {
			return out[i].From < out[j].From
		}
		return out[i].To < out[j].To
	})
	return out
}

// ---------- US-808：边置信度（**派生，不落列**） ----------

// EdgeConfidence 一条边的置信度。
//
// ⚠️ 本项**刻意不加 fault_edges.confidence 列**（与 US-603 维度集只读同一口径）。
// 理由：置信度的定义是"由采纳/驳回与 verdict 统计得出"（PRD 原文），
// 也就是说它是**派生值**。落一列就是同一件事存两份，必然漂移 ——
// 而漂移的表现是"页面显示的置信度与它据以计算的统计对不上"，
// 两个数单看都对，没人知道该信哪个。
//
// 所以置信度由 ComputeEdgeConfidence 按需算，**输入是现成事实**：
//   - 这条边对应的建议被采纳过几次、被驳回几次（core_model_suggestions）
//   - 相关单的 verdict 分布（rca_finding）
type EdgeConfidence struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Score 0~1。
	Score float64 `json:"score"`
	// Samples 参与计算的样本数（采纳 + 驳回）。0 时 Score 无意义。
	Samples int `json:"samples"`
	// Suspicious 标记"存疑边"：有样本但表现差，或样本极少却被当成确定的边。
	Suspicious bool `json:"suspicious"`
	// Note 为什么是这个结论（页面要显示）。
	Note string `json:"note"`
}

const (
	// EdgeConfMinSamples 少于这个样本数就不给"确定"的结论。
	// 与 MinSamples 同口径：3 条里采纳 3 条不是证据。
	EdgeConfMinSamples = 5
	// EdgeConfLowScore 低于这个分数标存疑。
	EdgeConfLowScore = 0.5
)

// ComputeEdgeConfidence 由处置历史算一条边的置信度。**纯函数。**
//
// accepted / rejected 是这条边对应的建议被处置的次数。
//
// 三条口径：
//   - 无样本 → Score 0、Suspicious **false**、Note 明说"暂无数据"。
//     不能标存疑：存疑是对"这条边有问题"的判断，而没数据什么都没判断。
//     与 US-702 的「暂无标记」同一口径。
//   - 有样本但分数低 → 存疑。
//   - 样本极少（< EdgeConfMinSamples）→ 存疑但**分数照算**（页面显示两个数：
//     "采纳 1/1"与"样本不足"）。只显示 100% 会让人以为它很可靠。
func ComputeEdgeConfidence(from, to string, accepted, rejected int) EdgeConfidence {
	out := EdgeConfidence{From: from, To: to}
	total := accepted + rejected
	out.Samples = total
	if total == 0 {
		// 用中文引号：Go 字符串是双引号定界的，正文里嵌直引号会截断字面量。
		out.Note = "暂无处置数据：这条边没有被建议过，也没有被采纳或驳回（不是「存疑」，是「没数据」）"
		return out
	}
	out.Score = float64(accepted) / float64(total)
	switch {
	case total < EdgeConfMinSamples:
		out.Suspicious = true
		out.Note = fmt.Sprintf("样本不足（%d/%d 条已处置）：比例再高也不构成证据，仅供参考",
			total, EdgeConfMinSamples)
	case out.Score < EdgeConfLowScore:
		out.Suspicious = true
		out.Note = fmt.Sprintf("采纳率偏低（%d/%d）：这条边可能不成立，建议复核", accepted, total)
	default:
		out.Note = fmt.Sprintf("采纳率 %d/%d，样本充足", accepted, total)
	}
	return out
}

// ---------- US-809：跨单合并建议 ----------

const crossMergeSystem = `你在运维平台里判断两张工单是否属于「同一次故障」。平台已经有自动合并引擎，但遇到平局或跨实例时会放弃 —— 你的任务是给值班人一个倾向与依据。

只输出一个 JSON 对象，不要 markdown 代码块，不要 JSON 以外的任何文字：
{"payload": {"ticket_id": "第一张单的 id",
             "other_ticket_id": "第二张单的 id",
             "same_incident": true,
             "reason": "为什么判同/不同，必须引用具体维度与时间，≤150 字"},
 "rationale": "总体说明，≤150 字",
 "confidence": 0.0~1.0}

判断依据（按重要性）：
1. 维度是否相容：cluster / node / service / namespace 中至少一项重合，且没有互斥项；
2. 时间是否接近（同一故障窗内）；
3. 因果边方向是否合理（A 是 B 的上游）。

要求：
- 时间差很大（超过半天）或维度完全不相交时，same_incident 应为 false ——
  **判"不同"也是有价值的结论**，不要为了给建议而硬说同一次；
- 拿不准就降低 confidence，并在 reason 里说明「建议保持人工判断」。`

// CrossMergeInput US-809 的输入。
type CrossMergeInput struct {
	TicketID      string
	OtherTicketID string
	// DimsA / DimsB 两张单的维度描述。
	DimsA, DimsB string
	// CreatedA / CreatedB 创建时间（人话）。
	CreatedA, CreatedB string
	// AlertsA / AlertsB 告警摘要。
	AlertsA, AlertsB []string
	// Related 树上这两个类别之间已有的因果通路（可能为空）。
	Related string
}

// CrossMergeAsk 拼 US-809 的提问。纯函数。
func CrossMergeAsk(in CrossMergeInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "判断下面两张单是否属于同一次故障。\n\n")
	fmt.Fprintf(&b, "单 A：%s（%s）\n维度：%s\n告警：\n%s",
		orNA(in.TicketID), orNA(in.CreatedA), orNA(in.DimsA), bullet(in.AlertsA, 8))
	fmt.Fprintf(&b, "\n单 B：%s（%s）\n维度：%s\n告警：\n%s",
		orNA(in.OtherTicketID), orNA(in.CreatedB), orNA(in.DimsB), bullet(in.AlertsB, 8))
	if in.Related != "" {
		fmt.Fprintf(&b, "\n树上的因果关系：%s\n", in.Related)
	}
	// 把 id 交给 prompt 是为了让模型知道该填什么，但**校验仍以入参为准**：
	// 模型抄错 id 时，它会把两张单的 id 写反或写成一个不存在的值。
	fmt.Fprintf(&b, "\n注意：ticket_id 必须填 %s，other_ticket_id 必须填 %s。\n",
		in.TicketID, in.OtherTicketID)
	return b.String()
}

// GenerateCrossMerge US-809。
func (s *Service) GenerateCrossMerge(ctx context.Context, in CrossMergeInput) (string, error) {
	if in.OtherTicketID == "" || in.OtherTicketID == in.TicketID {
		return "", fmt.Errorf("跨单合并建议需要两张不同的单（other_ticket_id 为空或与 ticket_id 相同）")
	}
	req := genRequest{
		kind:   KindCrossIncidentMerge,
		system: crossMergeSystem,
		ask:    CrossMergeAsk(in),
		inputs: Payload{"ticket_id": in.TicketID, "other_ticket_id": in.OtherTicketID,
			"dims_a": in.DimsA, "dims_b": in.DimsB},
	}
	gen, err := runGenerate(ctx, s.gen, req)
	if err != nil {
		return "", err
	}
	// 两个 id 以**入参为准**，不信模型的抄写。
	ForceCrossMergeIDs(gen.Payload, in.TicketID, in.OtherTicketID)
	return s.store.Upsert(ctx, KindCrossIncidentMerge, gen.Payload, gen.Rationale, gen.Confidence, gen.Inputs)
}

// ForceCrossMergeIDs 把两个单 id 覆写成入参给的值。
//
// 抽成函数是为了可测：模型把两个 id 抄反时，页面会给出一行指向**错误对象**的
// 合并建议 —— 点开发现说的是别的事，而"抄错 id"这件事没有任何提示。
// 抽出来之后这条纪律就有一处实现、一处断言。
func ForceCrossMergeIDs(p Payload, ticketID, otherID string) {
	p["ticket_id"] = ticketID
	p["other_ticket_id"] = otherID
}
