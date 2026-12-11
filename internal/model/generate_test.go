package model

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeGen 是一个可控的生成器：测试用返回值/错误来驱动 runGenerate 的分支。
type fakeGen struct {
	out string
	err error
	// gotSystem/gotAsk 记下最后一次收到的输入，用于断言 prompt 组装。
	gotSystem string
	gotAsk    string
}

func (f *fakeGen) Generate(_ context.Context, system, ask string) (string, error) {
	f.gotSystem, f.gotAsk = system, ask
	return f.out, f.err
}

// TestRunGenerateStripsCodeFence 断言剥掉 markdown 围栏。
//
// 不剥的失效路径：模型无视"不要 markdown 代码块"给出 ```json {...}```，
// json.Unmarshal 直接失败被报成"生成失败" —— 排查方向变成去看模型服务，
// 而实际只需剥一层围栏。这是**每天都会发生**的漂移。
func TestRunGenerateStripsCodeFence(t *testing.T) {
	for _, out := range []string{
		"{\"payload\":{\"name\":\"x\",\"body\":\"y\"},\"rationale\":\"r\"}",
		"```json\n{\"payload\":{\"name\":\"x\",\"body\":\"y\"},\"rationale\":\"r\"}\n```",
		"```\n{\"payload\":{\"name\":\"x\",\"body\":\"y\"},\"rationale\":\"r\"}\n```",
		"\n\n  {\"payload\":{\"name\":\"x\",\"body\":\"y\"},\"rationale\":\"r\"}  \n",
	} {
		g := &fakeGen{out: out}
		got, err := runGenerate(context.Background(), g, genRequest{kind: KindPlaybookDraft})
		if err != nil {
			t.Fatalf("输入 %q 应解析成功，实际 %v", truncateRunes(out, 40), err)
		}
		if got.Payload["name"] != "x" {
			t.Errorf("payload 未正确取出：%v", got.Payload)
		}
	}
}

// TestRunGenerateAcceptsFlatShape 断言容忍扁平外形，但把元字段摘出去。
//
// 模型经常无视"嵌在 payload 里"的指示直接给扁平对象。
// 不接住的话会对所有生成请求报错（模型服务"看起来坏了"）；
// 而接住但不摘元字段的话，payload 里会多出 rationale/confidence 两个字段，
// 页面上显示成两条莫名其妙的列。
func TestRunGenerateAcceptsFlatShape(t *testing.T) {
	g := &fakeGen{out: `{"name":"x","body":"y","rationale":"因为","confidence":0.7}`}
	got, err := runGenerate(context.Background(), g, genRequest{kind: KindPlaybookDraft})
	if err != nil {
		t.Fatalf("扁平外形应被接住，实际 %v", err)
	}
	if got.Payload["name"] != "x" {
		t.Errorf("扁平外形下 payload 未取到 name：%v", got.Payload)
	}
	if _, has := got.Payload["rationale"]; has {
		t.Error("rationale 不应留在 payload 里（会被当成建议内容的字段）")
	}
	if _, has := got.Payload["confidence"]; has {
		t.Error("confidence 不应留在 payload 里")
	}
	if got.Rationale != "因为" {
		t.Errorf("rationale 应被摘下，实际 %q", got.Rationale)
	}
	if got.Confidence == nil || *got.Confidence != 0.7 {
		t.Errorf("confidence 应被摘下为 0.7，实际 %v", got.Confidence)
	}
}

// TestRunGenerateRejectsBadJSON 断言非 JSON 返回报错而不是静默成功。
//
// 静默成功的表现：一条 payload 为空的建议入库，页面显示得像个正常建议，
// 采纳时什么也不做 —— 而"模型返回了一段散文"是常见情况（尤其方言漂移时）。
func TestRunGenerateRejectsBadJSON(t *testing.T) {
	for _, out := range []string{
		"为了排查这个问题，建议先看 PG 的连接数。",
		"[1,2,3]",    // 数组不是对象
		`"a string"`, // 字符串不是对象
		"",
		"   ",
	} {
		g := &fakeGen{out: out}
		if _, err := runGenerate(context.Background(), g, genRequest{kind: KindPlaybookDraft}); err == nil {
			t.Errorf("输入 %q 应报错（否则会入库一条空建议，采纳时什么也不做）", out)
		}
	}
}

// TestRunGenerateValidatesBeforeReturn 断言校验在返回前做（即入库前）。
//
// 校验放到采纳时做的失效路径：建议入库 → 页面显示正常 → 点采纳写进空值 →
// 得到 200 而目标表没变。校验必须发生在生成侧。
func TestRunGenerateValidatesBeforeReturn(t *testing.T) {
	// 手册缺 body。
	g := &fakeGen{out: `{"payload":{"name":"只有名字"},"rationale":"r"}`}
	if _, err := runGenerate(context.Background(), g, genRequest{kind: KindPlaybookDraft}); err == nil {
		t.Error("缺 body 的手册建议必须在校验阶段被拒（不能等到采纳时才发现）")
	}
}

// TestRunGenerateNilGeneratorFails 断言模型未配置时报错。
//
// 不能返回空串当成功：那会让"未配置模型"显示成"模型返回了空内容"，
// 排查方向从配置变成模型行为。
func TestRunGenerateNilGeneratorFails(t *testing.T) {
	if _, err := runGenerate(context.Background(), nil, genRequest{kind: KindPlaybookDraft}); err == nil {
		t.Error("未配置生成器必须报错")
	}
}

// TestToConfidenceDoesNotFabricate 断言取不到就 nil，不填 0.5。
//
// 填默认值的后果：一致率统计把"模型没给"当成"模型给了 0.5"，
// 而迁移 0054 专门留了 NULL 来表达"没给"。
func TestToConfidenceDoesNotFabricate(t *testing.T) {
	if got := toConfidence(nil); got != nil {
		t.Errorf("nil 应返回 nil（不伪装成 0.5），实际 %v", *got)
	}
	if got := toConfidence("不知道"); got != nil {
		t.Errorf("非数字字符串应返回 nil，实际 %v", *got)
	}
	// 百分数要归一：模型常给 80 而不是 0.8，不归一页面上会显示 8000%。
	if got := toConfidence(float64(80)); got == nil || *got != 0.8 {
		t.Errorf("80 应归一为 0.8，实际 %v", got)
	}
	// >1 一律当百分数：(1,2) 区间有固有歧义，按百分数解读是保守方向
	// （显示 1.5% 而不是 100%）—— 这个数只用于展示，不参与采纳判据。
	if got := toConfidence(float64(1.5)); got == nil || *got != 0.015 {
		t.Errorf("1.5 应按百分数解读为 0.015（保守方向），实际 %v", got)
	}
	// 负值夹到 0。
	if got := toConfidence(float64(-1)); got == nil || *got != 0 {
		t.Errorf("-1 应夹为 0，实际 %v", got)
	}
	// 恰好 1.0 不该被当成 100% 再除一次。
	if got := toConfidence(float64(1)); got == nil || *got != 1.0 {
		t.Errorf("1.0 应保持 1.0，实际 %v", got)
	}
}

// TestRequireNonEmptyAll 钉住 US-803 唯一会静默失效的地方。
//
// 空的 conditions.all 存进 fault_branches 后，求值侧 ParseBranch 失败 →
// Evaluate continue → 该分支**永不命中**。页面上它是一条正常的分支
// （有 id、有类别、有 runbook），而它一次都不会生效 ——
// 与"这次故障确实不是这一类"完全同形。
func TestRequireNonEmptyAll(t *testing.T) {
	bad := []struct {
		name string
		p    Payload
	}{
		{"缺 conditions", Payload{"fault_class": "node"}},
		{"all 不是数组", Payload{"conditions": map[string]any{"all": "x"}}},
		{"all 空数组", Payload{"conditions": map[string]any{"all": []any{}}}},
		{"条件既无 rule 也无 metric", Payload{"conditions": map[string]any{"all": []any{map[string]any{"note": "x"}}}}},
		{"metric 缺阈值", Payload{"conditions": map[string]any{"all": []any{map[string]any{"metric": "error_rate"}}}}},
	}
	for _, c := range bad {
		if err := requireNonEmptyAll(c.p); err == nil {
			t.Errorf("%s：应被拒（这类分支会被求值侧静默跳过，永不命中）", c.name)
		}
	}
	good := []struct {
		name string
		p    Payload
	}{
		{"rule 条件", Payload{"conditions": map[string]any{"all": []any{map[string]any{"rule": "serving*"}}}}},
		{"patterns 条件", Payload{"conditions": map[string]any{"all": []any{map[string]any{"patterns": []any{"a"}}}}}},
		{"metric+gt", Payload{"conditions": map[string]any{"all": []any{map[string]any{"metric": "error_rate", "gt": 0.5}}}}},
		{"metric+lt", Payload{"conditions": map[string]any{"all": []any{map[string]any{"metric": "error_rate", "lt": 0.5}}}}},
	}
	for _, c := range good {
		if err := requireNonEmptyAll(c.p); err != nil {
			t.Errorf("%s：应通过，实际 %v", c.name, err)
		}
	}
}

// TestSortCoOccurIsStable 断言排序稳定（同次数按名字定序）。
//
// 不稳定的话，同一份历史数据每次生成的 prompt 顺序不同，
// 模型建议随之抖动 —— 看起来像"模型不稳定"，实际是排序没定序。
func TestSortCoOccurIsStable(t *testing.T) {
	in := []CoOccurStat{
		{RuleName: "b", Count: 5},
		{RuleName: "a", Count: 5},
		{RuleName: "c", Count: 9},
	}
	first := SortCoOccur(in)
	second := SortCoOccur(in)
	if len(first) != 3 || first[0].RuleName != "c" {
		t.Fatalf("次数降序失败：%v", first)
	}
	if first[1].RuleName != "a" || first[2].RuleName != "b" {
		t.Errorf("同次数应按名字定序（a 在 b 前），实际 %v", first)
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatal("两次排序结果不同：同输入必须得到同输出，否则 prompt 会抖动")
		}
	}
	// 不能改动入参（那会让调用方手里的切片顺序莫名变化）。
	if in[0].RuleName != "b" {
		t.Error("SortCoOccur 不应修改入参切片")
	}
}

// TestBranchPromptStatesHardConstraints 断言 prompt（system + ask）里写清了
// 两条硬约束。
//
// prompt 是模型唯一能看到的约束，而这两条漏了的后果都不是"生成失败"：
//   - 空 all      → 存入后求值侧静默 continue，分支永不命中
//   - metric 缺阈值 → 同上
//
// 断言 system 与 ask **两处拼起来**都要含：约束写在 system 里，而 ask 里
// 补充的语境（"基于下面的历史共现"）也在起作用，只查一处会漏掉 prompt 被拆开重写的情况。
func TestBranchPromptStatesHardConstraints(t *testing.T) {
	prompt := branchSystem + "\n" + BranchAsk(BranchInput{ClassID: "node", ClassLabel: "节点"})
	if !strings.Contains(prompt, "不能为空数组") {
		t.Error("分支 prompt 必须写明 all 不能为空数组（空的分支会被求值侧静默跳过）")
	}
	if !strings.Contains(prompt, "必须给数值") {
		t.Error("分支 prompt 必须写明 metric 条件要给阈值（缺阈值的条件同样被判非法）")
	}
	// 还要写清"基于历史共现，不要凭空发明指标名" —— 编出来的指标名
	// 在求值时匹配不上，表现同样是"这条分支永不命中"。
	if !strings.Contains(prompt, "不要凭空发明指标名") {
		t.Error("分支 prompt 必须禁止发明指标名（编出来的指标匹配不上，分支永不命中）")
	}
}

// TestRuleMapPromptForbidsInventingClass 断言类别约束写在 prompt 里。
//
// 自创的 class 会写进 fault_rule_map 的外键，**采纳那一刻**才报错。
// 断言 system 与 ask 两处拼起来：id→中文名 的对照表在 ask 里（数据相关），
// "不能自创"在 system 里（契约相关）。
func TestRuleMapPromptForbidsInventingClass(t *testing.T) {
	prompt := ruleMapSystem + "\n" + RuleMapAsk(RuleMapInput{
		RuleName:    "HighErrorRate",
		ClassIDs:    []string{"node", "service"},
		ClassLabels: []string{"节点", "服务"},
	})
	for _, want := range []string{"node = 节点", "service = 服务", "不能自创"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("规则映射 prompt 缺 %q：\n"+
				"类别 id 与中文名必须成对给（只给 id 模型会猜中文名），"+
				"且要写清不能自创（自创的会撞外键，采纳时才报错）", want)
		}
	}
}

// TestPlaybookAskOmitsDepsWhenUnconfigured 断言没有组件清单时明说留空。
//
// 不明说的话模型会硬填一个它熟悉的组件名（如 mysql），
// 而 rca 的依赖补齐对不支持的组件是 `continue` **静默跳过** ——
// 手册里写着依赖、运行时一份都不补。
func TestPlaybookAskOmitsDepsWhenUnconfigured(t *testing.T) {
	ask := PlaybookAsk(PlaybookInput{ClassName: "dependency", ClassLabel: "依赖"})
	if !strings.Contains(ask, "depends_on 一律留空") {
		t.Error("没有组件清单时必须明说 depends_on 留空：\n" +
			"否则模型会填一个不支持的组件名，而依赖补齐对它静默跳过")
	}
}

// TestGenerateStopsOnGeneratorError 断言生成器报错时**不落库**。
//
// 不落库的理由：失败生成一条空建议入库，页面上它就是一条"等着看的建议"，
// 与真实生成物无法区分。
func TestGenerateStopsOnGeneratorError(t *testing.T) {
	// 用 nil pool 的 Store 也不会被调用到 —— 报错路径必须在碰库之前 return。
	svc := &Service{gen: &fakeGen{err: errors.New("模型服务不可用")}}
	if _, err := svc.GeneratePlaybook(context.Background(),
		PlaybookInput{ClassName: "node"}); err == nil {
		t.Fatal("生成器报错时必须向上抛（不能落一条空建议）")
	}
}
