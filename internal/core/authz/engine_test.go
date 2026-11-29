package authz

import "testing"

func TestLoadRolesValidatesCaps(t *testing.T) {
	r, err := LoadRoles()
	if err != nil {
		t.Fatalf("内置 roles.yaml 应该能加载: %v", err)
	}
	sre, ok := r.Get("sre")
	if !ok || len(sre.Caps) == 0 {
		t.Fatal("sre 角色缺失")
	}
	if _, ok := r.Get("oncall"); !ok {
		t.Fatal("oncall 角色缺失")
	}
}

func TestMatchScope(t *testing.T) {
	scopes := []Scope{
		{Type: "busi_group", ID: "serving", Caps: []string{"job:approve"}},
		{Type: "busi_group", ID: "data", Caps: []string{"job:read"}},
	}

	cases := []struct {
		name    string
		global  []string
		group   string
		cap     string
		want    bool
	}{
		{"全局通配放行任何资源", []string{"*"}, "serving", "asset:write", true},
		{"全局具体能力放行", []string{"job:read"}, "anything", "job:read", true},
		{"组内能力只在组内生效", []string{"job:read"}, "serving", "job:approve", true},
		{"组内能力不外溢", []string{"job:read"}, "data", "job:approve", false},
		{"没有归属就只剩全局", []string{"job:read"}, "", "job:approve", false},
		{"没有任何角色的人一律拒绝", nil, "serving", "asset:write", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := matchScope(c.global, scopes, c.group, c.cap); got != c.want {
				t.Fatalf("matchScope(%v, group=%q, cap=%q) = %v, want %v", c.global, c.group, c.cap, got, c.want)
			}
		})
	}
}
