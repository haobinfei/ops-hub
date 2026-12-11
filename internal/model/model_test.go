package model

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestEffectOfVerdictActionSplitsByAction 是本包最核心的一条断言。
//
// KindVerdictAction 是**唯一**一个「同一个 kind 下风险不同」的类型：
// US-805 的出口既有「调阈值」（只改告警规则阈值，安全）也有「加静默」
// （会压住告警，正是 PRD §六.5 明令"永不自动"的那类）。
//
// 没有这条：把 effect 按 kind 判（一律给 EffectConfig 或一律 EffectSilence），
// 前者会让加静默建议拿到一键采纳按钮，后者会让调阈值建议永远进不了影子→阶段二。
// 两个方向都不报错，只是行为悄悄偏离 PRD。
func TestEffectOfVerdictActionSplitsByAction(t *testing.T) {
	cases := []struct {
		action Action
		want   Effect
		why    string
	}{
		{ActionTuneThreshold, EffectRouting, "调阈值只改告警规则阈值"},
		{ActionChangeNotify, EffectRouting, "改 notify 只改通知方式"},
		{ActionAddSilence, EffectSilence, "加静默会压掉告警 —— PRD 明令永不自动"},
	}
	for _, c := range cases {
		if got := EffectOf(KindVerdictAction, c.action); got != c.want {
			t.Errorf("EffectOf(verdict_action, %s) = %s，应为 %s（%s）", c.action, got, c.want, c.why)
		}
	}
	// 动作未知必须归**最严**一档，不能归 config。
	// 归 config 的表现：payload 里 action 写错的建议绕过禁区拿到采纳按钮。
	if got := EffectOf(KindVerdictAction, Action("whatever")); got != EffectSilence {
		t.Errorf("未知 action 必须归最严一档（silence），实际 %s：\n"+
			"归 config 会让 payload 写错的建议绕过禁区 —— 「默认放行」是最危险的默认值", got)
	}
}

// TestNeverAutoIncludesMergeAndSilenceAndTree 钉住 PRD §六.5 的禁区。
//
// 「永不自动」涉及合并 / 拆分 / 抑制三类决策（PRD 原文），
// 外加因果边 —— 理由见 EffectTree 的注释（边同时是合并判定、角色降级、
// 抑制边的输入）。少一类就是一个可以被一键推倒的禁区。
func TestNeverAutoIncludesMergeAndSilenceAndTree(t *testing.T) {
	forbidden := []struct {
		kind   Kind
		action Action
		why    string
	}{
		{KindDisambiguation, "", "多候选消歧就是合并决策"},
		{KindCrossIncidentMerge, "", "跨单合并就是合并决策（US-809）"},
		{KindFalsePositive, "", "误报识别的出口是压制（US-806）"},
		{KindVerdictAction, ActionAddSilence, "加静默是抑制（US-805）"},
		{KindEdgeMining, "", "因果边是合并与抑制判据的共同输入（US-807）"},
	}
	// 给一个"完美"的一致率与足够样本 —— 结果必须仍是 Never。
	perfect := Agreement{Accepted: 100, Decided: 100, Rate: 1.0}
	for _, f := range forbidden {
		if got := AdoptionFor(f.kind, f.action, perfect); got != AdoptionNever {
			t.Errorf("AdoptionFor(%s/%s) = %s，应为 never（%s）：\n"+
				"一致率再高也不能打开禁区 —— 若把一致率判在禁区之前，"+
				"一个「合并建议 100%% 被采纳」的系统就会给合并建议开一键采纳",
				f.kind, f.action, got, f.why)
		}
	}
}

// TestAdoptionDefaultsToShadow 断言**零值落到影子**，即默认不放行。
//
// 零值语义是本包的安全设计：新增一个建议类型、忘了在 EffectOf 里登记时，
// 它落到最严一档 → AdoptionNever。若默认落到 one_click，
// 忘登记的后果是"新类型的建议一上来就能一键落地"，没有任何提示。
func TestAdoptionDefaultsToShadow(t *testing.T) {
	// 配置类但样本为 0：必须影子。
	if got := AdoptionFor(KindPlaybookDraft, "", Agreement{}); got != AdoptionShadow {
		t.Errorf("无样本时应为 shadow，实际 %s：\n"+
			"PRD §六.5 阶段一要跑 4 周统计一致率，没样本时谈不上阶段二", got)
	}
	// 未登记的 kind：必须落到最严一档（Never），不能放行。
	if got := AdoptionFor(Kind("brand_new_kind"), "", Agreement{Decided: 1000, Rate: 1}); got != AdoptionNever {
		t.Errorf("未登记的 kind 必须归最严一档（never），实际 %s：\n"+
			"新类型忘登记时默认放行，等于「新增即放开」", got)
	}
}

// TestAdoptionOneClickNeedsBothGates 断言一键采纳要过**两道**门。
//
// 只卡一致率不卡样本：3 条里 3 条采纳也是 100%，那不是证据。
// 只卡样本不卡一致率：20 条里采纳 1 条也给一键采纳，更荒谬。
func TestAdoptionOneClickNeedsBothGates(t *testing.T) {
	// 样本不足（19 条，恰好差 1）但全采纳 → 影子。
	justUnder := Agreement{Accepted: MinSamples - 1, Decided: MinSamples - 1, Rate: 1.0}
	if got := AdoptionFor(KindPlaybookDraft, "", justUnder); got != AdoptionShadow {
		t.Errorf("样本 %d（差 1 条到门）应为 shadow，实际 %s", MinSamples-1, got)
	}
	// 样本够但一致率差一点点 → 影子。
	low := Agreement{Accepted: 15, Decided: MinSamples, Rate: 15.0 / float64(MinSamples)}
	if got := AdoptionFor(KindPlaybookDraft, "", low); got != AdoptionShadow {
		t.Errorf("一致率 %.2f 低于门槛应为 shadow，实际 %s", low.Rate, got)
	}
	// 两道门都过 → 一键采纳。
	ok := Agreement{Accepted: MinSamples, Decided: MinSamples, Rate: 1.0}
	if got := AdoptionFor(KindPlaybookDraft, "", ok); got != AdoptionOneClick {
		t.Errorf("两道门都过应为一键采纳，实际 %s", got)
	}
	// 边界：恰好等于门槛（>= 而不是 >）。
	exact := Agreement{Accepted: 16, Decided: MinSamples, Rate: OneClickAgreement}
	if got := AdoptionFor(KindRuleMapping, "", exact); got != AdoptionOneClick {
		t.Errorf("一致率恰好 %.2f 应放行（>= 门槛），实际 %s", OneClickAgreement, got)
	}
}

// TestAdoptionNeverForRoutingWithoutApplyPath 断言**没有落地出口**的建议永不自动。
//
// 这是与"纪律禁区"不同的另一条拒绝理由：调阈值/改通知（EffectRouting）本身
// 不危险，但平台不写告警规则文件（规则来自 ConfigMap / 配置仓库，改动走 PR），
// 所以 `core.applySuggestion` 里根本没有这两类的分支。
//
// 没有这条断言：一致率一旦达标就会被放行一键采纳，而点下去得到 400 ——
// 症状是"页面上按钮亮着、点不动"，且只在观察期结束后才出现（最难复现）。
func TestAdoptionNeverForRoutingWithoutApplyPath(t *testing.T) {
	perfect := Agreement{Accepted: 100, Decided: 100, Rate: 1.0}
	for _, action := range []Action{ActionTuneThreshold, ActionChangeNotify} {
		if got := AdoptionFor(KindVerdictAction, action, perfect); got != AdoptionNever {
			t.Errorf("AdoptionFor(verdict_action/%s) = %s，应为 never：\n"+
				"这两类没有服务端落地出口（不写告警规则文件），"+
				"放行一键采纳只会在页面上放一个点了报 400 的按钮", action, got)
		}
	}
	// AutoAppliable 必须与「确实有三条落地路径」对齐：只有 EffectConfig。
	for _, k := range AllKinds() {
		want := EffectOf(k, ActionOf(k, Payload{"action": "tune_threshold"})) == EffectConfig
		if got := AutoAppliable(k, ActionOf(k, Payload{"action": "tune_threshold"})); got != want {
			t.Errorf("AutoAppliable(%s) = %v，应为 %v（判据必须只有 EffectConfig 一档）", k, got, want)
		}
	}
}

// TestAgreementOfSplitsByEffectNotKind 断言一致率**按落地影响分组**，不按 kind。
//
// 没有这条：把 verdict_action 的调阈值与加静默混在一起算，
// 「调阈值 100% 采纳 + 加静默 0% 采纳」会算出 50% —— 它既不代表前者、也不代表后者，
// 而阈值判据会拿它去决定"要不要放开一键采纳"。
func TestAgreementOfSplitsByEffectNotKind(t *testing.T) {
	rows := []Decision{
		{Kind: KindVerdictAction, Action: ActionTuneThreshold, Accepted: true},
		{Kind: KindVerdictAction, Action: ActionTuneThreshold, Accepted: true},
		{Kind: KindVerdictAction, Action: ActionAddSilence, Accepted: false},
		{Kind: KindVerdictAction, Action: ActionAddSilence, Accepted: false},
	}
	routing := AgreementOf(EffectRouting, rows)
	if routing.Decided != 2 || routing.Accepted != 2 {
		t.Errorf("EffectRouting 应只统计 2 条调阈值（全采纳），实际 accepted=%d decided=%d",
			routing.Accepted, routing.Decided)
	}
	if routing.Rate != 1.0 {
		t.Errorf("调阈值应为 100%%，实际 %.2f", routing.Rate)
	}
	silence := AgreementOf(EffectSilence, rows)
	if silence.Decided != 2 || silence.Accepted != 0 {
		t.Errorf("EffectSilence 应只统计 2 条加静默（全驳回），实际 accepted=%d decided=%d",
			silence.Accepted, silence.Decided)
	}
}

// TestAgreementOfEmptyHasNoSamples 断言无样本时 Decided=0（而不是 0%）。
//
// 与 US-702 定过的口径一致：「暂无标记」不能显示成 0%。
// 显示 0% 会被读成"模型全错"，而实际是"还没有人标记过"。
func TestAgreementOfEmptyHasNoSamples(t *testing.T) {
	a := AgreementOf(EffectConfig, nil)
	if a.Decided != 0 {
		t.Errorf("无样本时 Decided 应为 0，实际 %d", a.Decided)
	}
	if a.Enough() {
		t.Error("无样本时 Enough() 必须为 false：3 条里 3 条采纳也是 100%，那不是证据")
	}
	// 全是不相干的 effect：分母同样为 0（不能把别的档算进来）。
	other := []Decision{{Kind: KindEdgeMining, Accepted: true}}
	if got := AgreementOf(EffectConfig, other); got.Decided != 0 {
		t.Errorf("被筛掉的其它 effect 不应进分母，实际 Decided=%d", got.Decided)
	}
}

// TestValidatePayloadRejectsIncomplete 断言 payload 缺字段在**入库时**被拒。
//
// 不校验的失效路径：jsonb 什么形状都收 → 采纳时也不校验（只是写了个空值）→
// 页面上那条建议看起来完全正常、点采纳得到 200、而目标表什么也没变。
func TestValidatePayloadRejectsIncomplete(t *testing.T) {
	cases := []struct {
		name   string
		kind   Kind
		action Action
		p      Payload
		ok     bool
	}{
		{"手册缺正文", KindPlaybookDraft, "", Payload{"name": "x"}, false},
		{"手册完整", KindPlaybookDraft, "", Payload{"name": "x", "body": "y"}, true},
		{"映射缺 notify", KindRuleMapping, "", Payload{"pattern": "a", "class": "node"}, false},
		{"映射 notify 越界", KindRuleMapping, "", Payload{"pattern": "a", "class": "node", "notify": "phone"}, false},
		{"映射 notify 用已删除的 page", KindRuleMapping, "", Payload{"pattern": "a", "class": "node", "notify": "page"}, false},
		{"映射完整", KindRuleMapping, "", Payload{"pattern": "a", "class": "node", "notify": "ticket"}, true},
		{"空字符串算缺失", KindRuleMapping, "", Payload{"pattern": "  ", "class": "node", "notify": "ticket"}, false},
		{"边缺 to", KindEdgeMining, "", Payload{"from": "node"}, false},
		{"边完整", KindEdgeMining, "", Payload{"from": "node", "to": "service"}, true},
		{"处置缺 action", KindVerdictAction, "", Payload{"ticket_id": "t"}, false},
		{"处置 action 越界", KindVerdictAction, "", Payload{"action": "reboot"}, false},
		{"处置 action 合法", KindVerdictAction, "", Payload{"action": "tune_threshold"}, true},
		{"消歧空 payload", KindDisambiguation, "", Payload{}, false},
		{"消歧有内容即可", KindDisambiguation, "", Payload{"candidates": "x"}, true},
	}
	for _, c := range cases {
		err := ValidatePayload(c.kind, c.action, c.p)
		if c.ok && err != nil {
			t.Errorf("%s: 期望通过，实际 %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: 期望被拒，实际通过（这类建议会在采纳时写进空值而不报错）", c.name)
		}
	}
}

// TestActionOfOnlyReadsVerdictAction 断言取值口径只在 verdict_action 上有值。
//
// 生成侧按它判 effect、采纳侧按它判能不能落 —— 两处若各取一个字段，
// 会出现"生成时算作改通知（可一键）、采纳时按别的字段判成加静默（禁区）"。
func TestActionOfOnlyReadsVerdictAction(t *testing.T) {
	p := Payload{"action": "add_silence"}
	if got := ActionOf(KindVerdictAction, p); got != ActionAddSilence {
		t.Errorf("verdict_action 应取到 add_silence，实际 %q", got)
	}
	// 别的 kind 即使 payload 里带 action 也不该被读 —— 那会绕过 kind 的语义。
	if got := ActionOf(KindPlaybookDraft, p); got != "" {
		t.Errorf("非 verdict_action 不应取 action 字段（实际 %q）：\n"+
			"会让一个手册建议因为 payload 里恰好有 action 而被判进抑制档", got)
	}
}

// TestTargetIsDerivedFromPayload 断言 target 从 payload 派生（不另填一份）。
//
// 两份必然漂移：生成侧填的 target 与 payload 里的关键字段不一致时，
// 去重索引按 target 走、而采纳按 payload 走 ——
// 表现是"同一个类别堆了十条建议，本该被新建议取代的旧建议没被取代"。
func TestTargetIsDerivedFromPayload(t *testing.T) {
	cases := []struct {
		kind Kind
		p    Payload
		want string
	}{
		{KindPlaybookDraft, Payload{"name": "PG 慢"}, "PG 慢"},
		{KindRuleMapping, Payload{"pattern": "serving*"}, "serving*"},
		{KindBranchCondition, Payload{"fault_class": "node"}, "node"},
		{KindEdgeMining, Payload{"from": "node", "to": "service"}, "node>service"},
		{KindVerdictAction, Payload{"ticket_id": "t1", "action": "tune_threshold"}, "t1:tune_threshold"},
		{KindFalsePositive, Payload{"rule_name": "r1"}, "r1"},
	}
	for _, c := range cases {
		if got := Target(c.kind, c.p); got != c.want {
			t.Errorf("Target(%s) = %q，应为 %q", c.kind, got, c.want)
		}
	}
	// verdict_action 的 target 必须含工单 id：否则「给 A 调阈值」的建议
	// 会被「给 B 调阈值」的建议取代（目标明明不同，却都叫 tune_threshold）。
	if got := Target(KindVerdictAction, Payload{"ticket_id": "a", "action": "tune_threshold"}); got == "tune_threshold" {
		t.Error("verdict_action 的 target 必须带上 ticket_id：\n" +
			"只按 action 去重会让不同工单的同类建议互相取代")
	}
}

// TestParseKindRejectsUnknown 断言未知类型被拒而不是静默接受。
//
// 静默接受的表现：建议入库了，但没有任何页面能显示它们（页面按已知类型分组），
// 于是它们**永远躺在那儿没人看见**，而用户以为"已经生成了"。
func TestParseKindRejectsUnknown(t *testing.T) {
	if _, err := ParseKind("rule_mapping"); err != nil {
		t.Errorf("已知类型应通过，实际 %v", err)
	}
	if _, err := ParseKind("  RULE_MAPPING  "); err != nil {
		t.Errorf("应容忍空白与大小写，实际 %v", err)
	}
	if _, err := ParseKind("nope"); err == nil {
		t.Error("未知类型必须报错：静默接受会让建议入库但页面显示不出来")
	}
	if _, err := ParseKind(""); err == nil {
		t.Error("空类型必须报错")
	}
}

// TestAllKindsMatchMigration 断言页面可选的类型与迁移允许的类型一致。
//
// 两处漂移的症状：后端加了类型、迁移没加 → INSERT 时 CHECK 拒绝，页面 500；
// 迁移加了、后端没加 → 那一类永远生成不出来，而"少一类"看不出来。
func TestAllKindsMatchMigration(t *testing.T) {
	const f = "../platform/db/migrations/0054_model_suggestions.sql"
	src := mustReadAndStripSQL(t, f)
	for _, k := range AllKinds() {
		if !strings.Contains(src, "'"+string(k)+"'") {
			t.Errorf("迁移 0054 的 kind 值域缺 %s（internal/model 里有它）", k)
		}
	}
	// 反向：迁移里有而本包没有的，说明本包漏登记了一类。
	for _, m := range kindLiteralsIn(src) {
		found := false
		for _, k := range AllKinds() {
			if string(k) == m {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("迁移 0054 声明了 %s，但 internal/model 的 AllKinds 里没有它", m)
		}
	}
}

// TestKindLabelCoversAllKinds 断言每一类都有中文名。
//
// 缺一个的表现：页面上显示英文枚举值（cross_incident_merge），
// 看起来像"没翻译"，实际是清单没同步 —— 会有人去查 i18n 而不是补这个 switch。
func TestKindLabelCoversAllKinds(t *testing.T) {
	for _, k := range AllKinds() {
		if KindLabel(k) == string(k) {
			t.Errorf("%s 没有中文名（页面会显示英文枚举值）", k)
		}
	}
}

// mustReadAndStripSQL 读迁移并剥掉 `--` 注释行。
//
// 必须剥：注释里当然会写 kind 名来解释设计（本文件顶部就写满了），
// 不剥的话 TestAllKindsMatchMigration 会退化成"注释里提过就算过"。
func mustReadAndStripSQL(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败（迁移改名了？这个测试要跟着改）: %v", path, err)
	}
	var code []string
	for _, ln := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "--") {
			continue
		}
		code = append(code, ln)
	}
	return strings.Join(code, "\n")
}

// kindLiteralsIn 从迁移里抽出 kind 值域中的所有字面量。
//
// 只看 CHECK 块内的单引号字符串：文件里还有 COMMENT 等别的地方带引号，
// 全抽会把中文串也当成 kind。
func kindLiteralsIn(src string) []string {
	i := strings.Index(src, "CHECK (kind IN (")
	if i < 0 {
		return nil
	}
	rest := src[i:]
	j := strings.Index(rest, "))")
	if j < 0 {
		return nil
	}
	re := regexp.MustCompile(`'([a-z_]+)'`)
	var out []string
	for _, m := range re.FindAllStringSubmatch(rest[:j], -1) {
		out = append(out, m[1])
	}
	return out
}

// readMigrationNames 列出全部迁移文件名（不含路径）。
//
// 用于"扫全部迁移"的断言。写死文件名会漏掉后来新增的迁移 ——
// 那样断言表达的是"这个文件里没有"，而不是"全项目都没有"。
func readMigrationNames() ([]string, error) {
	entries, err := os.ReadDir("../platform/db/migrations")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		out = append(out, e.Name())
	}
	return out, nil
}
