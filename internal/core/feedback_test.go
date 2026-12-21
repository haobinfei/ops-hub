package core

import (
	"strings"
	"testing"
)

// ---- 无样本不得伪装成满分 ----
//
// 这是整个 US-702 最容易被写错、而且错了最坏的一处：分母为 0 时
// 顺手 return 1（"没有错误所以 100%"）。页面显示满分 → 没人去标记 →
// 引擎再错也看不见。所以这里把 nil 钉死。

func TestMergeAccuracyNoSamplesIsNilNotFull(t *testing.T) {
	a := NewMergeAccuracy(0, 0)
	if a.Rate != nil {
		t.Fatalf("无样本时 Rate 必须为 nil（不是 100%%），实际 = %v", *a.Rate)
	}
	if a.Samples != 0 || a.Wrong != 0 {
		t.Fatalf("原值应原样保留，得到 samples=%d wrong=%d", a.Samples, a.Wrong)
	}
}

func TestSilenceAccuracyNoEffectiveIsNilNotZero(t *testing.T) {
	// 注意：这里 nil 和 0 都要区分。误抑制率"没有样本"与"一条都没错"
	// 是完全不同的两件事 —— 后者是 0（很好），前者是"不知道"。
	s := NewSilenceAccuracy(0, 0, 3)
	if s.Rate != nil {
		t.Fatalf("窗口内没有生效静默时 Rate 必须为 nil，实际 = %v", *s.Rate)
	}
	// 孤儿标记数照样要露出来：删掉错静默不能顺带把标记痕迹抹掉
	if s.Orphaned != 3 {
		t.Fatalf("孤儿标记数应保留，得到 %d", s.Orphaned)
	}
}

func TestSilenceAccuracyZeroWhenNoFalseMark(t *testing.T) {
	// 有 5 条静默、一条都没被标错 → 误抑制率真的是 0，必须给出 0 而不是 nil
	s := NewSilenceAccuracy(5, 0, 0)
	if s.Rate == nil {
		t.Fatal("有样本且无错标时 Rate 不应为 nil")
	}
	if *s.Rate != 0 {
		t.Fatalf("误抑制率应为 0，得到 %v", *s.Rate)
	}
}

func TestMergeAccuracyBasic(t *testing.T) {
	cases := []struct {
		samples, wrong int
		want           float64
	}{
		{10, 0, 1.0},
		{10, 1, 0.9},
		{10, 10, 0.0},
		{4, 1, 0.75},
	}
	for _, c := range cases {
		a := NewMergeAccuracy(c.samples, c.wrong)
		if a.Rate == nil {
			t.Fatalf("samples=%d wrong=%d 不该为 nil", c.samples, c.wrong)
		}
		if diff := *a.Rate - c.want; diff > 1e-9 || diff < -1e-9 {
			t.Fatalf("samples=%d wrong=%d 准确率应为 %v，得到 %v",
				c.samples, c.wrong, c.want, *a.Rate)
		}
	}
}

// 标记数超过可并单数（单被删了、标记没撤）时不能算出负数或 >100%。
// 页面显示"合并准确率 -30%"比显示"暂无数据"更误导。
func TestMergeAccuracyClampsWhenWrongExceedsSamples(t *testing.T) {
	a := NewMergeAccuracy(3, 7)
	if a.Rate == nil {
		t.Fatal("有样本时 Rate 不应为 nil")
	}
	if *a.Rate < 0 || *a.Rate > 1 {
		t.Fatalf("准确率必须夹在 [0,1]，得到 %v", *a.Rate)
	}
	if *a.Rate != 0 {
		t.Fatalf("错标多于样本时准确率应为 0，得到 %v", *a.Rate)
	}
	// 原值不能因为夹取而失真 —— 页面要靠 Wrong>Samples 看出"数据有问题"
	if a.Wrong != 7 || a.Samples != 3 {
		t.Fatalf("原值不该被改动，得到 wrong=%d samples=%d", a.Wrong, a.Samples)
	}
}

func TestSilenceAccuracyClampsFlaggedBeyondEffective(t *testing.T) {
	s := NewSilenceAccuracy(2, 5, 0)
	if s.Rate == nil {
		t.Fatal("有样本时 Rate 不应为 nil")
	}
	if *s.Rate > 1 {
		t.Fatalf("误抑制率不该超过 100%%，得到 %v", *s.Rate)
	}
}

// ---- split_off 不算"人对引擎的判断" ----
//
// 这是本功能里第二处容易搞反的地方：拆分自动记的 split_off 如果进分子，
// 那么"运维点一次拆分"就等于"机器并错一次"，准确率被人为拉低，
// 而且拆得越多越显得机器差 —— 完全反了，拆分是人在救场，不是机器在犯错。

func TestSplitOffIsNotJudgement(t *testing.T) {
	if IsJudgementKind(FeedbackSplitOff) {
		t.Fatal("split_off 是人的指令，不能算成对引擎的判断（会把拆分算成机器并错）")
	}
	if !IsJudgementKind(FeedbackMergeWrong) || !IsJudgementKind(FeedbackNotSilence) {
		t.Fatal("merge_wrong / should_not_silence 必须算判断")
	}
	// 但它仍然是合法的 kind（写入口在拆分接口）
	if !ValidFeedbackKind(FeedbackSplitOff) {
		t.Fatal("split_off 必须是合法类型，否则拆分写不进排斥表")
	}
}

// ---- 类型归一化 ----
//
// 关键：认不出来就原样返回，绝不"猜"成一个合法值。
// 静默地把 "merge-wrong" 归一成 merge_wrong 是可以的（明确的前端写法），
// 但把 "merge_wrong " 之外的东西归成空串再当合法，会让错误标记静默落库。

func TestNormalizeFeedbackKind(t *testing.T) {
	cases := map[string]string{
		"merge_wrong":            FeedbackMergeWrong,
		"merge-wrong":            FeedbackMergeWrong,
		"  MERGE_WRONG  ":        FeedbackMergeWrong,
		"should_not_silence":     FeedbackNotSilence,
		"should-not-silence":     FeedbackNotSilence,
		"false_silence":          FeedbackNotSilence,
		"split":                  FeedbackSplitOff,
		"split_off":              FeedbackSplitOff,
		"pulled_out_of_thin_air": "pulled_out_of_thin_air", // 不认识的保持原样
	}
	for in, want := range cases {
		if got := NormalizeFeedbackKind(in); got != want {
			t.Fatalf("NormalizeFeedbackKind(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestValidateFeedbackUnknownKindRejected(t *testing.T) {
	err := ValidateFeedback(FeedbackInput{Kind: "nonsense", Reason: "理由够长了吧"})
	if err == "" {
		t.Fatal("未知类型必须被拒绝，不能静默落库")
	}
}

func TestValidateFeedbackRequiresReason(t *testing.T) {
	// 短理由
	if err := ValidateFeedback(FeedbackInput{
		Kind: FeedbackMergeWrong, TicketID: "t1", Reason: "错了",
	}); err == "" {
		t.Fatal("理由不足 4 个字必须被拒绝")
	}
	// 全空格
	if err := ValidateFeedback(FeedbackInput{
		Kind: FeedbackMergeWrong, TicketID: "t1", Reason: "      ",
	}); err == "" {
		t.Fatal("全空格理由必须被拒绝")
	}
	// 恰好 4 个字要通过
	if err := ValidateFeedback(FeedbackInput{
		Kind: FeedbackMergeWrong, TicketID: "t1", Reason: "并错了啊",
	}); err != "" {
		t.Fatalf("4 字理由应通过，得到 %q", err)
	}
}

func TestValidateFeedbackRequiresTarget(t *testing.T) {
	// 并错了必须指出哪张单
	if err := ValidateFeedback(FeedbackInput{
		Kind: FeedbackMergeWrong, Reason: "这张单其实不是这次故障",
	}); err == "" {
		t.Fatal("「并错了」必须要求 ticket_id")
	}
	// 不该抑制必须指出哪条静默
	if err := ValidateFeedback(FeedbackInput{
		Kind: FeedbackNotSilence, Reason: "这条静默压住了真告警",
	}); err == "" {
		t.Fatal("「不该抑制」必须要求 silence_id")
	}
	// 不该抑制不需要工单
	if err := ValidateFeedback(FeedbackInput{
		Kind: FeedbackNotSilence, SilenceID: "s1", Reason: "这条静默压住了真告警",
	}); err != "" {
		t.Fatalf("不该抑制不该要求 ticket_id，得到 %q", err)
	}
}

// ---- 拆分：走完最后一张单必须收口 ----
//
// 不收口不是"留一行垃圾"，而是**静默复发**：status='open' 的空实例
// 对下一条同类告警正是最合适的宿主，于是刚拆走又被并回去，
// 而这次连"并错了"都标不了（单已经不在实例下了）。

func TestShouldCloseIncidentWhenNoTicketsLeft(t *testing.T) {
	if !ShouldCloseIncident(0) {
		t.Fatal("拆完实例已无单，必须收口，否则下一条同类告警会被并回空实例")
	}
	if ShouldCloseIncident(1) {
		t.Fatal("还剩一张单时不该收口")
	}
}

func TestShouldCloseIncidentNegativeTreatedAsEmpty(t *testing.T) {
	// 统计口径出问题时可能传负数，按"空"处理才是安全侧
	if !ShouldCloseIncident(-1) {
		t.Fatal("remaining 为负必须按空处理（安全侧收口）")
	}
}

func TestSplitPlanFor(t *testing.T) {
	p := SplitPlanFor("t1", "i1", 0, 3)
	if p.TicketID != "t1" || p.IncidentID != "i1" {
		t.Fatalf("计划要带上单与实例 id，得到 %+v", p)
	}
	if !p.CloseIncident {
		t.Fatal("remaining=0 时应收口")
	}
	if p.DropAlerts != 3 {
		t.Fatalf("要记录带走的告警数（用于回退 alert_count），得到 %d", p.DropAlerts)
	}

	p2 := SplitPlanFor("t1", "i1", -5, -2)
	if p2.Remaining != 0 || p2.DropAlerts != 0 {
		t.Fatalf("负数应归零，得到 %+v", p2)
	}
}

func TestSplitReasonNeverTooShort(t *testing.T) {
	// 空备注也要稳过 4 字下限 —— 这条 reason 会走 ValidateFeedback
	for _, note := range []string{"", "   ", "业务上说不是同一个故障"} {
		r := SplitReason(note)
		if len([]rune(strings.TrimSpace(r))) < 4 {
			t.Fatalf("拆分理由过短（%q），会被校验拒绝：%q", note, r)
		}
	}
}

func TestSplitReasonIncludesNote(t *testing.T) {
	r := SplitReason("这台机上的单要单独跟进")
	if !strings.Contains(r, "单独跟进") {
		t.Fatalf("人工写的理由必须保留进最终文案（复盘全靠它），得到 %q", r)
	}
}

// ---- 重新并回的目标选择（US-105 后半的反向入口）----
//
// 这一组测试的重点不是"能并回去"，而是**目标选得对不对**：
// 目标选错了不会报错，只会把单并进一个不相干的实例 —— 页面看着"并回去了"，
// 实际这单从此挂在一个错误的故障下，而没有任何迹象。

func TestPlanMergeBackRefusesWhenAlreadyInIncident(t *testing.T) {
	// 已经在实例里 → 一律拒绝，不管别的参数多"正常"。
	// 这条挡的是"另一个人刚并过、我又点了一次"：允许的话会把同一个指纹
	// 重复计入 alert_count（或把它塞进一个不同的实例）。
	for _, orig := range []string{"i-orig", ""} {
		for _, st := range []string{"open", "resolved", "closed", ""} {
			p := PlanMergeBack("t1", "i-curr", orig, st, "i-live")
			if p.OK {
				t.Fatalf("单已在实例里必须拒绝（orig=%q status=%q），得到 %+v", orig, st, p)
			}
			if p.Refuse != MergeBackRefuseHasIncident {
				t.Fatalf("拒绝理由应为「已在实例里」，得到 %q", p.Refuse)
			}
		}
	}
}

func TestPlanMergeBackRefusesWithoutSplitRecord(t *testing.T) {
	// 没有 split_off 记录（原实例 id 为空）→ 不知道并回**哪个**实例，必须拒绝。
	// 猜一个实例比拒绝更糟：并错了人看不出来。
	p := PlanMergeBack("t1", "", "", "open", "i-live")
	if p.OK {
		t.Fatal("没有拆分记录时不能猜一个实例并进去")
	}
	if p.Refuse != MergeBackRefuseNoSplit {
		t.Fatalf("拒绝理由应为「没有拆分记录」，得到 %q", p.Refuse)
	}
}

func TestPlanMergeBackRefusesWhenOrigGone(t *testing.T) {
	p := PlanMergeBack("t1", "", "i-orig", "", "")
	if p.OK {
		t.Fatal("原实例已不存在时不能并回")
	}
	if p.Refuse != MergeBackRefuseOrigGone {
		t.Fatalf("拒绝理由应为「原实例已不存在」，得到 %q", p.Refuse)
	}
}

func TestPlanMergeBackPrefersLiveInstanceWithSameKey(t *testing.T) {
	// 关键场景：原实例已 closed（收口），同键已另建了新实例。
	// 必须并进**新实例**，不能重开旧实例 —— 重开旧实例会撞
	// `(merge_key) WHERE status <> 'closed'` 唯一索引。
	p := PlanMergeBack("t1", "", "i-orig", "closed", "i-new")
	if !p.OK {
		t.Fatalf("原实例已收口且同键有新实例时应当能并回，得到 %+v", p)
	}
	if p.TargetIncidentID != "i-new" {
		t.Fatalf("必须并进同键的新实例，得到 %q", p.TargetIncidentID)
	}
	if p.TargetIsOrig {
		t.Fatal("目标是新实例，TargetIsOrig 必须为 false")
	}
	if p.ReopenOrig {
		t.Fatal("目标不是原实例，绝不该重开原实例（那会同时占两个同键槽位）")
	}
}

func TestPlanMergeBackReopensOrigWhenOnlyOne(t *testing.T) {
	// 原实例 closed、同键没有别的实例 → 重开原实例。
	for _, st := range []string{"closed", "resolved"} {
		p := PlanMergeBack("t1", "", "i-orig", st, "")
		if !p.OK {
			t.Fatalf("status=%q 且同键无他实例时应能并回，得到 %+v", st, p)
		}
		if p.TargetIncidentID != "i-orig" || !p.TargetIsOrig {
			t.Fatalf("目标是原实例，得到 %+v", p)
		}
		if !p.ReopenOrig {
			t.Fatalf("status=%q 不是 open，必须标记需要重开", st)
		}
	}
}

func TestPlanMergeBackBackToOpenOrigWithoutReopen(t *testing.T) {
	// 原实例仍 open 且它自己就是那个"未关闭实例" → 并回它，且**不重开**
	// （重开是无谓写操作，且会把 resolved_at/closed_at 清掉）。
	p := PlanMergeBack("t1", "", "i-orig", "open", "i-orig")
	if !p.OK {
		t.Fatalf("原实例仍开着时应能并回，得到 %+v", p)
	}
	if p.TargetIncidentID != "i-orig" || !p.TargetIsOrig {
		t.Fatalf("目标应是原实例，得到 %+v", p)
	}
	if p.ReopenOrig {
		t.Fatal("原实例已是 open，不该重开")
	}
}

func TestPlanMergeBackResolvedOrigNeedsReopen(t *testing.T) {
	// resolved 的实例仍是「同键未关闭实例」，必须被重开才能接收告警。
	// （ADR 0002 Q5 已去掉唯一索引，这条断言的是语义：resolved → open。）
	p := PlanMergeBack("t1", "", "i-orig", "resolved", "i-orig")
	if !p.OK {
		t.Fatalf("resolved 的原实例应能并回，得到 %+v", p)
	}
	if !p.ReopenOrig {
		t.Fatal("resolved 的原实例必须重开为 open，否则它不再是新告警的归并候选（live() 只认 open）")
	}
}

func TestPlanMergeBackRefusesUnknownStatus(t *testing.T) {
	// 状态取值不在预期集合内 → 宁可拒绝，也不猜目标。
	p := PlanMergeBack("t1", "", "i-orig", "weird", "")
	if p.OK {
		t.Fatalf("未知状态时不该猜一个目标并进去，得到 %+v", p)
	}
	if p.Refuse != MergeBackRefuseAmbiguous {
		t.Fatalf("拒绝理由应为「无法唯一确定目标」，得到 %q", p.Refuse)
	}
}

func TestPlanMergeBackNeverTargetsEmpty(t *testing.T) {
	// 兜底性质：任何 OK=true 的结果都必须有一个非空目标实例。
	// 目标为空会让 UPDATE ... SET incident_id = NULL 把单又"拆"了一次，
	// 而且这次连排斥记录都不写（并回撤销了它）—— 最坏的一种静默失效。
	cases := [][5]string{
		{"t", "", "i-orig", "open", "i-orig"},
		{"t", "", "i-orig", "closed", ""},
		{"t", "", "i-orig", "closed", "i-new"},
		{"t", "", "i-orig", "resolved", "i-new"},
		{"t", "", "i-orig", "resolved", ""},
	}
	for i, c := range cases {
		p := PlanMergeBack(c[0], c[1], c[2], c[3], c[4])
		if !p.OK {
			continue
		}
		if strings.TrimSpace(p.TargetIncidentID) == "" {
			t.Fatalf("case %d 判定为可并回，却没有目标实例：%+v", i, p)
		}
	}
}

func TestMergeBackReasonNeverTooShort(t *testing.T) {
	for _, note := range []string{"", "   ", "刚才拆错了"} {
		r := MergeBackReason(note)
		if len([]rune(strings.TrimSpace(r))) < 4 {
			t.Fatalf("并回理由过短（%q）：%q", note, r)
		}
	}
}

func TestMergeBackReasonIncludesNote(t *testing.T) {
	r := MergeBackReason("它和这次的 DB 超时是同一件事")
	if !strings.Contains(r, "同一件事") {
		t.Fatalf("人工写的理由必须保留进最终文案，得到 %q", r)
	}
}

// ---- 显式指定目标（ADR 0002 Q5 遗留项：target_incident_id）----
//
// 这一组和 SelectPlan 那组分开测：显式分支是"人点名"，不猜目标；
// 关键断言在**拒绝**上 —— 目标不存在 / 不同键却放行，会把单并进
// 一个不相干的实例而不报错。

func TestPlanMergeBackToAcceptsSameKeyTarget(t *testing.T) {
	// 原实例还在、目标同键（open）→ 并进目标，不重开。
	p := PlanMergeBackTo("t1", "", "i-orig", "cluster:c1|timeout", "",
		"i-target", "cluster:c1|timeout", "open")
	if !p.OK {
		t.Fatalf("同键目标应允许并回，得到 %+v", p)
	}
	if p.TargetIncidentID != "i-target" {
		t.Fatalf("目标应是显式指定的实例，得到 %q", p.TargetIncidentID)
	}
	if p.TargetIsOrig {
		t.Fatal("目标不是原实例，TargetIsOrig 必须为 false")
	}
	if p.ReopenOrig || p.ReopenTarget {
		t.Fatal("目标是 open，不该标记重开")
	}
	if !p.ExplicitTarget {
		t.Fatal("显式分支必须标记 ExplicitTarget（页面/时间线要区分人工点名）")
	}
}

func TestPlanMergeBackToRequiresTarget(t *testing.T) {
	p := PlanMergeBackTo("t1", "", "i-orig", "k", "", "", "k", "open")
	if p.OK || p.Refuse != MergeBackRefuseTargetGone {
		t.Fatalf("空目标应拒绝（TargetGone），得到 %+v", p)
	}
	// 目标 id 存在但库里查不到 status → 也是"目标不存在"。
	p = PlanMergeBackTo("t1", "", "i-orig", "k", "", "i-target", "", "")
	if p.OK || p.Refuse != MergeBackRefuseTargetGone {
		t.Fatalf("目标查不到应拒绝（TargetGone），得到 %+v", p)
	}
}

func TestPlanMergeBackToRefusesKeyMismatch(t *testing.T) {
	// 原实例键与目标键不同 → 拒绝。并错实例不报错、只是挂错，必须挡。
	p := PlanMergeBackTo("t1", "", "i-orig", "cluster:c1|timeout", "",
		"i-target", "cluster:c2|timeout", "open")
	if p.OK || p.Refuse != MergeBackRefuseTargetKeyMismatch {
		t.Fatalf("不同合并键必须拒绝，得到 %+v", p)
	}
}

func TestPlanMergeBackToUsesOrigKeyWhenOrigExists(t *testing.T) {
	// 原实例还在时，参照键取**原实例的 merge_key**，不是从单重算出来的键 ——
	// 实例可能已锚点升级（merge_key 变成更靠根因的类别），拿单自己的键比
	// 会把"同一实例升过锚点"误判成不同键而拒绝。
	p := PlanMergeBackTo("t1", "", "i-orig", "node:n1|node-down", "service:api|timeout",
		"i-target", "node:n1|node-down", "open")
	if !p.OK {
		t.Fatalf("参照键应取原实例的键，得到 %+v", p)
	}
	// 反过来：原实例键与目标键不同，即使单自己的键与目标相同也拒绝。
	p = PlanMergeBackTo("t1", "", "i-orig", "cluster:c1|a", "cluster:c2|b",
		"i-target", "cluster:c2|b", "open")
	if p.OK {
		t.Fatalf("原实例还在时必须按原实例键判，得到 %+v", p)
	}
}

func TestPlanMergeBackToFallsBackToTicketKey(t *testing.T) {
	// 原实例已被删（origKey==""，如 OrigGone 场景）→ 退到从单重算的键。
	p := PlanMergeBackTo("t1", "", "", "", "dep:postgresql:pg",
		"i-target", "dep:postgresql:pg", "closed")
	if !p.OK {
		t.Fatalf("原实例没了时按工单键校验，得到 %+v", p)
	}
	if !p.ReopenTarget {
		t.Fatal("目标是 closed 必须标记 ReopenTarget")
	}
	if p.ReopenOrig {
		t.Fatal("目标不是原实例，不能标记 ReopenOrig")
	}
}

func TestPlanMergeBackToRefusesWhenNoKeyAtAll(t *testing.T) {
	// 原实例键与工单键都算不出来 → 不能"校验不了就放行"。
	p := PlanMergeBackTo("t1", "", "", "", "", "i-target", "dep:postgresql:pg", "open")
	if p.OK || p.Refuse != MergeBackRefuseNoTicketKey {
		t.Fatalf("算不出键时必须拒绝，得到 %+v", p)
	}
}

func TestPlanMergeBackToRefusesWhenAlreadyInIncident(t *testing.T) {
	// 已挂实例 → 拒绝，与自动分支同一前提（再并一次会重复计 alert_count）。
	p := PlanMergeBackTo("t1", "i-curr", "i-orig", "k", "", "i-target", "k", "open")
	if p.OK || p.Refuse != MergeBackRefuseHasIncident {
		t.Fatalf("单已在实例里必须拒绝，得到 %+v", p)
	}
}

func TestPlanMergeBackToReopensResolvedTarget(t *testing.T) {
	// 目标 resolved → 重开为 open（否则挂在一个"已恢复"的实例下，
	// 且 notify sweep 只看 open，会漏掉这张单的活动）。
	p := PlanMergeBackTo("t1", "", "i-orig", "k", "", "i-target", "k", "resolved")
	if !p.OK || !p.ReopenTarget {
		t.Fatalf("resolved 目标必须标记重开，得到 %+v", p)
	}
}

func TestPlanMergeBackToRefusesUnknownTargetStatus(t *testing.T) {
	p := PlanMergeBackTo("t1", "", "i-orig", "k", "", "i-target", "k", "weird")
	if p.OK || p.Refuse != MergeBackRefuseAmbiguous {
		t.Fatalf("未知状态目标应拒绝，得到 %+v", p)
	}
}
