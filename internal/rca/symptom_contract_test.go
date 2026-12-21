package rca

// US-505「区间函数类表达式的症状起点降可信度」的**接线契约测试**。
//
// 为什么纯函数测试不够：isRangeExpr / rangeWindowOf 全绿，只说明判据本身对，
// 不代表它真的接进了落库路径。本项目栽过好几次的就是这一形：
// 纯函数写了、测试过、页面上还显示着说明，而线上一次都没生效。
//
// 这一条链有三段，任一段断掉都不报错，只是"提示从不出现" ——
// 与"这条告警确实不是区间函数"长得一模一样：
//
//	isRangeExpr 判定 → ResolveSymptomStart 没调它   → 永远落成 rule_expr
//	落成 range_expr  → prompt 没写 range_expr 分支  → 模型拿不到那句不确定性
//	prompt 写了分支  → 写在 SymptomStartedAt 分支外 → 被上层分支吃掉，永不执行
//
// 第三段尤其隐蔽：区间函数反推**成功**时 SymptomStartedAt 是有值的，
// 所以提醒必须写在 `if a.SymptomStartedAt != nil {` **里面**。
// 写成平级的 else if 会永远走不到，而代码看着完全正常。

import (
	"strings"
	"testing"
)

// TestFindOnsetUsesThePureJudgement 断言 findOnset 真的调了 onsetIsPersistent。
//
// 没有这条：判据抽出去了、测试钉得很牢，而 findOnset 里还留着内联的旧判据
// （`firedAt.Sub(*earliest) > symptomMaxAge`）—— 30 分钟永远不可能大于 6 小时，
// 于是 persistent 分支依然不可达。这正是本轮修掉的那个缺陷的回归路径。
func TestFindOnsetUsesThePureJudgement(t *testing.T) {
	body := funcBodyRCA(t, readRCASrc(t, "symptom.go"), "func (s *Service) findOnset(")
	if !strings.Contains(body, "onsetIsPersistent(") {
		t.Error("findOnset 必须用 onsetIsPersistent 判\"整段都在越界\"：\n" +
			"内联旧判据（早于某个绝对时长）在 30 分钟回看窗里恒为假，\n" +
			"整个 persistent 分支不可达 —— 而它看起来完全正常")
	}
	if strings.Contains(stripLineComments(body), "symptomMaxAge") {
		t.Error("findOnset 里不该再出现 symptomMaxAge：\n" +
			"它是「起点早于 6 小时」的旧判据，而查询区间只有 30 分钟，用它就是不可达代码")
	}
	// ⚠️ 必须剥注释后再判：funcBodyRCA 切出来的片段含下一个函数的**文档注释**，
	// 而那段注释为了交代历史，刻意引用了 symptomMaxAge 这个旧判据的名字。
	// 不剥注释就会假阳性 —— 罚一个"把历史写清楚"的人，而真正的内联判据反而漏过去。
}

// TestResolveSymptomStartDistinguishesRangeExpr 断言落库时区分了区间函数。
//
// 没有这条：<sql> 里写死 symptom_source='rule_expr'，isRangeExpr 再对也没用 ——
// prompt 那边判的是 `a.SymptomSource == "range_expr"`，永远为假。
func TestResolveSymptomStartDistinguishesRangeExpr(t *testing.T) {
	src := readRCASrc(t, "symptom.go")
	// 实例级调查落地后 ResolveSymptomStart 只剩一行转调，落库逻辑挪进了
	// resolveSymptomStartScoped —— 断言跟着挪，否则测到的是空壳。
	body := funcBodyRCA(t, src, "func (s *Service) resolveSymptomStartScoped(")
	if !strings.Contains(body, "isRangeExpr(") {
		t.Error("ResolveSymptomStart 必须用 isRangeExpr 区分落库值：\n" +
			"不区分的话永远写 'rule_expr'，prompt 里的区间函数提醒永不出现")
	}
	if !strings.Contains(body, `"range_expr"`) {
		t.Error("必须落 'range_expr' 这个值：prompt 判的就是它")
	}
	// 判据只能有一份：不许在这里写 strings.Contains(expr, "increase")
	if strings.Contains(body, `"increase"`) {
		t.Error("不该在这里手写函数名列表：判据只有一份（isRangeExpr），" +
			"两处各写一份必然漂移")
	}
}

// TestPromptRangeExprBranchIsInsideStartBranch 断言 prompt 的 range_expr
// 说明写在 SymptomStartedAt 分支**内部**。
//
// 这是本文件里最隐蔽的一条：区间函数反推成功时 SymptomStartedAt 有值，
// 若把提醒写成平级的 `else if a.SymptomSource == "range_expr"`，
// 它永远不会被执行 —— 代码看着完全正常，只是那句话一次都没出现过。
//
// ⚠️ 断言必须判**结构**（是不是 else if），不能只比行号：
// 注入验证时发现，平级的 `} else if a.SymptomSource == "range_expr" {`
// 在文本位置上同样落在 SymptomStartedAt 分支与 persistent 分支之间，
// 用"行号在区间内"判会**假绿** —— 而那正是要挡住的改法。
// 真正的判据是：range_expr 那一行前面**不是** `} else if`（是 else if 就说明
// 它挂在外层），且必须是 SymptomStartedAt 分支内的独立 `if`。
func TestPromptRangeExprBranchIsInsideStartBranch(t *testing.T) {
	src := readRCASrc(t, "prompt.go")
	startIdx := strings.Index(src, "if a.SymptomStartedAt != nil {")
	if startIdx < 0 {
		t.Fatal("prompt.go 里找不到 `if a.SymptomStartedAt != nil {` —— 被改写了？这个测试要跟着改")
	}
	persistentIdx := strings.Index(src[startIdx:], `} else if a.SymptomSource == "persistent" {`)
	if persistentIdx < 0 {
		t.Fatal("找不到 persistent 的 else if 分支 —— 症状起点这段结构变了？")
	}
	persistentIdx += startIdx

	// 取 range_expr 的**判定那一行**（`if a.SymptomSource == "range_expr" {`），
	// 往前看它是不是挂在 `} else` 上。
	cond := `if a.SymptomSource == "range_expr" {`
	rel := strings.Index(src[startIdx:persistentIdx], cond)
	if rel < 0 {
		t.Fatal("range_expr 的判定不在 SymptomStartedAt 分支与 persistent 分支之间：\n" +
			"它必须是 SymptomStartedAt 分支**里面**的一层 if；" +
			"完全跑到这段外面就更不可能执行")
	}
	condIdx := startIdx + rel
	// 往前找最近的非空行，看它是不是 `} else ...`
	before := strings.TrimRight(src[:condIdx], " \t\n")
	lastLine := before[strings.LastIndex(before, "\n")+1:]
	if strings.HasPrefix(strings.TrimSpace(lastLine), "} else") {
		t.Error("range_expr 的说明被写成了平级 `} else if`：\n" +
			"区间函数反推成功时 SymptomStartedAt 有值，这个分支**永远不会执行** ——\n" +
			"而代码看着完全正常，只是那句提醒一次都没出现过")
	}
	// 说明里必须带上"可能更早/上界"的语义，否则模型仍会当精确值用
	if !strings.Contains(src[condIdx:persistentIdx], "更早") {
		t.Error("range_expr 的说明必须点明\"真实起点可能更早\"：\n" +
			"只说\"由区间函数反推\"，模型不知道这是上界，仍然会当精确值卡因果边界")
	}
}

// TestPromptPersistentTextMatchesJudgement 断言 persistent 的文案与判据同口径。
//
// 判据已从"早于 6 小时"改成"回看窗内一直越界"，文案必须跟着改：
// 继续写"6 小时前就已越界"就是一句**我们从没查过的话**（我们只看 30 分钟）。
// 这属于本项目定义最严重的缺陷类型之一：文案在替代码撒谎。
func TestPromptPersistentTextMatchesJudgement(t *testing.T) {
	src := readRCASrc(t, "prompt.go")
	if strings.Contains(src, "指标在 6 小时前就已越界") {
		t.Error("prompt 里不能再说\"6 小时前就已越界\"：\n" +
			"回看窗只有 30 分钟，我们没查过 6 小时前的情况 —— 那是代码没验证过的一句话。\n" +
			"应写成\"至少在最近 N 内一直越界\"（N 由 symptomLookback 派生）")
	}
	if !strings.Contains(src, "一直越界") {
		t.Error("persistent 的文案必须说清\"这一段一直在越界\"这个事实")
	}
	// 文案里的窗口必须从常量派生，不能写死
	if !strings.Contains(src, "symptomLookback") {
		t.Error("文案里的回看窗必须引用 symptomLookback：\n" +
			"写死分钟数的话，改窗口时会漏改文案 —— 那又变成一句没查过的话")
	}
	// holmes 的系统提示同样引着这句，也要跟着改
	hsrc := readRCASrc(t, "holmes.go")
	if strings.Contains(hsrc, "6 小时前就已越界") {
		t.Error("holmes.go 的系统提示里也引着\"6 小时前就已越界\"，必须同步改成与判据一致的说法")
	}
}
