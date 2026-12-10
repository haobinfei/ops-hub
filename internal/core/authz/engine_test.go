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

// US-302 的权限边界要能被钉住，而不是靠"看 roles.yaml 觉得对"。
//
// 判据与 canComment 完全一致：**ticket:write 或 ticket:comment** 都能评论。
// 不能断言"oncall 角色里有 ticket:comment 这一条" —— 运维有 ticket:write，
// 已经涵盖评论，再要求它多列一条是冗余配置。测的应该是**生效结果**，
// 不是配置字面（这正是"一份判据两处实现"的反面：判据只在这里，
// 与 canComment 的 or 语义对齐）。
//
// 三件事必须同时成立，缺一条 US-302 就不成立：
//
//	① 订阅者档（release）能评论 —— 否则"能评论"是空话（403）
//	② 订阅者档**不能**改状态 —— 否则"不能改状态"是空话
//	③ 只读角色（audit / readonly）不能评论 ——
//	   它们的定义是"不做任何写操作"，放开到 read 就让定义自相矛盾，
//	   而且在权限表上完全看不出来
func TestRolesSubscriberBoundary(t *testing.T) {
	r, err := LoadRoles()
	if err != nil {
		t.Fatalf("加载 roles.yaml 失败: %v", err)
	}
	has := func(roleName, cap string) bool {
		role, ok := r.Get(roleName)
		if !ok {
			t.Fatalf("角色 %s 缺失", roleName)
		}
		for _, c := range role.Caps {
			if c == cap || c == Wildcard {
				return true
			}
		}
		return false
	}
	// 生效的评论能力 = write 或 comment（与 core.canComment 同一判据）
	canComment := func(roleName string) bool {
		return has(roleName, TicketWrite) || has(roleName, TicketComment)
	}

	cases := []struct {
		name    string
		got     bool
		want    bool
		because string
	}{
		{"release 能评论", canComment("release"), true, "订阅者档要能评论（US-302「只能评论」）"},
		{"release 改状态", has("release", TicketWrite), false, "订阅者档不能改状态（US-302「不能改状态」）"},
		{"oncall 能评论", canComment("oncall"), true, "运维当然也能评论"},
		{"oncall 改状态", has("oncall", TicketWrite), true, "运维要能认领/解决/关闭"},
		{"audit 能评论", canComment("audit"), false, "审计是只读角色，不该能写时间线"},
		{"readonly 能评论", canComment("readonly"), false, "只读角色不该能写时间线"},
		{"readonly 改状态", has("readonly", TicketWrite), false, "只读角色不该能改状态"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %v，期望 %v（%s）", c.name, c.got, c.want, c.because)
		}
	}
	// release 是 US-302 新增的显式能力落点：必须写的是 ticket:comment，
	// 而不是"靠它恰好也有 ticket:write" —— 它没有 write，别让后人误以为有。
	if !has("release", TicketComment) {
		t.Error("release 须显式配 ticket:comment（这是 US-302 的订阅者档）")
	}
	if has("release", TicketWrite) {
		t.Error("release 不该有 ticket:write —— 有了它就等于能认领/解决/关闭")
	}
}

// sre 是通配角色，必须覆盖新加的 ticket:comment ——
// 否则"能改工单"的人反而不能评论，是最荒唐的那种权限缺漏。
func TestSreWildcardCoversTicketComment(t *testing.T) {
	r, err := LoadRoles()
	if err != nil {
		t.Fatal(err)
	}
	sre, _ := r.Get("sre")
	found := false
	for _, c := range sre.Caps {
		if c == Wildcard {
			found = true
		}
	}
	if !found {
		t.Fatal("sre 应为通配角色")
	}
	if _, ok := All[TicketComment]; !ok {
		t.Error("ticket:comment 必须在 caps.go 的 All 白名单里，否则 roles.yaml 写了会启动即报错")
	}
}

func TestMatchScope(t *testing.T) {
	scopes := []Scope{
		{Type: "team", ID: "serving", Caps: []string{"job:execute"}},
		{Type: "team", ID: "data", Caps: []string{"job:read"}},
	}

	cases := []struct {
		name   string
		global []string
		group  string
		cap    string
		want   bool
	}{
		{"全局通配放行任何资源", []string{"*"}, "serving", "asset:write", true},
		{"全局具体能力放行", []string{"job:read"}, "anything", "job:read", true},
		{"组内能力只在组内生效", []string{"job:read"}, "serving", "job:execute", true},
		{"组内能力不外溢", []string{"job:read"}, "data", "job:execute", false},
		{"没有归属就只剩全局", []string{"job:read"}, "", "job:execute", false},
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
