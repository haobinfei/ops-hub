package rca

import (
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
		if got := RerunActionFor(c.st, c.tr); got != c.want {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, got)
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
		if got != RerunSkip {
			t.Errorf("原因 %q：已采纳结论不该重跑，得到 %v", reason, got)
		}
	}
	// 锚点升级也只是「标待复核」，不能是 enqueue —— 那是自动覆盖
	got := RerunActionFor(st, RerunTrigger{Reason: ReasonAnchorUp, AnchorUp: true, At: at("2026-12-09T12:00:00+08:00")})
	if got != RerunReview {
		t.Errorf("锚点升级应标待复核（而非自动重跑），得到 %v", got)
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
