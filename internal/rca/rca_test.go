package rca

import (
	"strings"
	"testing"
	"time"

	"github.com/haobinfei/ops-hub/internal/alertengine"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

// 这三个函数是「模型输出 → 页面/结论字段」的收口，错了不会报错，
// 只会让值班人看到半句证据或者把阈值误报当成故障——必须用用例锁住。

func TestParseQLConditionGreedy(t *testing.T) {
	// 标签匹配器里的 != 不能被当成比较符，否则表达式会被截成半截，
	// 反推出的起点全是错的（而且看起来像正常数据）。
	c, ok := parseQLCondition(`sum(rate(http_requests_total{code!="200"}[5m])) > 0.05`)
	if !ok {
		t.Fatal("应当能拆出条件")
	}
	if c.Op != ">" || c.Threshold != 0.05 {
		t.Fatalf("拆错了: op=%q threshold=%v", c.Op, c.Threshold)
	}
	if !strings.Contains(c.Expr, `code!="200"`) {
		t.Fatalf("表达式被截断: %q", c.Expr)
	}

	if _, ok := parseQLCondition(`up{job="x"}`); ok {
		t.Fatal("没有比较符的表达式不该被猜出一个条件")
	}
}

func TestQueueDelayClamp(t *testing.T) {
	cases := []struct {
		forSec int
		want   time.Duration
	}{
		{0, queueMinDelay},     // for=0 也要等一个最短窗口
		{60, 90 * time.Second}, // 60s for + 30s eval
		{300, queueMaxDelay},   // 5m for 会超过上限，压到 180s
		{600, queueMaxDelay},   // 10m 同理
	}
	for _, c := range cases {
		got := queueDelay([]alertengine.Rule{{For: time.Duration(c.forSec) * time.Second}})
		if got != c.want {
			t.Errorf("for=%ds: got %s want %s", c.forSec, got, c.want)
		}
	}
}

func TestRenderAndCondense(t *testing.T) {
	raw := `{"conclusion":"redis 集群失联导致全站 5xx","candidates":[` +
		`{"cause":"redis cluster_state=0","evidence":"redis_cluster_state 6 个 pod 12:26 由 1→0","verify":"查 redis 日志"},` +
		`{"cause":"网关熔断放大错误","evidence":"circuit open 20 条","verify":"看 gateway 日志"}],` +
		`"verdict":"real_incident","history_consistency":"conflict","verify_first":"确认 redis 槽位"}`

	if v := verdictOf(raw); v != "real_incident" {
		t.Fatalf("verdict=%q", v)
	}
	rendered := renderStructuredAnalysis(raw)
	if rendered == "" {
		t.Fatal("结构化结论应当能渲染")
	}
	if !strings.Contains(rendered, "**结论**") || !strings.Contains(rendered, "与历史结论") {
		t.Fatalf("渲染缺少关键段落:\n%s", rendered)
	}
	brief := condenseAnalysis(rendered, rootCauseChars)
	if !strings.Contains(brief, "redis 集群失联") {
		t.Fatalf("摘要丢了结论: %q", brief)
	}
	// 证据与验证不该进 root_cause：结论字段只放「为什么」
	if strings.Contains(brief, "12:26") || strings.Contains(brief, "查 redis 日志") {
		t.Fatalf("摘要混进了证据/验证: %q", brief)
	}
}

func TestVerdictRejectsUnknown(t *testing.T) {
	// 非法枚举必须当「没给」，不能猜成真故障——猜错方向会让值班人不处理真事故。
	if v := verdictOf(`{"conclusion":"x","verdict":"REAL INCIDENT"}`); v != "" {
		t.Fatalf("非法 verdict 不该被接受: %q", v)
	}
}

func TestDependencyComponents(t *testing.T) {
	got := dependencyComponents([]playbook{
		{DependsOn: "redis,postgres"},
		{DependsOn: " Redis , "},
	})
	want := []string{"postgres", "redis"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestStripInlineToolRefs(t *testing.T) {
	in := "结论正常 << {\"type\":\"promql\",\"tool_name\":\"x\"} >> 结束"
	out := stripInlineToolRefs(in)
	if strings.Contains(out, "<<") {
		t.Fatalf("内部引用没清掉: %q", out)
	}
	if !strings.Contains(out, "结论正常") || !strings.Contains(out, "结束") {
		t.Fatalf("正文被误删: %q", out)
	}
}

func TestTicketClass(t *testing.T) {
	// 求值结果优先；老单没有时只在「恰好一个类别」时退回告警类别，
	// 多类别拼出来不是「本单属于哪类」。
	if got := ticketClass("dependency", nil); got != "dependency" {
		t.Fatalf("求值结果应优先: %q", got)
	}
	one := []ticket.TicketAlert{{FaultClass: "service"}}
	if got := ticketClass("", one); got != "service" {
		t.Fatalf("单一告警类别应可用: %q", got)
	}
	two := []ticket.TicketAlert{{FaultClass: "service"}, {FaultClass: "dependency"}}
	if got := ticketClass("", two); got != "" {
		t.Fatalf("多类别不应猜: %q", got)
	}
}

// isRangeExpr 判的是"表达式的值是不是一段窗口内的变化量"（US-505）。
//
// 判错的代价是双向的，但**漏认的代价小得多**：
//
//	漏认 → 少给模型一句"起点只是上界"的提示（模型仍拿到反推的起点，只是不知道它偏晚）
//	错认 → 给模型一句不成立的不确定性说明，反而干扰它对因果顺序的判断
//
// 所以这里宁可保守：只认真正的区间函数名，且必须带词边界。
func TestIsRangeExpr(t *testing.T) {
	for _, c := range []struct {
		expr string
		want bool
	}{
		// 区间函数：值是窗口内的变化量/统计量
		{`increase(container_restarts_total{app="api"}[5m]) > 0`, true},
		{`delta(node_memory_bytes[10m]) > 1e8`, true},
		{`rate(http_requests_total{code="200"}[1m]) < 1`, true},
		{`irate(cpu_usage[5m]) > 0.9`, true},
		{`idelta(x[5m]) != 0`, true},
		{`changes(up[30m]) > 2`, true},
		{`resets(counter[1h]) > 0`, true},
		{`deriv(disk_used[15m]) > 0`, true},
		{`sum by (pod) (increase(restarts_total[5m])) > 3`, true},
		// 瞬时值：不是区间函数，反推的起点就是精确的
		{`up == 0`, false},
		{`container_memory_working_set_bytes > 1e9`, false},
		{`rate_limit_exceeded > 5`, false}, // 名字里有 rate 但不是 rate(
		{`derivative_metric > 0`, false},   // 前缀不是词边界
		{`redis_memory_used_bytes / redis_memory_max_bytes > 0.9`, false},
	} {
		if got := isRangeExpr(c.expr); got != c.want {
			t.Errorf("isRangeExpr(%q): 期望 %v，得到 %v", c.expr, c.want, got)
		}
	}
}

// rangeWindowOf 取窗口长度：取不到返回 0（不猜），取到要能处理 PromQL 的
// d/w/y 单位（time.ParseDuration 认不得 d，用了就会静默取不到）。
func TestRangeWindowOf(t *testing.T) {
	for _, c := range []struct {
		expr string
		want time.Duration
	}{
		{`increase(x[5m]) > 0`, 5 * time.Minute},
		{`increase(x[90s]) > 0`, 90 * time.Second},
		{`delta(x[1h]) > 0`, time.Hour},
		{`increase(x[1h30m]) > 0`, 90 * time.Minute},
		{`increase(x[1d]) > 0`, 24 * time.Hour},
		{`increase(x[2w]) > 0`, 14 * 24 * time.Hour},
		{`increase(x[500ms]) > 0`, 500 * time.Millisecond},
		// 嵌套：取最长那个（决定"能往回错多久"）
		{`increase(sum_over_time(x[1h])[5m]) > 0`, time.Hour},
		// 取不到 → 0，交由文案说"一个区间窗口"，不编数字
		{`up == 0`, 0},
		{`increase(x[$window]) > 0`, 0},
	} {
		if got := rangeWindowOf(c.expr); got != c.want {
			t.Errorf("rangeWindowOf(%q): 期望 %v，得到 %v", c.expr, c.want, got)
		}
	}
}

// 文案在取不到窗口时**不许编数字**（US-505 与前一轮"不许指标撒谎"同一条纪律）。
func TestRangeWindowTextDoesNotInvent(t *testing.T) {
	if got := rangeWindowText(`increase(x[5m]) > 0`); !strings.Contains(got, "5") {
		t.Errorf("能取到窗口时应说出具体长度，得到 %q", got)
	}
	got := rangeWindowText(`increase(x[$w]) > 0`)
	if strings.ContainsAny(got, "0123456789") {
		t.Errorf("取不到窗口时不许编一个数字（那会让模型把没查过的值当事实），得到 %q", got)
	}
}

// persistent 判定必须**可达**（这是本轮修掉的真实缺陷）。
//
// 原判据是 `firedAt.Sub(earliest) > symptomMaxAge`（6 小时），而 findOnset
// 只在 [firedAt-30m, firedAt] 里取样 —— 30 分钟永远不可能大于 6 小时，
// 于是整个分支恒为 false，配套的 SQL、prompt 文案、holmes 提示全是死代码。
//
// ⚠️ 这里**必须断言行为，不能只断言常量间的关系**：
// 注入验证时发现，只断言"symptomEdgeSlack < symptomLookback"之类，
// 把判据改回旧的 `firedAt.Sub(earliest) > symptomMaxAge` 之后**依然全绿**
// （常量一个都没动），而缺陷已经回归。所以判据被抽成纯函数 onsetIsPersistent
// 就是为了让这条能真断到。
func TestPersistentJudgementIsReachable(t *testing.T) {
	// 常量自身的合理性（保留，但**不是**这条测试的主体）
	if symptomEdgeSlack <= 0 {
		t.Fatal("symptomEdgeSlack 必须为正：为 0 时采样恰好对齐才会命中，判定几乎不可达")
	}
	if symptomEdgeSlack >= symptomLookback {
		t.Fatalf("容忍度 %v 不该大于等于回看窗 %v：过大的容忍度会让任何越界点都判成 persistent",
			symptomEdgeSlack, symptomLookback)
	}
	if symptomEdgeSlack < symptomStep*time.Second {
		t.Errorf("容忍度 %v 小于一个采样步长（%ds）：单点采样对齐就会误判为持续越界",
			symptomEdgeSlack, symptomStep)
	}

	// 主体：行为断言
	fired := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	from := fired.Add(-symptomLookback)
	// ① 越界点落在窗口起点 → 整段都在越界，必须判 persistent
	//    （这是旧判据永远给不出的结果：30 分钟 > 6 小时为假）
	if !onsetIsPersistent(from, from) {
		t.Error("越界点正好落在回看窗起点，必须判为持续越界：\n" +
			"旧判据（firedAt-earliest > 6 小时）在这里恒为假 —— 那不是\"没有持续越界\"，\n" +
			"是这道判定压根不可达（正是本轮修掉的缺陷）")
	}
	// ② 略晚于起点但在容忍度内 → 同样是"整段都在越界"
	if !onsetIsPersistent(from.Add(symptomEdgeSlack), from) {
		t.Error("越界点在容忍度内（采样对齐误差）应仍判持续越界")
	}
	// ③ 窗口中部才越界 → 这是真的新起点，不能判 persistent
	mid := from.Add(symptomLookback / 2)
	if onsetIsPersistent(mid, from) {
		t.Errorf("越界点在窗口中部（%v）是新起点，不该判为持续越界：\n"+
			"判宽了会把普通故障说成\"阈值配错\"，模型直接不处理真事故", mid)
	}
	// ④ 贴着触发时刻 → 明确的新起点
	if onsetIsPersistent(fired.Add(-time.Second), from) {
		t.Error("越界点就在告警触发前一刻，是新起点，不能判持续越界")
	}
	// ⑤ 零值（没扫到）不该判 persistent —— 那是"没查到"，与"一直在越界"是两件事
	if onsetIsPersistent(time.Time{}, from) {
		t.Error("没扫到越界点（零值）不该判持续越界：\n" +
			"判错方向会让模型以为\"指标一直异常\"，从而放过一次真故障")
	}
}

// 区间函数反推的起点必须落成 range_expr（不是 rule_expr），
// 否则 prompt 里那段"只是上界"的说明永远不会出现。
func TestResolveSymptomSourceForRangeExpr(t *testing.T) {
	// 判据与落库分支必须用同一个函数：这里断言 isRangeExpr 就是那个判据。
	// （落库那一行在 ResolveSymptomStart 里，需要真连库才能跑，见 #19。）
	if !isRangeExpr(`increase(restarts_total[5m]) > 0`) {
		t.Fatal("区间函数必须被认出来，否则永远落成 rule_expr，US-505 的提示不会出现")
	}
	if isRangeExpr(`up == 0`) {
		t.Fatal("瞬时值不该被认成区间函数：会给模型一句不成立的不确定性说明")
	}
}
