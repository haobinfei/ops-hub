package faulttree

import (
	"testing"
	"time"
)

// 重启分档：page 已从字典删除，"立刻叫人"改由 severity=S1 表达
// （S1 的升级时长默认 5 分钟，等价于立刻叫人，但只有一套机制）。
func TestRestartNotify(t *testing.T) {
	cases := []struct {
		name          string
		restarts, oom int
		wantNotify    Notify
		wantSeverity  string
	}{
		{"偶发重启 → 证据", 1, 0, NotifyEvidence, ""},
		{"3 次仍算偶发", 3, 0, NotifyEvidence, ""},
		{"4 次 → 建单", 4, 0, NotifyTicket, ""},
		{"10 次仍按规则严重度", 10, 0, NotifyTicket, ""},
		{"11 次 → S1（等价于叫人）", 11, 0, NotifyTicket, "S1"},
		{"连续 OOM 3 次 → S1", 2, 3, NotifyTicket, "S1"},
		{"0 次（规则写错）→ 中间档", 0, 0, NotifyTicket, ""},
	}
	for _, c := range cases {
		got := RestartNotify(c.restarts, c.oom)
		if got.Notify != c.wantNotify || got.Severity != c.wantSeverity {
			t.Errorf("%s: 得到 notify=%s severity=%q，期望 %s / %q",
				c.name, got.Notify, got.Severity, c.wantNotify, c.wantSeverity)
		}
		if got.Reason == "" {
			t.Errorf("%s: 应给出理由（页面上要显示为什么这么分）", c.name)
		}
		if got.Notify == "" || !got.Notify.Valid() {
			t.Errorf("%s: 分档结果必须是合法级别，得到 %q", c.name, got.Notify)
		}
	}
}

func TestIsRestartRule(t *testing.T) {
	for _, r := range []string{"Pod 重启次数异常", "container_restart", "OOMKilled 连续", "Redis 内存"} {
		want := r != "Redis 内存"
		if got := IsRestartRule(r); got != want {
			t.Errorf("%q: 期望 %v，得到 %v", r, want, got)
		}
	}
}

// page 不该再出现在合法值里；存量 page 要走默认值落到 ticket
func TestNotifyNoPage(t *testing.T) {
	if Notify("page").Valid() {
		t.Error("page 已删除，不该是合法级别")
	}
	if Notify("page").IsEvidence() {
		t.Error("page 不是 evidence")
	}
	if !Notify("ticket").Valid() || !Notify("evidence").Valid() {
		t.Error("ticket / evidence 应合法")
	}
	if Notify("").Valid() {
		t.Error("空值不该合法（调用方走默认 ticket）")
	}
}

func TestIsOOMRule(t *testing.T) {
	// OOM 类必须与"普通重启"分开：普通重启也算进 oomStreak 的话，
	// 一台机器重启 3 次就会被判成"连续 3 次 OOMKilled"→ S1 叫人。
	for _, c := range []struct {
		rule string
		want bool
	}{
		{"容器 OOMKilled", true},
		{"oom_killed_count", true},
		{"Pod 重启次数异常", false},
		{"container_restart", false},
		{"Redis 内存高", false},
	} {
		if got := IsOOMRule(c.rule); got != c.want {
			t.Errorf("IsOOMRule(%q): 期望 %v，得到 %v", c.rule, c.want, got)
		}
	}
}

// SummarizeRestarts 是"重启次数 + 时间分布"的唯一实现。
func TestSummarizeRestarts(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	events := []RestartEvent{
		{Rule: "Pod 重启次数异常", At: base.Add(-30 * time.Minute)},            // 窗口外（太早）
		{Rule: "Pod 重启次数异常", At: base.Add(-4 * time.Minute), Value: 1},   // 窗口内
		{Rule: "容器 OOMKilled", At: base.Add(-3 * time.Minute), Value: 2}, // 窗口内 + OOM
		{Rule: "Pod 重启次数异常", At: base.Add(-1 * time.Minute), Value: 12},  // 窗口内，最大 value
		{Rule: "容器 OOMKilled", At: base.Add(2 * time.Minute), Value: 3},  // 窗口外（未来：时钟漂移）
	}
	from, to := base.Add(-EventWindow), base

	st := SummarizeRestarts(events, from, to, 0)
	if st.Count != 3 {
		t.Errorf("窗口内应数出 3 次，得到 %d（窗口 [from,to) 的边界处理）", st.Count)
	}
	if st.OOMCount != 1 {
		t.Errorf("OOM 类应数出 1 次，得到 %d", st.OOMCount)
	}
	if st.OOMStreak() != 1 {
		t.Errorf("OOMStreak 应与 OOMCount 同口径，得到 %d", st.OOMStreak())
	}
	if st.MaxValue != 12 {
		t.Errorf("MaxValue 应取窗口内最大值 12，得到 %v", st.MaxValue)
	}
	if !st.FirstAt.Equal(base.Add(-4 * time.Minute)) {
		t.Errorf("FirstAt 应是窗口内最早一条，得到 %v", st.FirstAt)
	}
	if !st.LastAt.Equal(base.Add(-1 * time.Minute)) {
		t.Errorf("LastAt 应是窗口内最晚一条，得到 %v", st.LastAt)
	}
	// 间隔：-4→-3 = 1min，-3→-1 = 2min
	if st.MaxGap != 2*time.Minute {
		t.Errorf("MaxGap 应是 2 分钟，得到 %v", st.MaxGap)
	}
	if len(st.Events) != 3 || st.Truncated {
		t.Errorf("Events 应有 3 条且未截断，得到 %d 条 truncated=%v", len(st.Events), st.Truncated)
	}
}

// 边界：窗口起点闭合、终点开放。写反的话"正好在 5 分钟前那一次"会时有时无。
//
// ⚠️ 这里必须断言**收进了哪几条**，不能只断条数：
// 注入验证时发现，只断 Count 时把条件写成 `!After(from) || After(to)`
// （起点被排除、终点被收进）依然是绿的 —— 两种口径下"3 条里正好 2 条"
// 都会成立，只是收进的那两条不同。判据的边界必须按集合断言。
func TestSummarizeRestartsWindowBoundary(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	from, to := base.Add(-EventWindow), base
	atFrom := from // 正好在起点 → 算（闭）
	atTo := to     // 正好是"现在" → 不算（开）
	atNear := to.Add(-time.Second)
	events := []RestartEvent{
		{Rule: "重启", At: atFrom},
		{Rule: "重启", At: atTo},
		{Rule: "重启", At: atNear},
	}
	st := SummarizeRestarts(events, from, to, 0)
	if st.Count != 2 {
		t.Fatalf("窗口 [from, to) 应数出 2 次（起点算、终点不算），得到 %d", st.Count)
	}
	// 断言收进的正是"起点"与"差一秒那条"，且不含终点。
	var gotFrom, gotTo bool
	for _, e := range st.Events {
		if e.Equal(atFrom) {
			gotFrom = true
		}
		if e.Equal(atTo) {
			gotTo = true
		}
	}
	if !gotFrom {
		t.Error("正好落在窗口起点的那一次必须被收进（from 是闭区间）：\n" +
			"排掉它，\"刚好 5 分钟前的那一次重启\"会时有时无，而次数决定分档")
	}
	if gotTo {
		t.Error("正好落在窗口终点（现在）的那一次不该被收进（to 是开区间）：\n" +
			"收进它会把时钟漂移产生的\"未来\"事件也算成重启")
	}
	if !st.LastAt.Equal(atNear) {
		t.Errorf("LastAt 应是窗口内最晚那条（%v），得到 %v —— 口径写反时会变成终点那条", atNear, st.LastAt)
	}
}

// 截断必须显式标记：否则页面上"画了 2 个刻度"会被读成"只重启了 2 次"。
func TestSummarizeRestartsTruncates(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	var events []RestartEvent
	for i := 0; i < 10; i++ {
		// 从 -1s 起（不能落在 base 上：窗口终点是开放的，那条本就不该被数进来）
		events = append(events, RestartEvent{Rule: "重启", At: base.Add(-time.Duration(i+1) * time.Second)})
	}
	st := SummarizeRestarts(events, base.Add(-time.Hour), base, 3)
	if st.Count != 10 {
		t.Errorf("截断只该影响明细，Count 仍须是 10，得到 %d", st.Count)
	}
	if len(st.Events) != 3 || !st.Truncated {
		t.Errorf("Events 应截到 3 条且标记已截断，得到 %d 条 truncated=%v", len(st.Events), st.Truncated)
	}
}

// 乱序输入也必须输出升序的时刻列表（画图要用）。
func TestSummarizeRestartsSortsEvents(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	events := []RestartEvent{
		{Rule: "重启", At: base.Add(-1 * time.Minute)},
		{Rule: "重启", At: base.Add(-5 * time.Minute)},
		{Rule: "重启", At: base.Add(-3 * time.Minute)},
	}
	st := SummarizeRestarts(events, base.Add(-time.Hour), base, 0)
	for i := 1; i < len(st.Events); i++ {
		if st.Events[i].Before(st.Events[i-1]) {
			t.Fatalf("Events 必须升序，第 %d 个比前一个小：%v < %v", i, st.Events[i], st.Events[i-1])
		}
	}
}

// 「次数」与「触发值」是两个不同的数，不能混。
//
// 这条测试锁住一个真实的误判路径：`restarts_total > 0` 这类规则的 value 是
// **累计计数器**（可能是 37），如果拿它当次数，一次普通重启就会被判成 S1。
func TestRestartCountIsNotMaxValue(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	events := []RestartEvent{
		{Rule: "容器累计重启计数 > 0", At: base.Add(-1 * time.Minute), Value: 37},
	}
	st := SummarizeRestarts(events, base.Add(-time.Hour), base, 0)
	if st.Count != 1 {
		t.Fatalf("次数只该按触发条数算，得到 %d", st.Count)
	}
	if st.MaxValue != 37 {
		t.Fatalf("MaxValue 应原样保留 37（那是量级，不是次数），得到 %v", st.MaxValue)
	}
	// 分档必须用 Count：1 次 → evidence，而不是被 37 影响
	if d := RestartNotify(st.Count, st.OOMStreak()); d.Notify != NotifyEvidence {
		t.Errorf("1 次重启应按 Count 判为 evidence，得到 %s（是不是拿 value 当次数了？）", d.Notify)
	}
}

// IsEventRule 决定"这条告警用不用事件窗聚合"（US-503）。
//
// 最关键的一条不变式：**IsEventRule 必须是 IsRestartRule 的超集**。
// 分档说这条算重启（要按次数判 S1），聚合却说不算事件型（按 2 小时窗并），
// 于是同一批重启告警在分档与聚合上用了两个窗口 —— 而 EventWindow 存在的
// 全部意义就是它们必须一致。
func TestIsEventRuleCoversRestartRule(t *testing.T) {
	restartRules := []string{
		"Pod 重启次数异常", "container_restart", "容器 OOMKilled",
		"oom_killed_count", "Restart 次数超过阈值",
	}
	for _, r := range restartRules {
		if !IsRestartRule(r) {
			t.Fatalf("%q 应被判为重启类（前提错了，本用例无意义）", r)
		}
		if !IsEventRule(r) {
			t.Errorf("%q 是重启类却不被判为事件型：\n"+
				"分档会按事件窗数次数判 S1，聚合却用 2 小时窗 —— "+
				"同一批告警两处用了不同窗口，而两处代码单看都对", r)
		}
	}
}

func TestIsEventRule(t *testing.T) {
	for _, c := range []struct {
		rule string
		want bool
	}{
		// 点事件：一下就过去，没有持续状态
		{"Pod 重启次数异常", true},
		{"容器 CrashLoopBackOff", true},
		{"crashloop detected", true},
		{"探针失败率过高", true},
		{"liveness probe failed", true},
		{"Pod Evicted 事件", true},
		// 状态型：有持续状态，该用 DefaultWindow（2 小时）
		{"网关 5xx 比例过高", false},
		{"CPU 使用率持续偏高", false},
		{"磁盘使用率 > 90%", false},
		{"Redis 内存高", false},
		{"数据库连接打满", false},
	} {
		if got := IsEventRule(c.rule); got != c.want {
			t.Errorf("IsEventRule(%q): 期望 %v，得到 %v", c.rule, c.want, got)
		}
	}
}

// 窗口取值本身钉住：20 分钟是 PRD 05 §六.4 拍板的中位值，
// 改成别的值必须是有意的（两端各有明确后果，见常量注释）。
func TestEventWindowIsTwentyMinutes(t *testing.T) {
	if EventWindow != 20*time.Minute {
		t.Errorf("事件窗应为 20 分钟（PRD 05 §六.4 建议区间 15~30 的中位），得到 %v", EventWindow)
	}
}
