package core

// 模型建议域下线（ADR 0005）的**前端契约**断言。
//
// 页面入口/API 封装删干净这件事没有编译错误可依赖（JS 与 Go 是两种语言），
// 漏删一处就会留下一条"点进去打不开"的导航或一段请求 410 的代码。
// 这里把必须一致的几件事钉住：域注册表无 model、页面文件已删、
// PAGES 无 model、api.js 不再封装模型接口；同时配置域已改名「排查手册」。
// 模型建议的**后端**只保留只读 GET（历史数据），写入口统一 410。

import (
	"os"
	"strings"
	"testing"
)

// TestModelDomainIsOffline 断言模型建议前端域已整体下线。
func TestModelDomainIsOffline(t *testing.T) {
	domains := stripLineComments(readWebFile(t, "../../web/src/domains.js"))
	if strings.Contains(domains, "key: 'model'") {
		t.Error("domains.js 不得再注册 model 域（ADR 0005：模型建议域整页下线）")
	}
	if strings.Contains(domains, "Model.vue") {
		t.Error("domains.js 不得再指向 Model.vue")
	}
	if _, err := os.Stat("../../web/src/views/Model.vue"); !os.IsNotExist(err) {
		t.Error("web/src/views/Model.vue 必须删除（模型建议域已下线）")
	}

	mock := stripLineComments(readWebFile(t, "../../web/src/data/mock.js"))
	if strings.Contains(mock, "  model: [") || strings.Contains(mock, "PAGES.model") {
		t.Error("mock.js 不得再保留 PAGES.model")
	}

	apiJS := readWebFile(t, "../../web/src/lib/api.js")
	for _, banned := range []string{
		"/api/v1/model/", "modelSuggestions", "acceptModelSuggestion",
		"rejectModelSuggestion", "generateModelSuggestion", "modelEvalCases",
		"seedModelEvalCases", "labelModelEvalCase",
	} {
		if strings.Contains(apiJS, banned) {
			t.Errorf("api.js 仍残留模型建议封装 %q（前端不应再请求 /api/v1/model/*）", banned)
		}
	}
}

// TestConfigDomainRenamedToPlaybook 断言原「配置管理」域收口为「排查手册」，
// 路由保持 /config，仍指向 Config.vue，页内保留排查手册与合并维度两个子页签。
func TestConfigDomainRenamedToPlaybook(t *testing.T) {
	domains := stripLineComments(readWebFile(t, "../../web/src/domains.js"))
	i := strings.Index(domains, "key: 'config'")
	if i < 0 {
		t.Fatal("domains.js 找不到 config 域")
	}
	seg := domains[i:]
	if end := strings.Index(seg, "\n  },"); end > 0 {
		seg = seg[:end]
	}
	if !strings.Contains(seg, "name: '排查手册'") {
		t.Errorf("config 域名称应为「排查手册」，实际：\n%s", seg)
	}
	if !strings.Contains(seg, "path: '/config'") || !strings.Contains(seg, "Config.vue") {
		t.Error("config 域必须保持 /config 路由并指向 Config.vue")
	}

	configVue := readWebFile(t, "../../web/src/views/Config.vue")
	if !strings.Contains(configVue, `<PageHead title="排查手册"`) {
		t.Error("Config.vue 页面标题应为「排查手册」")
	}
	mock := stripLineComments(readWebFile(t, "../../web/src/data/mock.js"))
	seg = sliceFrom(t, mock, "  config: [", "\n  ],")
	for _, want := range []string{"k: 'playbooks'", "k: 'dimensions'"} {
		if !strings.Contains(seg, want) {
			t.Errorf("PAGES.config 缺少子页签 %s", want)
		}
	}
}

// sliceFrom 取 src 中从 start 到其后第一个 stop 之间的一段。
// 找不到 start 就失败：函数/常量被改名时要有人来改测试，而不是让它悄悄不跑了。
func sliceFrom(t *testing.T, src, start, stop string) string {
	t.Helper()
	i := strings.Index(src, start)
	if i < 0 {
		t.Fatalf("找不到 %q —— 名字改了的话这个测试必须跟着改，别让它静默失效", start)
	}
	rest := src[i:]
	if j := strings.Index(rest, stop); j >= 0 {
		return rest[:j]
	}
	return rest
}
