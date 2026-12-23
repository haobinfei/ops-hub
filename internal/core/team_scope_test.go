package core

import "testing"

func TestTeamScopesExactBeatsWildcard(t *testing.T) {
	sc := teamScopes{
		exact: map[[2]string]string{
			{"prod", "serving"}: "serving-prod",
			{"test", "serving"}: "serving-test",
		},
		wild: map[string]string{"serving": "serving-all", "platform": "platform-team"},
	}
	cases := []struct{ cluster, ns, want string }{
		{"prod", "serving", "serving-prod"},   // 精确优先
		{"test", "serving", "serving-test"},   // 不同集群同名 ns 可归不同团队
		{"dev", "serving", "serving-all"},     // 没有精确行时回退通配
		{"", "platform", "platform-team"},     // cluster 缺失（老标签）只命通配
		{"prod", "unknown", ""},               // 没有归属
		{"prod", "platform", "platform-team"}, // 跨集群通配
	}
	for _, c := range cases {
		if got := sc.TeamOf(c.cluster, c.ns); got != c.want {
			t.Errorf("TeamOf(%q, %q) = %q，期望 %q", c.cluster, c.ns, got, c.want)
		}
	}
}

func TestIncidentScopeClusterAware(t *testing.T) {
	sc := teamScopes{
		exact: map[[2]string]string{{"prod", "serving"}: "serving-prod"},
		wild:  map[string]string{"serving": "serving"},
	}
	// 我是 serving-prod：prod/serving 归我，但 test/serving 走通配归 serving，不算我的
	if got := incidentScopeBy(sc, []string{"serving-prod"}, []clusterNS{{"prod", "serving"}}, nil, nil); got != ScopeMine {
		t.Errorf("prod/serving 应命中 serving-prod，实际 %q", got)
	}
	if got := incidentScopeBy(sc, []string{"serving-prod"}, []clusterNS{{"test", "serving"}}, nil, nil); got != ScopeOther {
		t.Errorf("test/serving 只该命中通配团队 serving，对 serving-prod 应为 other，实际 %q", got)
	}
	// 我是 serving：test/serving 通过通配命中
	if got := incidentScopeBy(sc, []string{"serving"}, []clusterNS{{"test", "serving"}}, nil, nil); got != ScopeMine {
		t.Errorf("test/serving 应通过通配命中 serving，实际 %q", got)
	}
	// MyAffected 同样按 (cluster, namespace) 判定
	aff := myAffectedBy(sc, []string{"serving-prod"}, []clusterNS{{"prod", "serving"}, {"test", "serving"}}, nil)
	if len(aff) != 1 || aff[0].Value != "serving" {
		t.Errorf("MyAffected 应只列出 prod/serving 这一项，实际 %+v", aff)
	}
}
