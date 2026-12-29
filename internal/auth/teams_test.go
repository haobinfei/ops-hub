package auth

import "testing"

// 团队名的唯一规则（1–64 位小写字母、数字、-、_）。
// 与 core 侧 validID、前端 TEAM_NAME_RE 同口径；这里钉住 authd 自己这份，
// 防止三处口径漂移（团队名是工单/告警/权限里的归属值，改规则必须三处一起改）。
func TestValidTeamName(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"普通名", "serving", true},
		{"带连字符与下划线", "team_dev-01", true},
		{"纯数字", "123", true},
		{"空", "", false},
		{"超长 65 位", "a65aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", false},
		{"大写", "Serving", false},
		{"空格", "has space", false},
		{"斜杠", "a/b", false},
		{"中文", "平台", false},
		{"点号", "a.b", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := validTeamName(c.in); got != c.want {
				t.Fatalf("validTeamName(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}
