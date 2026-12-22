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
		`name="team-member-search"`,
		`name="team-add-role"`,
		`name="team-namespace"`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("Iam.vue 团队页签缺少 %s —— Chrome 会报 form field 无 id/name 警告", want)
		}
	}
	// 每个带 class 的团队页控件同时应有动态 id
	for _, want := range []string{
		`:id="'team-member-role-'`,
		`:id="'team-member-search-'`,
		`:id="'team-add-role-'`,
		`:id="'team-namespace-'`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("Iam.vue 团队页签缺少 %s（动态 id）", want)
		}
	}
}
