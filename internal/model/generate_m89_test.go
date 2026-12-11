package model

import (
	"context"
	"strings"
	"testing"
)

// ---- US-804 消歧 ----

// TestCheckChosenInCandidates 断言 chosen 必须来自候选清单。
//
// 模型自创一个 merge_key 时，值班人照它去并会并到一个不存在的实例上 ——
// 而"候选清单里没有这个 key"这件事页面上没有任何提示。
func TestCheckChosenInCandidates(t *testing.T) {
	cands := []Candidate{{Key: "dep:pg-1"}, {Key: "node:10.0.0.1"}}

	if err := checkChosenInCandidates(Payload{"chosen": "dep:pg-1"}, cands); err != nil {
		t.Errorf("清单内的 key 应通过，实际 %v", err)
	}
	if err := checkChosenInCandidates(Payload{"chosen": "dep:不存在"}, cands); err == nil {
		t.Error("清单外的 key 必须被拒（会让人并到一个不存在的实例上）")
	}
	// 允许留空：prompt 明说了"分不出来就说明"，硬要求一个值会逼模型瞎选。
	if err := checkChosenInCandidates(Payload{}, cands); err != nil {
		t.Errorf("chosen 留空应被接受（硬要求会逼模型瞎选），实际 %v", err)
	}
	// 序号写法要归一成 key：页面与后续处理只用一种表示。
	p := Payload{"chosen": "2"}
	if err := checkChosenInCandidates(p, cands); err != nil {
		t.Fatalf("序号写法应被接受，实际 %v", err)
	}
	if p["chosen"] != "node:10.0.0.1" {
		t.Errorf("序号应归一成 key，实际 %v", p["chosen"])
	}
	// 没有候选时不该报错（那种情况本就该由模型说明"分不出来"）。
	if err := checkChosenInCandidates(Payload{"chosen": "x"}, nil); err != nil {
		t.Errorf("无候选时不应报错，实际 %v", err)
	}
}

// TestDisambigPayloadNeedsTicketID 断言 ticket_id 必定落在 payload 里。
//
// 没有它这条建议不知道该挂在谁身上，也没法落 target ——
// 去重会退化成"所有消歧建议互相取代"（迁移 0054 的部分唯一索引按 (kind,target)）。
func TestDisambigPayloadNeedsTicketID(t *testing.T) {
	if got := Target(KindDisambiguation, Payload{"ticket_id": "t1"}); got != "t1" {
		t.Errorf("消歧的 target 应为 ticket_id，实际 %q", got)
	}
}

// ---- US-805 verdict 处置 ----

// TestRealIncidentNeverSuggestsSilence 是本项最重要的一条断言。
//
// verdict=real_incident 意味着"确实有影响"，此时建议加静默等于
// **把正在烧的火压掉**。prompt 里写了，但模型被"降低噪音"的话术
// 带偏时照样会给出它，所以必须有硬拦。
func TestRealIncidentNeverSuggestsSilence(t *testing.T) {
	svc := &Service{gen: &fakeGen{out: `{"payload":{"ticket_id":"t","action":"add_silence",
		"rule_name":"r1","reason":"降噪"},"rationale":"r"}`}}
	_, err := svc.GenerateVerdictAction(context.Background(), VerdictInput{
		TicketID:  "t",
		Verdict:   "real_incident",
		RuleNames: []string{"r1"},
	})
	if err == nil {
		t.Fatal("verdict=real_incident 时建议加静默必须被拒：\n" +
			"那会把正在发生的故障压掉，而「压掉了」这件事本身很难被发现")
	}
}

// TestVerdictRuleNameMustBeKnown 断言自创的规则名被拒。
//
// 自创的 rule_name 会写进静默表的 rule_name，而那条静默**永远不命中** ——
// 页面上"静默加上了"，实际什么也没压住。
func TestVerdictRuleNameMustBeKnown(t *testing.T) {
	svc := &Service{gen: &fakeGen{out: `{"payload":{"ticket_id":"t","action":"add_silence",
		"rule_name":"编的规则"},"rationale":"r"}`}}
	_, err := svc.GenerateVerdictAction(context.Background(), VerdictInput{
		TicketID:  "t",
		Verdict:   "threshold",
		RuleNames: []string{"r1", "r2"},
	})
	if err == nil {
		t.Fatal("规则名不在本单告警里时必须被拒（自创的规则名会让处置落空）")
	}
}

// TestVerdictPromptCoversThreeVerdicts 断言 prompt 写清了三档 verdict 的处置方向。
//
// data_missing 那一档最容易被漏：模型会"顺手"给出一个动作，
// 而信息不足时压掉告警是最坏的选择。
func TestVerdictPromptCoversThreeVerdicts(t *testing.T) {
	for _, want := range []string{"threshold", "data_missing", "real_incident"} {
		if !strings.Contains(verdictSystem, want) {
			t.Errorf("verdict prompt 缺 %s 档的处置说明", want)
		}
	}
	// data_missing 必须明说"不要选 add_silence"。
	i := strings.Index(verdictSystem, "data_missing")
	if i < 0 || !strings.Contains(verdictSystem[i:i+200], "不要") {
		t.Error("data_missing 档必须明说不要加静默：信息不足时压掉告警是最坏的选择")
	}
}

// ---- US-806 误报识别 ----

// TestSmallSampleRejectsFalsePositive 断言样本太少时不接受误报结论。
//
// 2 次触发、0 次跟进，比例上是"100% 没跟进"，而它什么都说明不了。
// 这是本项目最容易被"看起来很有道理的一段话"说服的地方。
func TestSmallSampleRejectsFalsePositive(t *testing.T) {
	svc := &Service{gen: &fakeGen{out: `{"payload":{"rule_name":"r1","false_positive":true,
		"suggested_action":"add_silence","why":"4 次触发 4 次没人跟进"},"rationale":"r"}`}}
	_, err := svc.GenerateFalsePositive(context.Background(), FalsePosInput{
		RuleName: "r1", Triggered: 4, TicketN: 4, Ignored: 4, Window: "最近 7 天",
	})
	if err == nil {
		t.Fatal("触发次数 < 5 时误报结论必须被拒：比例再高也不构成证据")
	}
}

// TestFalsePosAskFlagsSmallSample 断言 prompt 里把"样本太少"直接摆出来。
//
// 不摆的话模型会拿 2 次触发判误报 —— 而它**看起来很有道理**
// （"本窗口触发 2 次，0 次跟进"），比瞎猜更难被识破。
func TestFalsePosAskFlagsSmallSample(t *testing.T) {
	ask := FalsePosAsk(FalsePosInput{RuleName: "r", Triggered: 2, Window: "最近 1 小时"})
	if !strings.Contains(ask, "样本太少") {
		t.Error("触发次数少时 prompt 必须明说样本太少（否则模型会拿 2 次判误报）")
	}
	// 样本够时不该出现这句（否则会把正常判断也吓退）。
	ask2 := FalsePosAsk(FalsePosInput{RuleName: "r", Triggered: 50, Window: "最近 7 天"})
	if strings.Contains(ask2, "样本太少") {
		t.Error("样本充足时不应提示样本太少")
	}
}

// ---- US-807 边挖掘 ----

// TestCheckEdgeRejectsSelfLoopAndDup 断言自环与重复边被拒。
//
// 自环的后果不是"错的边"，而是 **Depth 递归走不出来**（树上会转圈）——
// 比一条错误的边危险得多。重复边则在采纳时撞唯一约束，
// 也就是说报错发生在用户点了按钮之后。
func TestCheckEdgeRejectsSelfLoopAndDup(t *testing.T) {
	in := EdgeInput{
		ClassIDs: []string{"node", "service"},
		Existing: []string{"node>service"},
	}
	if err := checkEdge(Payload{"from": "node", "to": "node", "kind": "causes"}, in); err == nil {
		t.Error("自环必须被拒：Depth 递归会走不出来")
	}
	if err := checkEdge(Payload{"from": "node", "to": "service", "kind": "causes"}, in); err == nil {
		t.Error("重复边必须被拒：采纳时会撞唯一约束，报错在用户点按钮之后")
	}
	if err := checkEdge(Payload{"from": "node", "to": "k8s", "kind": "causes"}, in); err == nil {
		t.Error("自创类别必须被拒：会撞 fault_edges 外键")
	}
	if err := checkEdge(Payload{"from": "node", "to": "service", "kind": "whatever"}, in); err == nil {
		t.Error("kind 越界必须被拒（fault_edges 的 CHECK 只允许 causes/suppresses）")
	}
	// 合法的新边要放行。
	if err := checkEdge(Payload{"from": "service", "to": "node", "kind": "causes"}, in); err != nil {
		t.Errorf("合法新边应通过，实际 %v", err)
	}
}

// TestEdgeAskMentionsDirection 断言 prompt 要求说明方向依据。
//
// 共现是必要不充分：两条规则同时出现推不出谁是因。
// prompt 不点明的话模型会把共现当因果，产出方向随机（或总是 A→B）的边。
func TestEdgeAskMentionsDirection(t *testing.T) {
	ask := EdgeAsk(EdgeInput{
		ClassIDs: []string{"node", "service"},
		CoOccur:  []ClassPair{{From: "node", To: "service", Count: 10, FromFirst: 9}},
	})
	if !strings.Contains(ask, "先出现") {
		t.Error("边挖掘 prompt 必须把「谁先出现」的计数给模型：\n" +
			"共现没有方向性，时间先后的顺序才有 —— 不给它，模型只能按字母序或随意定方向")
	}
}

// TestSortClassPairsIsStable 断言排序稳定。
func TestSortClassPairsIsStable(t *testing.T) {
	in := []ClassPair{
		{From: "b", To: "a", Count: 5},
		{From: "a", To: "b", Count: 5},
		{From: "c", To: "d", Count: 9},
	}
	got := SortClassPairs(in)
	if got[0].From != "c" {
		t.Fatalf("次数降序失败：%v", got)
	}
	if got[1].From != "a" || got[2].From != "b" {
		t.Errorf("同次数应按 from 定序，实际 %v", got)
	}
	if in[0].From != "b" {
		t.Error("不应修改入参切片")
	}
}

// ---- US-808 边置信度（派生值） ----

// TestComputeEdgeConfidenceNoSampleIsNotSuspicious 是本项最关键的一条口径。
//
// 无样本时必须 **Suspicious=false**：存疑是对"这条边有问题"的判断，
// 而没数据什么都没判断。标成存疑会让运维去查一条根本没问题的边。
// 与 US-702 的「暂无标记 ≠ 0%」同一口径。
func TestComputeEdgeConfidenceNoSampleIsNotSuspicious(t *testing.T) {
	c := ComputeEdgeConfidence("node", "service", 0, 0)
	if c.Suspicious {
		t.Error("无样本不能标存疑（没数据什么都没判断）")
	}
	if c.Samples != 0 || c.Score != 0 {
		t.Errorf("无样本时 Samples/Score 应为 0，实际 %d/%f", c.Samples, c.Score)
	}
	if !strings.Contains(c.Note, "暂无") {
		t.Errorf("无样本时说明必须明说「没数据」，实际 %q", c.Note)
	}
}

// TestComputeEdgeConfidenceLowSampleIsSuspicious 断言样本极少时标存疑，
// **但分数照算**。
//
// 只显示 100% 会让人以为它很可靠；而"样本不足"这个事实必须同时出现。
func TestComputeEdgeConfidenceLowSampleIsSuspicious(t *testing.T) {
	c := ComputeEdgeConfidence("node", "service", 1, 0)
	if !c.Suspicious {
		t.Error("样本不足（1 条）必须标存疑：3 条里 3 条采纳也是 100%，那不是证据")
	}
	if c.Score != 1.0 {
		t.Errorf("分数应照算（1/1=1.0），实际 %f —— 页面要同时显示比例与样本量", c.Score)
	}
	if !strings.Contains(c.Note, "样本不足") {
		t.Errorf("说明里必须写「样本不足」，实际 %q", c.Note)
	}
}

// TestComputeEdgeConfidenceLowScoreIsSuspicious 断言样本够但表现差要标存疑。
func TestComputeEdgeConfidenceLowScoreIsSuspicious(t *testing.T) {
	c := ComputeEdgeConfidence("node", "service", 2, 8) // 20%
	if !c.Suspicious {
		t.Error("样本够但采纳率低必须标存疑")
	}
	if c.Score != 0.2 {
		t.Errorf("分数应为 0.2，实际 %f", c.Score)
	}
	// 样本够 + 表现好 → 不存疑。
	ok := ComputeEdgeConfidence("node", "service", 8, 2) // 80%
	if ok.Suspicious {
		t.Errorf("样本够且表现好不应标存疑，说明为 %q", ok.Note)
	}
}

// TestEdgeConfidenceIsDerivedNotStored 断言**没有** fault_edges.confidence 列。
//
// 置信度是派生值（PRD 原文："由采纳/驳回与 verdict 统计得出"）。
// 落一列就是同一件事存两份，必然漂移 —— 表现是"页面显示的置信度
// 与它据以计算的统计对不上"，两个数单看都对，没人知道该信哪个。
// 与 US-603 维度集只读同一口径。
//
// 扫**全部迁移**而不是只扫某个文件：按文件名找太脆 ——
// 下一个人把列加在 0060 里，只扫 0053 的断言照样绿。
func TestEdgeConfidenceIsDerivedNotStored(t *testing.T) {
	names, err := readMigrationNames()
	if err != nil {
		t.Fatalf("列举迁移失败: %v", err)
	}
	if len(names) == 0 {
		t.Fatal("没读到任何迁移文件 —— 路径写错了，这个断言等于没跑")
	}
	for _, name := range names {
		s := mustReadAndStripSQL(t, "../platform/db/migrations/"+name)
		if strings.Contains(s, "ADD COLUMN") && strings.Contains(s, "confidence") {
			t.Errorf("迁移 %s 给某表加了 confidence 列：\n"+
				"若这是边置信度，请改成派生计算（见 ComputeEdgeConfidence）——"+
				"落列=同一件事存两份、必然漂移", name)
		}
	}
}

// ---- US-809 跨单合并 ----

// TestCrossMergeOverridesIDsFromInput 断言 id 以入参为准，不信模型的抄写。
//
// 模型抄错/写反 id 时，页面会给出一行指向错误对象的合并建议 ——
// 点开发现说的是别的事，而"抄错 id"这件事没有任何提示。
func TestCrossMergeOverridesIDsFromInput(t *testing.T) {
	// 模型把两个 id 写反了。
	p := Payload{"ticket_id": "B", "other_ticket_id": "A", "same_incident": true}
	ForceCrossMergeIDs(p, "A", "B")
	if p["ticket_id"] != "A" || p["other_ticket_id"] != "B" {
		t.Fatalf("id 必须以入参为准（模型抄反了不能信），实际 %v", p)
	}
	// 模型完全没给 id 时也要补上（否则 target 取不出来，落库会失败）。
	p2 := Payload{"same_incident": true}
	ForceCrossMergeIDs(p2, "A", "B")
	if p2["ticket_id"] != "A" || p2["other_ticket_id"] != "B" {
		t.Fatalf("模型没给 id 时必须补齐，实际 %v", p2)
	}
}

// TestCrossMergeRejectsSelfMerge 断言同一张单不能与自己合并。
func TestCrossMergeRejectsSelfMerge(t *testing.T) {
	svc := &Service{gen: &fakeGen{out: `{"payload":{"same_incident":true},"rationale":"r"}`}}
	if _, err := svc.GenerateCrossMerge(context.Background(),
		CrossMergeInput{TicketID: "A", OtherTicketID: "A"}); err == nil {
		t.Error("同一张单不能与自己合并（other_ticket_id == ticket_id）")
	}
	if _, err := svc.GenerateCrossMerge(context.Background(),
		CrossMergeInput{TicketID: "A", OtherTicketID: ""}); err == nil {
		t.Error("other_ticket_id 为空必须被拒（不知道跟谁合并）")
	}
}

// TestCrossMergePromptSaysFalseIsValuable 断言 prompt 明说"判不同也是有价值的结论"。
//
// 不说的后果：模型倾向于给出一个建议（"总得说点什么"），
// 于是它会把两张无关的单说成同一次 —— 而合并决策属于禁区，
// 人的判断会被这个错误的倾向带偏。
func TestCrossMergePromptSaysFalseIsValuable(t *testing.T) {
	if !strings.Contains(crossMergeSystem, "也是有价值") {
		t.Error("跨单合并 prompt 必须明说「判不同也是有价值的结论」：\n" +
			"否则模型倾向硬给一个建议，把无关的单说成同一次")
	}
}

// TestAdoptionOfAllEightKinds 是全包的收口断言：
// **八类建议**都必须能算出采纳方式，且只有配置类可能拿到一键采纳。
func TestAdoptionOfAllEightKinds(t *testing.T) {
	perfect := Agreement{Accepted: 100, Decided: 100, Rate: 1.0}
	got := map[Kind]Adoption{}
	for _, k := range AllKinds() {
		got[k] = AdoptionFor(k, "", perfect)
	}
	// 只有这三类可以一键采纳（PRD §六.5 阶段二 + EffectConfig）。
	for _, k := range []Kind{KindPlaybookDraft, KindRuleMapping, KindBranchCondition} {
		if got[k] != AdoptionOneClick {
			t.Errorf("%s 在两道门都过时应可一键采纳，实际 %s", k, got[k])
		}
	}
	// 其余五类必须永不自动。
	for _, k := range []Kind{KindDisambiguation, KindVerdictAction,
		KindFalsePositive, KindEdgeMining, KindCrossIncidentMerge} {
		if got[k] != AdoptionNever {
			t.Errorf("%s 必须永不自动，实际 %s", k, got[k])
		}
	}
	// 兜底：任何一类都不该是"影子之外还能自动"的其它值。
	for k, a := range got {
		if a != AdoptionOneClick && a != AdoptionNever && a != AdoptionShadow {
			t.Errorf("%s 的采纳方式 %q 不在值域内", k, a)
		}
	}
}
