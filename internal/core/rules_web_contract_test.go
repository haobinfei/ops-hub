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
		"publishWarnings", "res.warnings", "排查手册失配",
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

// TestRunbookRemovedFromRuleCenter 断言规则模型 / 编辑器 / 接口响应不再携带 runbook（ADR 0005）。
// 排查手册唯一来源是 rca_playbook，规则上的 runbook 已删除；留着输入框或字段会让
// 配置者以为写在那里会被 RCA 读到。
func TestRunbookRemovedFromRuleCenter(t *testing.T) {
	rulesVue := readWebFile(t, "../../web/src/views/Rules.vue")
	if strings.Contains(strings.ToLower(rulesVue), "runbook") {
		t.Error("Rules.vue 不得再包含 runbook 字段/输入框")
	}
	api := stripLineComments(readCoreFile(t, "rules_api.go"))
	for _, src := range []string{"internal/core/rules/store.go", "internal/core/alerts_rules.go", "internal/alertengine/rules.go"} {
		if strings.Contains(strings.ToLower(readWebFile(t, "../../"+src)), "runbook") {
			t.Errorf("%s 不得再引用 runbook（迁移 0066 已删除列）", src)
		}
	}
	// 发布/回滚响应必须带上 warnings（无警告也要是空数组，前端按它渲染横幅）。
	if !strings.Contains(api, `writeJSON(w, http.StatusOK, map[string]any{"version": v, "warnings": warnings})`) {
		t.Errorf("rules_api.go 的发布/回滚响应必须包含 warnings 字段：\n%s", api)
	}
	if n := strings.Count(api, `"warnings": warnings`); n != 2 {
		t.Errorf("发布与回滚两条路径都应返回 warnings，找到 %d 处", n)
	}
	// 两条路径都必须把 warnings 写入审计（store.go 的 record detail）。
	store := readCoreFile(t, "rules/store.go")
	if n := strings.Count(store, `"warnings": warnings`); n < 2 {
		t.Errorf("Publish 与 Rollback 的审计记录都应带 warnings，找到 %d 处", n)
	}
}
