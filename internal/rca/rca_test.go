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
