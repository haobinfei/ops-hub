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
