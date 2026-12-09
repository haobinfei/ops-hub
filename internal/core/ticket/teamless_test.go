package ticket

import "testing"

// findHost 与 absorbHosts 的作用域必须同口径 —— 一个按团队、一个按集群的话，
// 同一张孤儿单会在建单阶段找一个宿主、在吸收阶段找另一个。
func TestAbsorbScopeModeMatchesFindHost(t *testing.T) {
	cases := []struct {
		name     string
		teamless bool
		cross    bool
		want     int
	}{
		{"默认：同团队", false, false, 0},
		{"跨团队证据：按集群", false, true, 1},
		{"无团队：按集群（缺则不限制）", true, false, 2},
		{"两个都开：无团队优先", true, true, 2},
	}
	for _, c := range cases {
		s := NewStore(nil).WithTeamlessAlerts(c.teamless).WithCrossTeamEvidence(c.cross)
		if got := s.absorbScopeMode(); got != c.want {
			t.Errorf("%s: scopeMode=%d，期望 %d", c.name, got, c.want)
		}
	}
}
