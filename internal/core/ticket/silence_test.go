package ticket

import "testing"

func TestSilenceMatches(t *testing.T) {
	labels := map[string]string{"app_id": "serving", "tier": "P1"}

	cases := []struct {
		name    string
		s       Silence
		rule    string
		team    string
		labels  map[string]string
		want    bool
	}{
		{
			name: "精确规则名命中",
			s:    Silence{RulePattern: `serving 库存耗尽（409）`},
			rule: "serving 库存耗尽（409）", team: "serving", labels: labels, want: true,
		},
		{
			name: "精确规则名不命中别的规则",
			s:    Silence{RulePattern: `serving 库存耗尽（409）`},
			rule: "serving 5xx 比例过高", team: "serving", labels: labels, want: false,
		},
		{
			name: "glob 前缀命中",
			s:    Silence{RulePattern: "serving*"},
			rule: "serving P95 延迟过高", team: "serving", labels: labels, want: true,
		},
		{
			name: "团队维度不匹配则不命中",
			s:    Silence{RulePattern: "serving*", Team: "platform"},
			rule: "serving P95 延迟过高", team: "serving", labels: labels, want: false,
		},
		{
			name: "团队匹配命中",
			s:    Silence{Team: "serving"},
			rule: "任意规则", team: "serving", labels: labels, want: true,
		},
		{
			name: "标签匹配命中",
			s:    Silence{Team: "serving", LabelKey: "app_id", LabelValue: "serving"},
			rule: "任意规则", team: "serving", labels: labels, want: true,
		},
		{
			name: "标签值不符不命中",
			s:    Silence{Team: "serving", LabelKey: "app_id", LabelValue: "other"},
			rule: "任意规则", team: "serving", labels: labels, want: false,
		},
		{
			name: "标签不存在不命中",
			s:    Silence{Team: "serving", LabelKey: "nope", LabelValue: "x"},
			rule: "任意规则", team: "serving", labels: labels, want: false,
		},
		{
			name: "转义后的特殊字符按字面匹配",
			s:    Silence{RulePattern: `a\[b\]c`},
			rule: "a[b]c", team: "t", labels: nil, want: true,
		},
		{
			name: "转义后不匹配未转义的同形字串",
			s:    Silence{RulePattern: `a\[b\]c`},
			rule: "aXbXc", team: "t", labels: nil, want: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.s.matches(c.rule, c.team, c.labels); got != c.want {
				t.Errorf("matches(%q, %q) = %v, want %v", c.rule, c.team, got, c.want)
			}
		})
	}
}
