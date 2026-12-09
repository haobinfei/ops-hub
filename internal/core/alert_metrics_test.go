package core

import (
	"path"
	"regexp"
	"testing"
)

// globToRegexp 的正确性判据只有一条：**和建单侧的 path.Match 结论一致**。
// 两边不一致，度量数字就与实际建单行为对不上，而这正是这组数字唯一的价值。
func TestGlobToRegexpMatchesPathMatch(t *testing.T) {
	patterns := []string{
		"*磁盘*", "*5xx*", "serving*", "*", "Node*Ready", "a?c", "\\*", "[ab]x", "[a-c]x", "?",
	}
	inputs := []string{
		"磁盘使用率过高", "网关 5xx 比例过高", "serving-gateway-5xx", "NodeNotReady", "abc", "ac",
		"*", "ax", "bx", "cx", "dx", "", "任意",
	}
	for _, p := range patterns {
		reStr, ok := globToRegexp(p)
		if !ok {
			t.Fatalf("模式 %q 转换失败（path.Match 本身能编译，不应该失败）", p)
		}
		re := regexp.MustCompile(reStr)
		for _, in := range inputs {
			want, err := path.Match(p, in)
			if err != nil {
				t.Fatalf("path.Match(%q, %q) 报错: %v", p, in, err)
			}
			if got := re.MatchString(in); got != want {
				t.Errorf("模式 %q 输入 %q: 正则=%v path.Match=%v（%s）", p, in, got, want, reStr)
			}
		}
	}
}

func TestGlobToRegexpRejectsBrokenPattern(t *testing.T) {
	for _, p := range []string{"[abc", `\`} {
		if _, ok := globToRegexp(p); ok {
			t.Errorf("模式 %q 应该判为无法转换（path.Match 也编译失败）", p)
		}
	}
}

// ratio 的除零行为：分母为 0 必须返回 0，不能是 NaN。
//
// 为什么值得单独测：这两个比例会乘 100 直接渲染到页面上，NaN 会显示成
// "NaN%"（本项目 12-09 有过页面显示异常值的教训）。而"窗口内没有触发事件"
// 是完全正常的初始状态 —— 新部署、刚配好规则时天天遇到。
func TestRatioDivisionByZero(t *testing.T) {
	cases := []struct {
		part, total int
		want        float64
	}{
		{0, 0, 0},    // 没有任何事件：不能 NaN
		{5, 0, 0},    // 分子有值但分母 0（不应出现，但也不能崩）
		{0, 10, 0},   // 全都没缺
		{3, 10, 0.3}, // 正常
		{10, 10, 1},  // 全缺
	}
	for _, c := range cases {
		if got := ratio(c.part, c.total); got != c.want {
			t.Errorf("ratio(%d,%d) = %v，期望 %v", c.part, c.total, got, c.want)
		}
	}
	// 显式确认不是 NaN（NaN != NaN，上面的 != 比较已经能抓到，这里加一条更直白）
	if r := ratio(0, 0); r != r {
		t.Error("ratio(0,0) 是 NaN —— 页面上会渲染成 NaN%")
	}
}
