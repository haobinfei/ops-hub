package core

// 断点续跑（ADR 0004 / issue #2）的部署装配与配置页接线断言。
// 与 rca_deploy_contract_test.go 同一思路：没有真起集群/真连库，靠源码级契约
// 挡住「代码写了但 helm / 路由 / 页面没接上」的静默失效。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResumeDeployWiring(t *testing.T) {
	root := repoRoot(t)
	read := func(rel string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("读 %s 失败：%v", rel, err)
		}
		return string(raw)
	}

	// rcad：优雅退出 grace 240s（进程内 drainWait 200s 留余量）
	rcadTpl := read("deploy/helm/ops-hub/templates/deployment-rcad.yaml")
	if !strings.Contains(rcadTpl, "terminationGracePeriodSeconds: 240") {
		t.Error("deployment-rcad.yaml 缺 terminationGracePeriodSeconds: 240 —— 发版仍会硬杀在跑调查")
	}
	if !strings.Contains(rcadTpl, "RCA_SHADOW_ENGINE") {
		t.Error("deployment-rcad.yaml 缺 RCA_SHADOW_ENGINE")
	}

	// rca-agent：checkpoint 需要 DATABASE_URL（复用 opshub-middleware 的 DATABASE_DSN）
	agentTpl := read("deploy/helm/ops-hub/templates/deployment-rca-agent.yaml")
	for _, want := range []string{
		"name: DATABASE_URL",
		".Values.opsHub.auth.dbSecret",
		"key: DATABASE_DSN",
	} {
		if !strings.Contains(agentTpl, want) {
			t.Errorf("deployment-rca-agent.yaml 缺 %q —— checkpoint 续跑连不上库就静默降级成不可续跑", want)
		}
	}
}

func TestRuntimeConfigAPIContract(t *testing.T) {
	root := repoRoot(t)
	read := func(rel string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("读 %s 失败：%v", rel, err)
		}
		return string(raw)
	}
	srv := read("internal/core/server.go")
	for _, want := range []string{
		`"GET /api/v1/config/rca", s.handleGetRuntimeConfig`,
		`"PUT /api/v1/config/rca", s.handleSaveRuntimeConfig`,
	} {
		if !strings.Contains(srv, want) {
			t.Errorf("server.go 未注册路由 %s", want)
		}
	}

	api := read("internal/core/config_api.go")
	// 读 handler：登录即可 + 下发 defaults/bounds/生效说明
	for _, want := range []string{
		"func (s *Server) handleGetRuntimeConfig(",
		"rca.DefaultRuntimeConfig()",
		"orphan_after_seconds",
		"max_attempts",
		"resume_window_minutes",
		"checkpoint_ttl_hours",
		"effective_note",
	} {
		if !strings.Contains(api, want) {
			t.Errorf("config_api.go 缺 %q（GET /api/v1/config/rca 契约）", want)
		}
	}
	// 写 handler：iam:manage + 领域校验 + 保存 + 审计（写前写后对比）
	for _, want := range []string{
		"func (s *Server) handleSaveRuntimeConfig(",
		"s.requireManage(",
		"in.Validate()",
		"s.rca.SaveRuntimeConfig(",
		`"config.rca.update"`,
		"before",
		"after",
	} {
		if !strings.Contains(api, want) {
			t.Errorf("config_api.go 缺 %q（PUT /api/v1/config/rca 契约）", want)
		}
	}
}

func TestRuntimeConfigWebContract(t *testing.T) {
	root := repoRoot(t)
	read := func(rel string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("读 %s 失败：%v", rel, err)
		}
		return string(raw)
	}
	api := read("web/src/lib/api.js")
	for _, want := range []string{
		"configRCA: () => request('/api/v1/config/rca')",
		"saveConfigRCA: (payload)",
		"request('/api/v1/config/rca', { method: 'PUT'",
	} {
		if !strings.Contains(api, want) {
			t.Errorf("api.js 缺 %q", want)
		}
	}
	vue := read("web/src/views/Config.vue")
	for _, want := range []string{
		"tab === 'rca'",
		"loadRca()",
		"saveRca()",
		"根因调查",
		"api.configRCA()",
		"api.saveConfigRCA(",
		"orphan_after_seconds",
		"checkpoint_ttl_hours",
	} {
		if !strings.Contains(vue, want) {
			t.Errorf("Config.vue 缺 %q", want)
		}
	}
	mock := read("web/src/data/mock.js")
	if !strings.Contains(mock, "k: 'rca'") {
		t.Error("mock.js 的配置管理子导航缺「根因调查」页签（k: 'rca'）")
	}
}
