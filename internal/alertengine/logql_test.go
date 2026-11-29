package alertengine

import "testing"

// SplitCondition 是页面画阈值线的入口。它和引擎判定必须是同一套拆法，
// 所以这里把边界钉住：带引号/管道符的 LogQL、科学计数法、没有比较条件。
func TestSplitCondition(t *testing.T) {
	cases := []struct {
		expr string
		base string
		op   string
		th   float64
		ok   bool
	}{
		{"up{namespace=\"serving\"} < 1", "up{namespace=\"serving\"}", "<", 1, true},
		{"sum by (service) (rate(x[1m])) / sum by (service) (rate(y[1m])) > 0.01",
			"sum by (service) (rate(x[1m])) / sum by (service) (rate(y[1m]))", ">", 0.01, true},
		{`sum(count_over_time({job="x"} |~ "panic: |fatal" [5m])) > 0`,
			`sum(count_over_time({job="x"} |~ "panic: |fatal" [5m]))`, ">", 0, true},
		{"increase(x_total[15m]) >= 1e3", "increase(x_total[15m])", ">=", 1000, true},
		{"max(up) != 1", "max(up)", "!=", 1, true},
		// 没带比较条件：照原样整条当查询（页面仍然要画图）
		{"rate(errors_total[5m])", "rate(errors_total[5m])", "", 0, false},
		// 比较符在标签匹配里，不能当成尾部条件拆开
		{`x{code=~"5.."} > 0`, `x{code=~"5.."}`, ">", 0, true},
	}
	for _, c := range cases {
		base, op, th, ok := SplitCondition(c.expr)
		if ok != c.ok || base != c.base || op != c.op || th != c.th {
			t.Errorf("SplitCondition(%q) = (%q, %q, %v, %v)，期望 (%q, %q, %v, %v)",
				c.expr, base, op, th, ok, c.base, c.op, c.th, c.ok)
		}
	}
}
