package release

import "testing"

func TestParseSemver(t *testing.T) {
	good := []string{"0.8.0", "v1.2.3-beta.1", "2.0", "1.2.3+build.5"}
	for _, s := range good {
		if _, ok := ParseSemver(s); !ok {
			t.Errorf("应能解析 %q", s)
		}
	}
	for _, s := range []string{"", "abc", "1", "1.x.0", "-1.0.0"} {
		if _, ok := ParseSemver(s); ok {
			t.Errorf("不应解析 %q", s)
		}
	}
}

func TestSemverCompare(t *testing.T) {
	less := [][2]string{{"0.7.0", "0.8.0"}, {"0.8.0", "0.10.0"}, {"0.8.0-beta.1", "0.8.0"}, {"0.8.0-beta.1", "0.8.0-beta.2"}}
	for _, p := range less {
		a, _ := ParseSemver(p[0])
		b, _ := ParseSemver(p[1])
		if a.Compare(b) != -1 || b.Compare(a) != 1 {
			t.Errorf("%s 应小于 %s", p[0], p[1])
		}
	}
	a, _ := ParseSemver("0.8.0")
	b, _ := ParseSemver("v0.8.0")
	if a.Compare(b) != 0 {
		t.Error("v 前缀不应影响相等")
	}
}

func TestMatchConstraint(t *testing.T) {
	cases := []struct {
		ver, c string
		want   bool
	}{
		{"0.8.0", ">=0.7.0", true},
		{"0.7.0", ">=0.7.0", true},
		{"0.6.9", ">=0.7.0", false},
		{"0.8.0", ">=0.7.0,<0.9.0", true},
		{"0.9.0", ">=0.7.0,<0.9.0", false},
		{"0.8.0", ">= 0.7.0", true},
		{"0.8.0", "", true},
		{"0.8.0", "*", true},
		{"0.8.0", "=0.8.0", true},
		{"0.8.0", ">0.8.0", false},
		{"bad", ">=0.1.0", false},
		{"0.8.0", "not-a-constraint", false},
	}
	for _, c := range cases {
		if got := MatchConstraint(c.ver, c.c); got != c.want {
			t.Errorf("MatchConstraint(%q, %q) = %v，期望 %v", c.ver, c.c, got, c.want)
		}
	}
}
