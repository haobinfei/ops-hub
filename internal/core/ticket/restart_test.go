package ticket

import (
	"testing"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/faulttree"
)

// restartView 的间隔必须由后端算好下发。
//
// 前端自己算 `ev[i] - ev[i-1]` 的话，差一（少一条 / 多一条）或倒序
// 都会静默把图画错，而且没有任何测试能钉住渲染里的算术。
func TestRestartViewIntervals(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	st := faulttree.RestartStats{
		Count: 3,
		Events: []time.Time{
			base.Add(-4 * time.Minute),
			base.Add(-3 * time.Minute),  // +60s
			base.Add(-30 * time.Second), // +150s
		},
		LastAt:   base.Add(-30 * time.Second),
		MaxGap:   150 * time.Second,
		OOMCount: 0,
	}
	v := restartView(st, "incident")

	// n 个时刻 → n-1 个间隔。这个 -1 正是最容易写错的地方。
	if len(v.IntervalSeconds) != 2 {
		t.Fatalf("3 个时刻应产出 2 个间隔，得到 %d 个 —— 差一会在图上画出错误的分布", len(v.IntervalSeconds))
	}
	if v.IntervalSeconds[0] != 60 || v.IntervalSeconds[1] != 150 {
		t.Errorf("间隔应为 [60,150]，得到 %v", v.IntervalSeconds)
	}
	if v.Scope != "incident" {
		t.Errorf("scope 必须如实下发，得到 %q", v.Scope)
	}
	// 窗口必须下发：页面要写"近 N 分钟"，不写会被读成"整个故障期间"。
	if v.WindowSeconds != int(faulttree.RestartWindow.Seconds()) {
		t.Errorf("窗口应是 %d 秒（与分档同一个常量），得到 %d",
			int(faulttree.RestartWindow.Seconds()), v.WindowSeconds)
	}
	if v.LastAt == nil {
		t.Error("LastAt 应下发（页面要显示「最后一次多久前」）")
	}
}

// 一个时刻时不该产出间隔（0 个），也不能 panic。
func TestRestartViewSingleEvent(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	v := restartView(faulttree.RestartStats{Count: 1, Events: []time.Time{base}, LastAt: base}, "ticket")
	if len(v.IntervalSeconds) != 0 {
		t.Errorf("只有一次触发时不该有间隔，得到 %v", v.IntervalSeconds)
	}
	// 1 次 → evidence（分档与展示必须同一口径）
	if v.Tier != string(faulttree.NotifyEvidence) {
		t.Errorf("1 次触发应判 evidence，得到 %s", v.Tier)
	}
}

// 分档与展示必须走同一个纯函数：这里锁住"视图里的 tier 来自 RestartNotify"。
func TestRestartViewTierMatchesPureFunction(t *testing.T) {
	for _, n := range []int{1, 3, 4, 10, 11} {
		st := faulttree.RestartStats{Count: n}
		v := restartView(st, "ticket")
		want := faulttree.RestartNotify(n, 0)
		if v.Tier != string(want.Notify) || v.Severity != want.Severity {
			t.Errorf("%d 次：视图给出 %s/%s，纯函数给出 %s/%s —— 两处不一致说明视图另写了一套阈值",
				n, v.Tier, v.Severity, want.Notify, want.Severity)
		}
	}
}

// severityRank 的三个边界必须分开：""（没写）→ 99 允许覆盖；
// 未知非空（写错）→ 0 不覆盖。这两者混在一起的话，
// 要么 S1 永远升不上去，要么悄悄改掉一个我们不认识的级别。
func TestSeverityRank(t *testing.T) {
	cases := []struct {
		sev  string
		want int
	}{
		{"S1", 1},
		{"s1", 1},   // 大小写不该影响比较
		{" S2 ", 2}, // 前后空格同上
		{"S5", 5},
		{"", 99},  // 没写 = 没定过级 → 平台该覆盖
		{"P0", 0}, // 写错 = 不认识的级别 → 不覆盖（不替作者改意图）
		{"S9", 0}, // 字典外
		{"severity", 0},
	}
	for _, c := range cases {
		if got := severityRank(c.sev); got != c.want {
			t.Errorf("severityRank(%q): 期望 %d，得到 %d", c.sev, c.want, got)
		}
	}
	// 关键关系：空严重度必须"更容易被覆盖"（rank 更大），
	// 否则重启 >10 次也永远升不到 S1 —— 分档等于失效。
	if !(severityRank("") > severityRank("S3")) {
		t.Error("空严重度必须比 S3 更容易被覆盖：否则规则的严重度没配时，平台分档永远升不上去")
	}
}

// 只升不降：平台分档提出的 S1 必须覆盖更轻的规则级别，但不能把 S1 降成 S2。
func TestSeverityOverrideDirection(t *testing.T) {
	tier := "S1"
	for _, c := range []struct {
		rule string
		want bool // 是否该覆盖
	}{
		{"", true},    // 没配 → 覆盖
		{"S3", true},  // 更轻 → 覆盖
		{"S1", false}, // 相同 → 不必覆盖
		{"P0", false}, // 未知 → 不动
	} {
		got := severityRank(tier) < severityRank(c.rule)
		if got != c.want {
			t.Errorf("分档 %s 覆盖规则 %q：期望 %v，得到 %v", tier, c.rule, c.want, got)
		}
	}
}

// evidenceWhy 必须把分档理由带上：不带的话页面无法区分
// "规则本来就这么配"和"平台按重启次数降级的"。
func TestEvidenceWhy(t *testing.T) {
	// 没有分档理由（规则显式配 evidence）→ 原文案
	if got := evidenceWhy(routeDecision{}, "证据告警并入"); got != "证据告警并入" {
		t.Errorf("无分档理由时不该改写文案，得到 %q", got)
	}
	// 有分档理由 → 必须拼进去
	got := evidenceWhy(routeDecision{tierWhy: "偶发重启：并入宿主做证据，不建单（5 分钟内 2 次触发）"}, "证据告警并入")
	if got == "证据告警并入" {
		t.Fatal("有分档理由时必须拼进文案：否则页面看不出这条是被平台降级的")
	}
	if !contains(got, "平台分档") || !contains(got, "5 分钟内 2 次触发") {
		t.Errorf("文案应含分档依据，得到 %q", got)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
