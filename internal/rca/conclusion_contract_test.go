package rca

// #10「资源/容量类结论豁免复核」的**接线契约测试**（源码级断言）。
//
// 为什么纯函数测试不够：classifyConclusion 全绿，并不代表 worker 真的把结论传进去了。
// 本项目栽过好几次的就是这一类 —— 函数写了、测试过了、线上一次都没生效：
//   - 合并触发做成 alertd 里的回调（那边根本没有 rca.Service）
//   - 判定纯函数写好了，调用点却传的是零值
//
// 所以这里直接读源码字面量，钉住三件事：
//   1. 判据只有一份（worker 不许自己写关键词/正则）
//   2. 结论文本真的被传给了纯函数（不是传了个空 LatestState）
//   3. 豁免真的留痕（写 review_skip_reason + 时间线），不是静默 return

import (
	"os"
	"strings"
	"testing"
)

func readRCASrc(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("读不到 %s: %v", name, err)
	}
	return string(b)
}

// funcBodyRCA 粗略切出一个函数的函数体（到下一个顶层 func 之前）。
//
// 注意它只按 `\nfunc ` 切 —— 对 **switch 的 case** 不适用：case 段之间没有
// `func` 边界，用它会一路吃到函数结尾，把后面 case 的文本也算进前面那个 case，
// 断言就永远为真（假绿）。查 case 请用 caseBodyRCA。
func funcBodyRCA(t *testing.T, src, sig string) string {
	t.Helper()
	i := strings.Index(src, sig)
	if i < 0 {
		t.Fatalf("源码里找不到 %s —— 是不是被改名/删了？", sig)
	}
	rest := src[i+len(sig):]
	if j := strings.Index(rest, "\nfunc "); j >= 0 {
		return rest[:j]
	}
	return rest
}

// caseBodyRCA 切出一个 switch case 的段（到下一个同级 `\tcase ` 或函数结尾）。
//
// 为什么必须单独有它：注入验证时发现，用 funcBodyRCA 查 case 会让断言
// 匹配到**后面那个 case** 的内容 —— 比如查 RerunReview 分支里有没有
// 「写时间线」，结果匹配到了 RerunReviewExempt 分支里的那句，
// 于是「把时间线写入删掉」这种注入测试仍然通过（假绿）。
//
// 按缩进（一个 Tab）限定同级 case，子分支（如缩进两层的 `case`）不会被当边界。
func caseBodyRCA(t *testing.T, src, caseLabel string) string {
	t.Helper()
	sig := "\tcase " + caseLabel + ":"
	i := strings.Index(src, sig)
	if i < 0 {
		t.Fatalf("源码里找不到 %s", sig)
	}
	rest := src[i+len(sig):]
	// 下一个同级 case / 函数结束
	if j := strings.Index(rest, "\n\tcase "); j >= 0 {
		rest = rest[:j]
	}
	if j := strings.Index(rest, "\n\t}"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// stripLineComments 去掉 `//` 行注释。
//
// 必须去掉再查关键词：worker 的注释里本来就会提到「预算 / 配额」（那是重跑预算，
// 与结论类型无关）。注释里出现中文业务词是正常的，这里要查的是**代码**有没有
// 把判据复制成第二份 —— 混着注释查会得到假阳性，最后只能把关键词表删掉换安静，
// 反而放过了真正要防的那种复制。
func stripLineComments(src string) string {
	var b strings.Builder
	for _, line := range strings.Split(src, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

// ① 判据只有一份：worker 不许自己判类型。
//
// 一旦 worker 里出现关键词或「resource」字面量，就说明判据被复制到了第二个地方
// —— 改了关键词表只更新一处，动作和理由就会不一致，且页面上看不出来。
func TestConclusionJudgementHasOneImplementation(t *testing.T) {
	src := stripLineComments(readRCASrc(t, "rerun_worker.go"))

	// 允许出现的（判定结果枚举值本身）：动作名、字段名
	// 禁止出现的：任何资源类关键词 + 直接引 classify 内部常量
	//   注：worker 里允许出现 ConclusionResource 吗？——不允许。
	//   它只需要拿着 Action 走 switch，判类型是纯函数的事。
	for _, banned := range []string{
		"扩容", "水位", "容量不足", "磁盘空间", "配额",
		string(ConclusionResource), string(ConclusionMechanism), string(ConclusionUnknown),
	} {
		if strings.Contains(src, banned) {
			t.Errorf("rerun_worker.go 里出现了 %q —— 判类型必须只在 classification 纯函数里做，"+
				"worker 只消费 Action（否则就是一份判据两处实现）", banned)
		}
	}

	// 正向：豁免分支必须走纯函数给的 Action
	if !strings.Contains(src, "case RerunReviewExempt:") {
		t.Error("rerun_worker.go 没有处理 RerunReviewExempt —— 豁免判定写了但没接线")
	}
}

// ② 结论文本真的被传进纯函数。
//
// 只写 LatestState{Status: ..., Accepted: ...} 而漏了 Conclusion，
// 判定永远拿到空串 → 永远 unknown → 永远标待复核，
// 表现为「功能写了但完全不生效」，而不报任何错。这正是最难发现的一种。
func TestWorkerPassesConclusionToPolicy(t *testing.T) {
	src := readRCASrc(t, "rerun_worker.go")
	body := funcBodyRCA(t, src, "func (s *Service) decideRerun(")

	for _, want := range []string{"Conclusion:", "c.LastConclusion"} {
		if !strings.Contains(body, want) {
			t.Errorf("decideRerun 必须把结论文本传给纯函数（缺 %q）—— "+
				"漏了它判定永远拿到空串，功能静默失效", want)
		}
	}

	// 反向：候选结构里必须真的从库里取了 analysis。
	//
	// 两处都要查（CTE 取列 + 外层扫进结构体），因为它们是两个独立的失败点。
	// 注意别写成 `A || B` 的或关系：外层那句 `COALESCE(f.analysis, '')` 里
	// 天然含 "analysis,"，用它当兜底会让断言恒真（注入验证实测踩到）。
	scan := funcBodyRCA(t, src, "func (s *Service) scanRerunCandidates(")
	if !strings.Contains(scan, "analysis, started_at") {
		t.Error("扫描的 CTE 没有取 analysis —— 结论文本没从库里读出来")
	}
	if !strings.Contains(scan, "COALESCE(f.analysis") {
		t.Error("外层 SELECT 没有把 analysis 取出来")
	}
	if !strings.Contains(scan, "&c.LastConclusion") {
		t.Error("扫描没有把 analysis 扫进候选 —— 查询取了列却没落进结构体")
	}
	// 候选结构体里必须有这个字段本身
	if !strings.Contains(src, "LastConclusion string") {
		t.Error("rerunCandidate 必须带 LastConclusion 字段")
	}
}

// ③ 豁免必须留痕，不能静默跳过。
//
// 「豁免 = 系统主动做的判断」，静默 return 会让人分不清判过还是漏了。
func TestExemptIsRecordedNotSilent(t *testing.T) {
	src := readRCASrc(t, "rerun_worker.go")
	seg := caseBodyRCA(t, src, "RerunReviewExempt")

	if !strings.Contains(seg, "review_skip_reason") {
		t.Error("豁免分支必须写 review_skip_reason（留痕），否则是静默跳过")
	}
	if !strings.Contains(seg, "SystemEvent") {
		t.Error("豁免必须进工单时间线 —— 否则值班人看到锚点升级却什么都没收到")
	}
	if !strings.Contains(seg, "RowsAffected()") {
		t.Error("豁免分支必须先确认这次真的改了行才写时间线 —— " +
			"worker 每 5 秒一轮，无条件写会把时间线刷爆")
	}
	if !strings.Contains(seg, "dec.ExemptReason") {
		t.Error("豁免理由必须来自纯函数的决策结果（dec.ExemptReason），不能在这里现编")
	}
	// 豁免绝不能撤销已存在的 needs_review（提醒只能由人回应）
	if strings.Contains(seg, "needs_review = false") {
		t.Error("豁免分支不该清 needs_review —— 提醒只能由人点「重新分析」清除")
	}
}

// ④ 标待复核的时间线写入必须被「真的改了行」护住（同 ③ 的刷屏问题）。
//
// 这是本次一并修掉的一个既有缺陷：原来无条件 SystemEvent，worker 5 秒一轮，
// 而「锚点升级」这个条件在基准推进之前每轮都成立 → 时间线被同一条评论刷爆。
func TestReviewNoteIsGuardedByRowsAffected(t *testing.T) {
	src := readRCASrc(t, "rerun_worker.go")
	seg := caseBodyRCA(t, src, "RerunReview")

	upd := strings.Index(seg, "RowsAffected()")
	if upd < 0 {
		t.Fatal("RerunReview 分支必须检查 RowsAffected —— 否则每轮重复写时间线")
	}
	note := strings.Index(seg, "noteNeedsReview(")
	if note < 0 {
		t.Fatal("RerunReview 分支应调用 noteNeedsReview 写时间线")
	}
	if note < upd {
		t.Error("写时间线必须排在 RowsAffected 判断之后 —— 排在前面等于无条件写")
	}
	if !strings.Contains(seg, "return // 已经标过") {
		t.Error("RowsAffected == 0 时应直接返回，不写时间线")
	}
	// 标待复核时要收回旧的豁免理由（否则页面同时显示「待复核」和「无需复核」）
	if !strings.Contains(seg, "review_skip_reason = ''") {
		t.Error("标待复核时必须清掉 review_skip_reason —— 两者互斥，不能同时存在")
	}
}

// ⑤ 每条新建的调查都必须记下「它看到的锚点升级基准」。
//
// 漏记的后果不是少跑而是多跑：默认 0 会让下一轮把这条刚出的结论判成
// 「锚点升级过」→ 立刻标待复核；人点「重新分析」又循环。
// 三条新建路径：enqueueNew / enqueueRerun / trigger，一条都不能漏。
//
// 注意：比较前必须剥注释。这三处附近都有解释 anchor_up_seen 的注释，
// 不剥的话「把 INSERT 的列删掉、注释留着」这种注入照样绿（假绿）。
func TestEveryFindingRecordsAnchorBaseline(t *testing.T) {
	worker := stripLineComments(readRCASrc(t, "rerun_worker.go"))
	if !strings.Contains(funcBodyRCA(t, worker, "func (s *Service) enqueueRerun("), "anchor_up_seen") {
		t.Error("enqueueRerun 的 INSERT 必须真的带 anchor_up_seen（不是注释里提了就算）")
	}

	rcasrc := stripLineComments(readRCASrc(t, "rca.go"))
	if !strings.Contains(funcBodyRCA(t, rcasrc, "func (s *Service) enqueueNew("), "anchor_up_seen") {
		t.Error("enqueueNew 的 INSERT 必须真的带 anchor_up_seen")
	}
	// 手动触发那条 INSERT 曾经漏了这个（口径是「与这次调查看到的比」）。
	// 实例级调查落地后 trigger 只剩一行转调，INSERT 挪进了两入口共用的
	// triggerScoped —— 断言跟着挪，否则测到的是空壳。
	if !strings.Contains(funcBodyRCA(t, rcasrc, "func (s *Service) triggerScoped("), "anchor_up_seen") {
		t.Error("triggerScoped 的 INSERT 必须真的带 anchor_up_seen —— " +
			"漏了它，手动重跑出来的结论下一轮会被误判成「锚点升级」并重复标待复核")
	}
}

// ⑥ 豁免分支的幂等必须落在 SQL 条件上（不是靠扫描出来的一个字段）。
//
// 曾经的写法是把 review_skip_reason 判非空的结果扫进候选结构体，但那个字段
// 从头到尾没被读 —— 典型的「加了字段没接线」：看起来有幂等依据，
// 实际幂等完全靠 UPDATE 的 WHERE 撑着。这里直接钉住 WHERE。
func TestExemptIdempotencyIsInSQL(t *testing.T) {
	seg := caseBodyRCA(t, stripLineComments(readRCASrc(t, "rerun_worker.go")), "RerunReviewExempt")
	// 留意：只查 review_skip_reason 是不够的 —— WHERE 里也有它。
	// 必须查「SET 里真的写了」，否则「把赋值删掉、WHERE 留着」照样绿（注入验证实测）。
	if !strings.Contains(seg, "SET review_skip_reason") {
		t.Error("豁免的 UPDATE 必须在 SET 里写 review_skip_reason —— " +
			"只留 WHERE 条件不留赋值，等于静默跳过（没有留痕）")
	}
	if !strings.Contains(seg, "review_skip_reason = ''") {
		t.Error("豁免的 UPDATE 必须带 WHERE review_skip_reason = '' —— " +
			"worker 每 5 秒一轮，没有它每轮都会重写理由并重复写时间线")
	}
	if !strings.Contains(seg, "RowsAffected()") {
		t.Error("豁免分支必须检查 RowsAffected，才不会重复写时间线")
	}
}

// ⑦ 判类型必须只由纯函数做 —— worker 不许自己调 classifyConclusion。
//
// 这条与 ① 是同一约束的两个入口：① 查关键词字面量（复制判据），
// 这里查直接调用（自己分流）。两种都能让「动作」与「理由」分家：
// worker 自己判成资源类但纯函数判成机制类时，动作是豁免、理由是机制类的，
// 页面看不出来。
func TestWorkerDoesNotClassifyByItself(t *testing.T) {
	src := stripLineComments(readRCASrc(t, "rerun_worker.go"))
	if strings.Contains(src, "classifyConclusion(") {
		t.Error("rerun_worker.go 不该直接调 classifyConclusion —— " +
			"判类型只该发生在 RerunActionFor 里，worker 只消费 Action/ExemptReason")
	}
	if strings.Contains(src, "exemptReason(") {
		t.Error("rerun_worker.go 不该自己生成豁免理由 —— 理由必须与判类型同源（dec.ExemptReason）")
	}
}
