package rca

import (
	"strings"
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// PRD 2.6 的 6 个场景逐条钉死。场景表是这份策略的验收依据，
// 每一条都对应一个用户故事，不能只测几个"典型"就交差。
func TestRerunActionForScenarios(t *testing.T) {
	tr := RerunTrigger{Reason: ReasonMerge, At: at("2026-12-09T12:00:00+08:00")}
	trUp := RerunTrigger{Reason: ReasonAnchorUp, AnchorUp: true, At: tr.At}

	cases := []struct {
		name string
		st   LatestState
		tr   RerunTrigger
		want RerunAction
	}{
		// A. 无任何调查记录 → 立即入队
		{"A 无记录", LatestState{}, tr, RerunEnqueue},
		// B. 有 pending → 复用，不新建
		{"B 排队中", LatestState{Status: "pending"}, tr, RerunReuse},
		// C. 有 running → 不打断，标 stale
		{"C 跑着", LatestState{Status: "running"}, tr, RerunMarkStale},
		// D. done 未采纳 → 允许重跑
		{"D 有结论未采纳", LatestState{Status: "done"}, tr, RerunEnqueue},
		// E. done 已采纳 → 默认不重跑
		{"E 已采纳（普通合并）", LatestState{Status: "done", Accepted: true}, tr, RerunSkip},
		// E 的例外：锚点升级 → 标待复核（不自动重跑、不覆盖）
		{"E 已采纳 + 锚点升级", LatestState{Status: "done", Accepted: true}, trUp, RerunReview},
		// F. failed → 可重跑（没有结论，不存在覆盖问题）
		{"F 失败了", LatestState{Status: "failed"}, tr, RerunEnqueue},
		// 未知状态：什么都不做，不猜
		{"未知状态", LatestState{Status: "something_new"}, tr, RerunSkip},
	}
	for _, c := range cases {
		if got := RerunActionFor(c.st, c.tr); got.Action != c.want {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, got.Action)
		}
	}
}

// 「已采纳的结论不能被静默覆盖」是这一块最重的一条约束（US-404）。
// 单独一个测试，因为它值得一个显眼的名字 —— 改坏了会出事。
func TestAcceptedConclusionNeverAutoRerun(t *testing.T) {
	st := LatestState{Status: "done", Accepted: true}
	// 除了锚点升级，任何原因都不该让已采纳的结论进入重跑
	for _, reason := range []string{ReasonMerge, ReasonStaleMakeup, ReasonManual, "莫名其妙的原因"} {
		got := RerunActionFor(st, RerunTrigger{Reason: reason, At: at("2026-12-09T12:00:00+08:00")})
		if got.Action != RerunSkip {
			t.Errorf("原因 %q：已采纳结论不该重跑，得到 %v", reason, got.Action)
		}
	}
	// 锚点升级也只是「标待复核」，不能是 enqueue —— 那是自动覆盖
	got := RerunActionFor(st, RerunTrigger{Reason: ReasonAnchorUp, AnchorUp: true, At: at("2026-12-09T12:00:00+08:00")})
	if got.Action != RerunReview {
		t.Errorf("锚点升级应标待复核（而非自动重跑），得到 %v", got.Action)
	}
}

// 资源/容量类结论遇到锚点升级 → 判定无需复核（US-404 的「性能/资源类」豁免）。
//
// 这是 #10 补的那条「未做」：原来锚点升级一律标待复核，不区分结论类型。
func TestAnchorUpExemptsResourceConclusions(t *testing.T) {
	up := RerunTrigger{Reason: ReasonAnchorUp, AnchorUp: true, At: at("2026-12-09T12:00:00+08:00")}

	// 资源类：结论/候选根因里出现容量信号 → 豁免复核，且必须带理由
	// （不带理由的豁免等于静默跳过，页面上分不清判过没判过）
	resource := []string{
		"**结论**：入口集群 CPU 使用率过高，需要扩容\n\n1. 副本数不足，请求都压在同一组 pod 上\n",
		"**结论**：PG 磁盘水位高\n\n1. 数据盘容量不足，需要扩盘\n",
		"**结论**：连接池耗尽导致请求排队\n\n1. 连接数达上限（max_connections=100）\n",
	}
	for _, text := range resource {
		got := RerunActionFor(LatestState{Status: "done", Accepted: true, Conclusion: text}, up)
		if got.Action != RerunReviewExempt {
			t.Errorf("资源类结论应豁免复核，得到 %v（文本：%s）", got.Action, text)
		}
		if got.ExemptReason == "" {
			t.Errorf("豁免必须带理由，否则页面上分不清判过没判过（文本：%s）", text)
		}
	}

	// 机制类：说的是「谁导致谁」→ 照旧标待复核
	mechanism := []string{
		"**结论**：redis 集群失联导致全站 5xx\n\n1. redis cluster_state=0，连接被拒\n",
		"**结论**：网关熔断放大错误\n\n1. circuit breaker open，重试风暴打满入口\n",
	}
	for _, text := range mechanism {
		got := RerunActionFor(LatestState{Status: "done", Accepted: true, Conclusion: text}, up)
		if got.Action != RerunReview {
			t.Errorf("机制类结论应标待复核，得到 %v（文本：%s）", got.Action, text)
		}
		if got.ExemptReason != "" {
			t.Errorf("非豁免分支不该给豁免理由（文本：%s）", text)
		}
	}
}

// 判不出类型（老数据 / 自由文本 / 空）时**必须照旧标待复核**。
//
// 方向不能反：误判成资源类 = 该复核的没标（值班人拿着可能过时的结论继续处置）；
// 漏判 = 多看一眼。所以未知一律走安全侧。
func TestAnchorUpUnknownConclusionStillReviews(t *testing.T) {
	up := RerunTrigger{Reason: ReasonAnchorUp, AnchorUp: true, At: at("2026-12-09T12:00:00+08:00")}
	for _, text := range []string{
		"", // 空（模型没给结论 / 老数据）
		"这次故障跟容量没关系，是配置写错了",         // 自由文本，无渲染结构
		"**结论**：\n\n1. 某个说不清的问题\n",  // 结构与关键词都不足
		"**与历史结论**：冲突（本轮证据推翻了历史候选）", // 只有非结论行
	} {
		got := RerunActionFor(LatestState{Status: "done", Accepted: true, Conclusion: text}, up)
		if got.Action != RerunReview {
			t.Errorf("判不出类型应照旧标待复核，得到 %v（文本：%q）", got.Action, text)
		}
	}
}

// 去抖：窗口内的第二次变化不该再触发一次重跑。
// 这条挡的是「一次级联合并里 20 条告警各触发一次」。
func TestRerunBudgetDebounce(t *testing.T) {
	b := DefaultBudget() // 90s
	now := at("2026-12-09T12:00:00+08:00")

	// 从没跑过 → 允许
	if ok, _ := RerunBudget(now, nil, b); !ok {
		t.Error("从没跑过应该允许")
	}
	// 30 秒前跑过 → 在去抖窗口内，不允许
	if ok, why := RerunBudget(now, []time.Time{now.Add(-30 * time.Second)}, b); ok {
		t.Errorf("去抖窗口内不该允许，得到 ok=true (%s)", why)
	}
	// 正好 90 秒前 → 边界：`< Debounce` 为假，允许。
	// 半开口径，与项目其它时间窗一致。
	if ok, _ := RerunBudget(now, []time.Time{now.Add(-90 * time.Second)}, b); !ok {
		t.Error("正好 90 秒应允许（半开窗口）")
	}
	// 89.999 秒前 → 仍不允许
	if ok, _ := RerunBudget(now, []time.Time{now.Add(-90*time.Second + time.Millisecond)}, b); ok {
		t.Error("差 1ms 到 90 秒仍应在去抖窗口内")
	}
}

// 配额：30 分钟窗口内最多 2 次，第 3 次转人工。
func TestRerunBudgetQuota(t *testing.T) {
	b := DefaultBudget()
	now := at("2026-12-09T12:00:00+08:00")

	// 2 次都远在去抖窗口之外，但在 30 分钟统计窗口内
	runs := []time.Time{now.Add(-20 * time.Minute), now.Add(-10 * time.Minute)}
	if ok, why := RerunBudget(now, runs, b); ok {
		t.Errorf("已跑 2 次应达上限，得到 ok=true (%s)", why)
	}
	// 只跑过 1 次 → 允许
	if ok, _ := RerunBudget(now, runs[:1], b); !ok {
		t.Error("只跑过 1 次应该允许")
	}
	// 老到窗口外的不占配额：30 分钟整点前那次不算（半开窗口）
	old := []time.Time{now.Add(-31 * time.Minute), now.Add(-30 * time.Minute)}
	if ok, _ := RerunBudget(now, old, b); !ok {
		t.Error("窗口外的不该占配额")
	}
}

// 两个约束是叠加的：去抖先拦，配额兜底。
func TestRerunBudgetDebounceTakesPrecedence(t *testing.T) {
	b := DefaultBudget()
	now := at("2026-12-09T12:00:00+08:00")
	// 30 秒前跑过 → 去抖拦下（不该走到配额判断，也不该误报"达上限"）
	runs := []time.Time{now.Add(-30 * time.Second), now.Add(-5 * time.Minute)}
	ok, why := RerunBudget(now, runs, b)
	if ok {
		t.Fatal("应该被拦下")
	}
	if !contains(why, "去抖") {
		t.Errorf("应报去抖原因，得到 %q", why)
	}
}

// 跑完发现期间又变了 → 补一次；但如果结论已被采纳 → 转标待复核，不覆盖。
func TestShouldMakeUpAfterRun(t *testing.T) {
	if m, r := ShouldMakeUpAfterRun(false, false); m || r {
		t.Error("没 stale 不该补")
	}
	if m, r := ShouldMakeUpAfterRun(true, false); !m || r {
		t.Errorf("stale 且未采纳应补跑，得到 makeUp=%v review=%v", m, r)
	}
	// 关键分支：跑完的瞬间人采纳了，这时补跑会覆盖人的决定 → 转复核
	if m, r := ShouldMakeUpAfterRun(true, true); m || !r {
		t.Errorf("stale 但已采纳应转待复核（不补跑），得到 makeUp=%v review=%v", m, r)
	}
}

func TestNormalizeReasonAndLabel(t *testing.T) {
	// 已知原因原样保留
	for _, r := range []string{ReasonMerge, ReasonAnchorUp, ReasonStaleMakeup, ReasonManual} {
		if got := NormalizeReason(r); got != r {
			t.Errorf("%q 应原样保留，得到 %q", r, got)
		}
	}
	// 未知（含空串、纯空白）收敛成 merge，不丢
	for _, r := range []string{"", "   ", "随便写的"} {
		if got := NormalizeReason(r); got != ReasonMerge {
			t.Errorf("未知原因 %q 应收敛为 merge，得到 %q", r, got)
		}
	}
	// 标签：每种原因都要有人话，不能露出英文常量
	for _, r := range []string{ReasonMerge, ReasonAnchorUp, ReasonStaleMakeup, ReasonManual, "未知"} {
		if lbl := ReasonLabel(r); lbl == "" || lbl == r {
			t.Errorf("原因 %q 的中文标签缺失或等于原值：%q", r, lbl)
		}
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

// 实例级重跑扫描的宿主单列必须引用 LATERAL 别名 a.id（不是不存在的 host.id）。
// 2026-12-22 线上实测：写成 host.id → PG 42P01 missing FROM-clause entry for
// table "host"，rcad 每 5 秒整轮扫描失败、实例级重跑完全不工作。
func TestIncidentRerunScanReferencesLateralAlias(t *testing.T) {
	src := readRCASrc(t, "rerun_worker.go")
	body := funcBodyRCA(t, src, "func (s *Service) scanIncidentRerunCandidates(")
	if strings.Contains(body, "host.id") {
		t.Error("scanIncidentRerunCandidates 仍引用不存在的 host.id —— PG 会报 42P01")
	}
	if !strings.Contains(body, "COALESCE(a.id::text, '')") {
		t.Error("scanIncidentRerunCandidates 需要 SELECT COALESCE(a.id::text, '') 取宿主单")
	}
}
