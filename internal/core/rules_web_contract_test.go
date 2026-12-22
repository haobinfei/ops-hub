package core

import (
	"os"
	"strings"
	"testing"
)

// 规则中心前端契约（ADR 0003 测试决策 4）：
// 路由与能力清单、告警域去规则子页、旧故障树域删除、规则页关键交互入口存在。
func TestRuleCenterWebContract(t *testing.T) {
	domains := readWebFile(t, "../../web/src/domains.js")
	if !strings.Contains(domains, "key: 'rules'") {
		t.Error("domains.js 必须注册规则中心域 (key: 'rules')")
	}
	if !strings.Contains(domains, "path: '/rules'") {
		t.Error("规则中心路由必须是 /rules")
	}
	if !strings.Contains(domains, "name: '规则与收敛配置'") {
		t.Error("规则中心名称应为「规则与收敛配置」")
	}
	rulesIdx := strings.Index(domains, "key: 'rules'")
	segment := domains[rulesIdx:]
	if end := strings.Index(segment, "\n  },"); end > 0 {
		segment = segment[:end]
	}
	if !strings.Contains(segment, "cap: 'alert:write'") {
		t.Error("规则中心域 cap 必须与后端写能力 alert:write 对齐")
	}
	if !strings.Contains(segment, "Rules.vue") {
		t.Error("规则中心域必须指向 Rules.vue")
	}
	if strings.Contains(domains, "key: 'fault-tree'") || strings.Contains(domains, "FaultTree.vue") {
		t.Error("旧 fault-tree 域必须从 domains.js 删除")
	}
	if _, err := os.Stat("../../web/src/views/FaultTree.vue"); !os.IsNotExist(err) {
		t.Error("旧 FaultTree.vue 页面必须删除")
	}

	mock := readWebFile(t, "../../web/src/data/mock.js")
	alertStart := strings.Index(mock, "alert: [")
	jobStart := strings.Index(mock, "job: [")
	if alertStart < 0 || jobStart <= alertStart {
		t.Fatal("mock.js 里找不到 PAGES.alert 区块")
	}
	if strings.Contains(mock[alertStart:jobStart], "k: 'rules'") {
		t.Error("告警域不得再保留「规则」子页")
	}
	if !strings.Contains(mock, "rules: [") {
		t.Error("mock.js 必须定义 PAGES.rules 四页签")
	}

	rulesVue := readWebFile(t, "../../web/src/views/Rules.vue")
	for _, want := range []string{
		"规则与收敛配置", "试跑", "保存草稿", "检出", "放弃检出", "丢弃草稿",
		"身份将变", "覆盖缺口", "规则级因果图", "版本历史", "回滚", "导出 YAML",
		"上游", "下游", "causes", "suppresses", "implies", "草稿 rev",
	} {
		if !strings.Contains(rulesVue, want) {
			t.Errorf("Rules.vue 缺少关键交互/文案: %s", want)
		}
	}
	apiJS := readWebFile(t, "../../web/src/lib/api.js")
	for _, ep := range []string{
		"/api/v1/rules", "/rules/${encodeURIComponent(id)}/checkout", "/rules/publish",
		"/rules/rollback", "/rules/graph", "/rules/gaps", "/rules/versions", "/rules/try",
	} {
		if !strings.Contains(apiJS, ep) {
			t.Errorf("api.js 缺少规则中心接口: %s", ep)
		}
	}
	// 前端不再维护旧类别字段/旧故障树接口
	for _, f := range []string{"domains.js", "views/Alert.vue", "views/Tickets.vue", "views/Config.vue", "views/MyIncidents.vue", "lib/api.js"} {
		src := readWebFile(t, "../../web/src/"+f)
		for _, banned := range []string{"fault_class", "fault_runbook", "/api/v1/fault-tree", "config/branches"} {
			if strings.Contains(src, banned) {
				t.Errorf("%s 仍残留旧概念引用 %q", f, banned)
			}
		}
	}
}
