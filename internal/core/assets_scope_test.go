package core

import "testing"

// 资产可见范围的三条边界：全局放行、多团队取交集、无团队只给全局。
// 最后一条最容易被写错 —— 一旦「无团队」被当成「大家都能看」，
// 隔离就等于没有：新加的服务在归属团队之前对所有团队都可见。
func TestAssetScopeScoped(t *testing.T) {
	global := assetScope{global: true}
	if !global.scoped(nil) {
		t.Error("全局权限应该能看到没有归属团队的记录")
	}
	if !global.scoped([]string{"任意团队"}) {
		t.Error("全局权限应该能看到任何团队")
	}

	limited := assetScope{teams: map[string]bool{"serving": true}}
	cases := []struct {
		name  string
		teams []string
		want  bool
	}{
		{"命中所属团队", []string{"serving"}, true},
		{"不属于我的团队", []string{"platform"}, false},
		{"多团队有交集即可见", []string{"platform", "serving"}, true},
		{"无归属团队只给全局", nil, false},
		{"空团队列表同样不给", []string{}, false},
	}
	for _, c := range cases {
		if got := limited.scoped(c.teams); got != c.want {
			t.Errorf("%s: scoped(%v) = %v, 期望 %v", c.name, c.teams, got, c.want)
		}
	}
}
