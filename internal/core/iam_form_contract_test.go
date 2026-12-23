package core

// 用户与权限 → 团队页签的表单控件必须带 id 或 name。
// Chrome DevTools 会对「既无 id 也无 name 的 form field」发 warning：
// 「A form field element has neither an id nor a name attribute…」——虽不阻塞功能，
// 但会在 Issues 面板持续刷告警，容易被误当成页面报错。
// 这里钉住团队页 4 类控件（成员角色下拉 / 成员搜索框 / 添加角色下拉 / namespace 输入框）。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTeamPageFormControlsHaveIdOrName(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "web/src/views/Iam.vue"))
	if err != nil {
		t.Fatalf("读 Iam.vue 失败：%v", err)
	}
	src := string(raw)
	for _, want := range []string{
		`name="team-member-role"`,
		`name="team-member-select"`,
		`name="team-add-role"`,
		`name="team-cluster"`,
		`name="team-namespace"`,
		`id="team-name"`,
		`name="team-name"`,
		`id="team-description"`,
		`name="team-description"`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("Iam.vue 团队页签缺少 %s —— Chrome 会报 form field 无 id/name 警告", want)
		}
	}
	// 每个带 class 的团队页控件同时应有动态 id
	for _, want := range []string{
		`:id="'team-member-role-'`,
		`:id="'team-member-select-'`,
		`:id="'team-add-role-'`,
		`:id="'team-cluster-'`,
		`:id="'team-namespace-'`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("Iam.vue 团队页签缺少 %s（动态 id）", want)
		}
	}
}

// TestTeamPageHandlesEmptyArrays 断言团队页不会因 null 数组抛
// "Cannot read properties of null (reading 'length')"。
//
// 两处根因都要堵：
//  1. 后端 ListTeams / ListBindings 用 `var out []T` 时，零行返回 nil → JSON `null`；
//  2. 前端直接读 access.groups.length / t.members.length / t.namespaces.length；
//     且 watch(tab) 漏了 teams（从用户页切到团队页时不会重新加载）。
func TestTeamPageHandlesEmptyArrays(t *testing.T) {
	root := repoRoot(t)
	store, err := os.ReadFile(filepath.Join(root, "internal/core/authz/store.go"))
	if err != nil {
		t.Fatalf("读 authz/store.go 失败：%v", err)
	}
	storeSrc := string(store)
	if !strings.Contains(storeSrc, "out := []*Team{}") {
		t.Error("ListTeams 必须用非 nil 空切片初始化（零团队时返回 [] 而不是 null）")
	}
	if strings.Count(storeSrc, "out := []Binding{}") < 2 {
		t.Error("BindingsFor / ListBindings 必须用非 nil 空切片初始化（零绑定返回 [] 而不是 null）")
	}

	raw, err := os.ReadFile(filepath.Join(root, "web/src/views/Iam.vue"))
	if err != nil {
		t.Fatalf("读 Iam.vue 失败：%v", err)
	}
	vue := string(raw)
	for _, want := range []string{
		"Array.isArray(d.groups) ? d.groups : []",
		"Array.isArray(t.members) ? t.members : []",
		"Array.isArray(t.namespaces) ? t.namespaces : []",
		"Array.isArray(d.bindings) ? d.bindings : []",
		"if (t === 'teams') {",
		"await loadAccess();",
	} {
		if !strings.Contains(vue, want) {
			t.Errorf("Iam.vue 缺少 %q —— 团队页仍可能在空数组/切换页签时报 null.length", want)
		}
	}
}
