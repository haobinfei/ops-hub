package core

// 发布域前端契约（PRD 07 §9）：子页齐全、关键接口有前端调用、表单控件带 id/name、
// 凭据明文只出现在密码输入框且编辑时留空=不改。

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func readRelFile(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), rel))
	if err != nil {
		t.Fatalf("读 %s 失败: %v", rel, err)
	}
	return string(raw)
}

func TestReleasePagesHaveFourSubpages(t *testing.T) {
	js := readRelFile(t, "web/src/data/mock.js")
	for _, key := range []string{"k: 'list'", "k: 'versions'", "k: 'sides'", "k: 'apps'"} {
		if !strings.Contains(js, key) {
			t.Errorf("PAGES.release 缺子页 %q", key)
		}
	}
	for _, name := range []string{"发布单", "版本", "版本对照", "管理应用"} {
		if !strings.Contains(js, name) {
			t.Errorf("PAGES.release 缺子页名称 %q", name)
		}
	}
}

func TestReleaseViewCallsReleaseApis(t *testing.T) {
	vue := readRelFile(t, "web/src/views/Release.vue")
	for _, want := range []string{
		"api.releaseApps()", "api.releaseOrders(", "api.releaseOrder(", "api.releaseAct(",
		"api.deliveryVersions(", "api.deliverySides(", "api.refreshDeliveryVersions(",
		"api.createReleaseOrder(", "api.archiveReleaseApp(",
		"ReleaseAppWizard",
		"主侧待放行 sync", // 版本对照：目标 vs 已同步分列
		"release:approve", "release:create",
	} {
		if !strings.Contains(vue, want) {
			t.Errorf("Release.vue 缺 %q", want)
		}
	}
	// 不直接展示明文凭据字段
	if strings.Contains(vue, "auth.secret") || strings.Contains(vue, "auth?.secret") {
		t.Error("Release.vue 不应读取凭据明文")
	}
}

func TestReleaseWizardCallsAndCredentialSemantics(t *testing.T) {
	vue := readRelFile(t, "web/src/components/ReleaseAppWizard.vue")
	for _, want := range []string{
		"api.releaseRepoFiles(", "api.releaseScan(", "api.createReleaseApp(", "api.updateReleaseApp(",
		"留空 = 不改", "连接仓库", "从仓库读取组件", "生效文件",
		"落地检查", "releaseApps 配置", "wside", "cfgText",
	} {
		if !strings.Contains(vue, want) {
			t.Errorf("ReleaseAppWizard.vue 缺 %q", want)
		}
	}
	// 明文框必须是 password 且不回显
	if !strings.Contains(vue, `type="password"`) {
		t.Error("凭据明文输入框应为 type=password")
	}
}

// 表单控件必须带 id 或 name（Chrome 不对 form field 报 warning；见 iam_form_contract_test）。
var formCtrlRe = regexp.MustCompile(`<(?:input|select|textarea)\b[^>]*>`)

func TestReleaseFormsControlsHaveIdOrName(t *testing.T) {
	for _, rel := range []string{"web/src/views/Release.vue", "web/src/components/ReleaseAppWizard.vue"} {
		src := readRelFile(t, rel)
		tags := formCtrlRe.FindAllString(src, -1)
		if len(tags) == 0 {
			t.Fatalf("%s 里没找到表单控件", rel)
		}
		for _, tag := range tags {
			if strings.Contains(tag, " id=") || strings.Contains(tag, " :id=") ||
				strings.Contains(tag, " name=") || strings.Contains(tag, " :name=") {
				continue
			}
			t.Errorf("%s 表单控件缺 id/name：%s", rel, tag)
		}
	}
}

// 样式类必须是 styles.css 里真实存在的（2026-12-29：向导/发布页误用了不存在的
// .field / .note，线上表单塌成一行内联）。锁住：表单字段用 .fld，不用 .field / .note。
func TestReleaseFormsUseRealStyleClasses(t *testing.T) {
	for _, rel := range []string{"web/src/views/Release.vue", "web/src/components/ReleaseAppWizard.vue"} {
		src := readRelFile(t, rel)
		if strings.Contains(src, `class="field"`) {
			t.Errorf("%s 用了不存在的 .field 样式类（项目里是 .fld）", rel)
		}
		if strings.Contains(src, `class="note"`) {
			t.Errorf("%s 用了不存在的 .note 样式类", rel)
		}
	}
	css := readRelFile(t, "web/src/styles.css")
	for _, want := range []string{".fld{", ".row2{"} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css 应包含 %s（发布域页面依赖它）", want)
		}
	}
}

// 发布单详情页对齐原型（docs/prd/design/release-preview.html）：左列 4 步进度链/判据/事件/执行记录，
// 右列 操作/两侧当前/审批记录；Release.vue 在点详情时切到该组件（不是塞在列表下方的内联卡片）。
func TestReleaseOrderDetailPageContract(t *testing.T) {
	detail := readRelFile(t, "web/src/components/ReleaseOrderDetail.vue")
	for _, want := range []string{
		"发布进度", "准出判据（L4）", "事件", "执行记录", "操作", "两侧当前", "审批记录",
		"放行升主侧", "回滚本次发布", "一次 commit", "调 sync 主侧",
	} {
		if !strings.Contains(detail, want) {
			t.Errorf("ReleaseOrderDetail.vue 缺 %q", want)
		}
	}
	if strings.Contains(detail, `class="field"`) {
		t.Error("ReleaseOrderDetail.vue 不应使用不存在的 .field 类")
	}
	view := readRelFile(t, "web/src/views/Release.vue")
	for _, want := range []string{"ReleaseOrderDetail", `@back="closeDetail"`, `@act="act"`} {
		if !strings.Contains(view, want) {
			t.Errorf("Release.vue 未接入详情组件：缺 %q", want)
		}
	}
}
