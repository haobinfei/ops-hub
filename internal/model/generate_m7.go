package model

// M7 的三个生成器：US-801 / US-802 / US-803。
//
// 三者的 prompt 与输入组装各不相同，但都走 runGenerate 那条共用路径。
// 输入组装全部是**纯函数**（拿现成数据拼字符串），所以可单测；
// 只有"从库里取数据"这一步在 core 侧完成。

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// ---------- US-801：playbook 初稿 ----------

// playbookSystem 是 US-801 的输出契约。
//
// 与 rca.ValidatePlaybook 的必填项对齐（name / body）——
// 不对齐的话生成的稿子连入库都过不了，而"生成了一条用不了的草稿"
// 在页面上看起来跟正常的一样。
const playbookSystem = `你在运维平台里为故障排查手册写初稿。读者是正在处理故障的值班工程师，他只有几十秒。

只输出一个 JSON 对象，不要 markdown 代码块，不要 JSON 以外的任何文字：
{"payload": {"name": "手册名（唯一，≤40 字，要能一眼看出管什么故障）",
             "body": "排查手册正文，markdown；写清判据、要看的指标/日志、先做什么后做什么",
             "match_pattern": "可选：匹配哪些告警规则名的正则；拿不准就留空",
             "depends_on": "可选：依赖补齐，逗号分隔；只能填下面「支持的组件」里列出的",
             "priority": 10},
 "rationale": "为什么这么写，≤120 字",
 "confidence": 0.0~1.0}

要求：
- body 必须写**可执行**的步骤（查什么指标、看哪个日志、命令或 PromQL 形态），不要写成泛泛而谈；
- 不确定的地方写「需人工确认」，**不要编造**具体的表名、指标名、路径；
- depends_on 只能填「支持的组件」里有的；没有就留空字符串，不要硬填。`

// PlaybookInput US-801 的输入。
type PlaybookInput struct {
	ClassName     string   // 类别 id
	ClassLabel    string   // 类别中文名
	ClassDesc     string   // 类别描述
	Components    []string // 该类别下出现过的组件/服务名（历史告警里提取）
	RuleNames     []string // 该类别下出现过的规则名（给模型当语境）
	SupportedDeps []string // 支持的依赖组件（depends_on 的值域约束）
}

// PlaybookAsk 拼 US-801 的提问。纯函数，可单测。
func PlaybookAsk(in PlaybookInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "为该类别写一份排查手册初稿。\n\n类别：%s（id=%s）\n", orNA(in.ClassLabel), orNA(in.ClassName))
	if in.ClassDesc != "" {
		fmt.Fprintf(&b, "类别描述：%s\n", in.ClassDesc)
	}
	if len(in.RuleNames) > 0 {
		fmt.Fprintf(&b, "\n该类别下出现过的告警规则（最多列 30 条）：\n%s\n", bullet(in.RuleNames, 30))
	}
	if len(in.Components) > 0 {
		fmt.Fprintf(&b, "\n历史上这些组件出现过该类别的问题：%s\n", strings.Join(capList(in.Components, 20), "、"))
	}
	if len(in.SupportedDeps) > 0 {
		fmt.Fprintf(&b, "\n支持的组件（depends_on 只能从这里选）：%s\n", strings.Join(in.SupportedDeps, "、"))
	} else {
		b.WriteString("\n（本环境未配置依赖组件清单，depends_on 一律留空）\n")
	}
	return b.String()
}

// GeneratePlaybook US-801：生成一份 playbook 初稿建议。
func (s *Service) GeneratePlaybook(ctx context.Context, in PlaybookInput) (string, error) {
	req := genRequest{
		kind:   KindPlaybookDraft,
		system: playbookSystem,
		ask:    PlaybookAsk(in),
		inputs: PlaybookSnapshot(in),
	}
	gen, err := runGenerate(ctx, s.gen, req)
	if err != nil {
		return "", err
	}
	return s.store.Upsert(ctx, KindPlaybookDraft, gen.Payload, gen.Rationale, gen.Confidence, gen.Inputs)
}

// PlaybookSnapshot 冻结输入快照（不含 SupportedDeps 的值域本身 ——
// 那随配置变化，记下来会让复盘时误以为当时只能选这些）。
func PlaybookSnapshot(in PlaybookInput) Payload {
	return Payload{
		"class":      in.ClassName,
		"rule_names": capList(in.RuleNames, 50),
		"components": capList(in.Components, 50),
	}
}

// ---------- US-802：规则 → 类别映射建议 ----------

const ruleMapSystem = `你在运维平台里给告警规则归类。平台的故障树有若干「故障类别」（如 节点/控制面/依赖/服务/流量），每条告警规则要映射到一个类别。

只输出一个 JSON 对象，不要 markdown 代码块，不要 JSON 以外的任何文字：
{"payload": {"pattern": "glob 模式（用 * 通配，比规则名更宽一些，覆盖同族的规则）",
             "class": "类别 id，必须从「可选类别」里选",
             "notify": "ticket | evidence 二选一"},
 "rationale": "为什么归到这一类、为什么这个 notify，≤120 字",
 "confidence": 0.0~1.0}

两个 notify 的含义（必须选对，选错直接影响值班人被不被叫起来）：
- ticket：立刻建单并通知，用于「系统确实在烧」的故障；
- evidence：只作为证据记录，不叫人，用于「很可能只是别人的后果」的症状。
（没有第三种。旧版的 page 已删除：它与 ticket 在建单层行为完全一样。）

要求：
- class 必须是「可选类别」里列出的 id，**不能自创**；
- pattern 用 glob（* 通配），不要写成正则；
- 归不准就填 confidence 低一些，**不要瞎选一个 class**。`

// RuleMapInput US-802 的输入。
type RuleMapInput struct {
	RuleName    string   // 规则名
	RuleExpr    string   // 规则的 PromQL 表达式（可能为空）
	RuleNote    string   // 规则说明（可能为空）
	ClassIDs    []string // 可选类别 id
	ClassLabels []string // 对应的中文名（与 ClassIDs 一一对应）
	// 已有映射里同前缀的 pattern（给模型看"别人怎么归的"）。
	ExistingPatterns []string
}

// RuleMapAsk 拼 US-802 的提问。纯函数。
func RuleMapAsk(in RuleMapInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "给下面这条告警规则归类。\n\n规则名：%s\n", orNA(in.RuleName))
	if in.RuleExpr != "" {
		fmt.Fprintf(&b, "表达式：%s\n", in.RuleExpr)
	}
	if in.RuleNote != "" {
		fmt.Fprintf(&b, "规则说明：%s\n", in.RuleNote)
	} else {
		b.WriteString("规则说明：（没有）\n")
	}
	// 类别清单必须带 id，且强调"不能自创" —— 自创的 id 会写进
	// fault_rule_map 的外键，采纳时报错；而报错发生在"点采纳"那一刻。
	if len(in.ClassIDs) > 0 {
		b.WriteString("\n可选类别（只能选这些 id）：\n")
		for i, id := range in.ClassIDs {
			label := ""
			if i < len(in.ClassLabels) {
				label = in.ClassLabels[i]
			}
			fmt.Fprintf(&b, "  %s = %s\n", id, orNA(label))
		}
	}
	if len(in.ExistingPatterns) > 0 {
		fmt.Fprintf(&b, "\n已有的一些映射模式（参考它们的分辨率）：\n%s\n",
			bullet(in.ExistingPatterns, 20))
	}
	return b.String()
}

// GenerateRuleMapping US-802。
func (s *Service) GenerateRuleMapping(ctx context.Context, in RuleMapInput) (string, error) {
	req := genRequest{
		kind:   KindRuleMapping,
		system: ruleMapSystem,
		ask:    RuleMapAsk(in),
		inputs: Payload{"rule_name": in.RuleName, "rule_expr": in.RuleExpr,
			"class_ids": in.ClassIDs},
	}
	gen, err := runGenerate(ctx, s.gen, req)
	if err != nil {
		return "", err
	}
	// 类别合法性只能在这里再拦一次：prompt 里写了"不能自创"，
	// 但模型照样可能给一个不存在的 id。不拦的话它会写进
	// fault_rule_map 的外键，**采纳时报错** —— 而用户已经点了按钮。
	if ids := strSet(in.ClassIDs); len(ids) > 0 {
		if c := str(gen.Payload, "class"); c != "" {
			if _, ok := ids[c]; !ok {
				return "", fmt.Errorf("模型建议的类别 %q 不在可选清单里（不允许自创类别）", c)
			}
		}
	}
	return s.store.Upsert(ctx, KindRuleMapping, gen.Payload, gen.Rationale, gen.Confidence, gen.Inputs)
}

// ---------- US-803：分支条件建议 ----------

const branchSystem = `你在运维平台里为「故障类别分支」写条件建议。分支是给某个故障类别加一道「与门」：只有同时满足条件时，这条告警才归到这个类别。

只输出一个 JSON 对象，不要 markdown 代码块，不要 JSON 以外的任何文字：
{"payload": {"fault_class": "类别 id",
             "conditions": {"all": [ {"rule": "glob 模式"} 或 {"metric": "指标名", "gt": 0.9} 或 {"patterns": ["a","b"]} ], "unless": []},
             "runbook": "命中后建议做什么，≤200 字"},
 "rationale": "为什么加这道门、基于哪些历史共现，≤120 字",
 "confidence": 0.0~1.0}

条件形态（all 是数组，全部满足才算命中）：
- {"rule": "serving*"}                —— 规则名匹配
- {"metric": "error_rate", "gt": 0.5} —— 指标大于阈值（也有 lt）
- {"patterns": ["a","b"]}             —— 任一规则名匹配

要求：
- all 至少一项，**不能为空数组**（空数组会被求值侧判为非法，分支永远不命中）；
- 用 gt 时**必须给数值**，缺阈值的条件同样会被判非法；
- 条件要**基于下面给出的历史共现**，不要凭空发明指标名；
- 拿不准就少加条件（宁可宽松），并降低 confidence。`

// BranchInput US-803 的输入。
type BranchInput struct {
	ClassID    string
	ClassLabel string
	// CoOccur 是历史共现统计：与这个类别同时出现的规则名及次数。
	CoOccur []CoOccurStat
	// ExistingBranches 已有分支的 id（避免重复建议同一道门）。
	ExistingBranches []string
}

// CoOccurStat 一条共现统计。
type CoOccurStat struct {
	RuleName string
	Count    int
}

// BranchAsk 拼 US-803 的提问。纯函数。
func BranchAsk(in BranchInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "为类别 %s（id=%s）建议一道「与门」条件。\n\n",
		orNA(in.ClassLabel), orNA(in.ClassID))
	if len(in.CoOccur) > 0 {
		b.WriteString("历史上与这个类别**同时出现**的规则名（按共现次数排序）：\n")
		for i, c := range in.CoOccur {
			if i >= 20 {
				break
			}
			fmt.Fprintf(&b, "  %s（共现 %d 次）\n", c.RuleName, c.Count)
		}
	} else {
		b.WriteString("（没有可用的历史共现数据）\n")
	}
	if len(in.ExistingBranches) > 0 {
		fmt.Fprintf(&b, "\n已经有这些分支了，不要重复建议：%s\n",
			strings.Join(in.ExistingBranches, "、"))
	}
	return b.String()
}

// GenerateBranch US-803。
func (s *Service) GenerateBranch(ctx context.Context, in BranchInput) (string, error) {
	req := genRequest{
		kind:   KindBranchCondition,
		system: branchSystem,
		ask:    BranchAsk(in),
		inputs: Payload{"class": in.ClassID, "co_occur": coOccurSnapshot(in.CoOccur)},
	}
	gen, err := runGenerate(ctx, s.gen, req)
	if err != nil {
		return "", err
	}
	// 「不能为空数组」这条 prompt 里写了，但空 all 会被求值侧静默 continue
	// （分支永远不命中，与"这次故障确实不是这一类"完全同形），
	// 所以生成侧必须硬拦一次 —— ValidatePayload 只看字段在不在，不看数组空不空。
	if err := requireNonEmptyAll(gen.Payload); err != nil {
		return "", err
	}
	return s.store.Upsert(ctx, KindBranchCondition, gen.Payload, gen.Rationale, gen.Confidence, gen.Inputs)
}

// requireNonEmptyAll 检查 conditions.all 非空。
//
// 这是 US-803 唯一会静默失效的地方：空的 all 存进 fault_branches 后，
// Evaluate 解析失败 → continue → 该分支永不命中。页面上它显示为一条
// 正常的分支（有 id、有类别、有 runbook），而它一次都不会生效。
func requireNonEmptyAll(p Payload) error {
	cond, ok := p["conditions"]
	if !ok {
		return fmt.Errorf("分支建议缺 conditions")
	}
	m, ok := cond.(map[string]any)
	if !ok {
		return fmt.Errorf("分支建议的 conditions 必须是对象")
	}
	all, ok := m["all"].([]any)
	if !ok {
		return fmt.Errorf("分支建议的 conditions.all 必须是数组")
	}
	if len(all) == 0 {
		return fmt.Errorf("分支建议的 conditions.all 不能为空数组：" +
			"空 all 会被求值侧判为非法并静默跳过，分支永远不命中")
	}
	// 每个条件至少要有一个可辨识的字段。
	for i, it := range all {
		obj, ok := it.(map[string]any)
		if !ok {
			return fmt.Errorf("conditions.all[%d] 必须是对象", i)
		}
		if _, hasRule := obj["rule"]; hasRule {
			continue
		}
		if _, hasPatterns := obj["patterns"]; hasPatterns {
			continue
		}
		// metric 条件必须带阈值，否则同样被判非法。
		if _, hasMetric := obj["metric"]; hasMetric {
			if _, hasGt := obj["gt"]; hasGt {
				continue
			}
			if _, hasLt := obj["lt"]; hasLt {
				continue
			}
			return fmt.Errorf("conditions.all[%d] 是 metric 条件但没给 gt/lt 阈值："+
				"缺阈值的条件会被求值侧判为非法并静默跳过", i)
		}
		return fmt.Errorf("conditions.all[%d] 既没有 rule/patterns 也没有 metric", i)
	}
	return nil
}

// ---------- 小工具 ----------

func orNA(s string) string {
	if strings.TrimSpace(s) == "" {
		return "（未知）"
	}
	return s
}

// bullet 生成缩进列表，最多 n 条（超出时写明"还有 N 条"）——
// 静默截断会让模型以为清单就这些，从而低估这一类的范围。
func bullet(items []string, n int) string {
	var b strings.Builder
	for i, s := range items {
		if i >= n {
			fmt.Fprintf(&b, "  …（还有 %d 条未列出）\n", len(items)-n)
			break
		}
		fmt.Fprintf(&b, "  - %s\n", s)
	}
	return b.String()
}

// capList 截断列表（用于快照与提问，不改变原切片）。
func capList(items []string, n int) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if strings.TrimSpace(s) == "" {
			continue
		}
		out = append(out, s)
		if len(out) >= n {
			break
		}
	}
	return out
}

func coOccurSnapshot(in []CoOccurStat) []map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, c := range in {
		out = append(out, map[string]any{"rule": c.RuleName, "count": c.Count})
	}
	return out
}

// SortCoOccur 按次数降序（同次数按名字，保证**顺序稳定**）。
//
// 不稳定排序会让 prompt 每次不一样，模型给出的建议随之抖动 ——
// 而"同一份历史数据每次生成不同的建议"看起来像模型不稳定，
// 实际是排序没定序。
func SortCoOccur(in []CoOccurStat) []CoOccurStat {
	out := append([]CoOccurStat(nil), in...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].RuleName < out[j].RuleName
	})
	return out
}

func strSet(in []string) map[string]struct{} {
	out := make(map[string]struct{}, len(in))
	for _, s := range in {
		out[s] = struct{}{}
	}
	return out
}
