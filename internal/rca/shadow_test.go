package rca

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 影子模式的默认值契约：没配 RCA_SHADOW_ENGINE / AGENT_URL 时必须是关的。
//
// 为什么钉住：影子模式会让每次正式调查都多发一次多 Agent 请求（多条模型调用），
// 一旦「空配置也被当成开」，所有老部署升级后模型额度直接翻倍，而页面毫无变化。
func TestShadowDisabledByDefault(t *testing.T) {
	cases := []Config{
		{},
		{Engine: EngineHolmes},
		{Engine: EngineHolmes, ShadowEngine: EngineMultiAgent}, // 有引擎没地址
		{Engine: EngineHolmes, ShadowEngine: "nonsense", ShadowURL: "http://agent:8090"},
	}
	for i, cfg := range cases {
		s := New(nil, nil, cfg)
		if s.ShadowEnabled() {
			t.Errorf("case %d: 影子模式应默认关闭，得到 cfg.ShadowEngine=%q", i, s.cfg.ShadowEngine)
		}
	}
}

// 显式配置 holmes 主引擎 + multi_agent 影子引擎 + 地址时必须开启。
func TestShadowEnabledWhenConfigured(t *testing.T) {
	s := New(nil, nil, Config{
		Engine:       EngineHolmes,
		ShadowEngine: EngineMultiAgent,
		ShadowURL:    "http://ops-hub-rca-agent:8090",
	})
	if !s.ShadowEnabled() {
		t.Fatalf("显式配置影子引擎时应开启，得到 ShadowEngine=%q ShadowURL=%q",
			s.cfg.ShadowEngine, s.cfg.ShadowURL)
	}
	if s.cfg.Engine != EngineHolmes {
		t.Errorf("主引擎应保持 holmes，得到 %q", s.cfg.Engine)
	}
}

// 正式引擎已经是 multi_agent 时，影子不能自己跟自己比：必须被关掉，
// 否则同一次调查会对同一个服务发两遍请求、花双倍额度写两张内容相同的表。
func TestShadowClearedWhenPrimaryIsMultiAgent(t *testing.T) {
	s := New(nil, nil, Config{
		Engine:       EngineMultiAgent,
		URL:          "http://ops-hub-rca-agent:8090",
		ShadowEngine: EngineMultiAgent,
		ShadowURL:    "http://ops-hub-rca-agent:8090",
	})
	if s.ShadowEnabled() {
		t.Fatal("主引擎已是 multi_agent 时影子必须关闭")
	}
	if s.cfg.ShadowEngine != "" {
		t.Errorf("ShadowEngine 应被清空，得到 %q", s.cfg.ShadowEngine)
	}
}

// run() 必须真的把 runShadow 以 goroutine 的方式挂上（不能只是定义了函数没人调）。
//
// 这条挡的是本项目反复出现的那类静默失效：函数写好了、测试测了纯函数，
// 但主流程没接线，上线后页面永远没有影子结论。
func TestRunStartsShadowAlongsidePrimary(t *testing.T) {
	src := readRCASrc(t, "rca.go")
	body := funcBodyRCA(t, src, "func (s *Service) run(")
	if !strings.Contains(body, "s.ShadowEnabled()") {
		t.Error("run() 没有判断 s.ShadowEnabled()")
	}
	if !strings.Contains(body, "go s.runShadow(") {
		t.Error("run() 里没有以 goroutine 方式启动 runShadow —— 同步调用会拖长正式调查")
	}
	// 影子启动必须在 invoke 之前：要在正式调查开始的同时并发跑，而不是等正式跑完再说。
	iShadow := strings.Index(body, "go s.runShadow(")
	iInvoke := strings.Index(body, "s.invoke(")
	if iShadow < 0 || iInvoke < 0 || iShadow > iInvoke {
		t.Error("runShadow 应挂在 s.invoke 之前，与正式调查并行跑")
	}
}

// 影子只写 rca_shadow_finding，绝不能碰正式结论表 rca_finding。
//
// 这是影子模式的底线：影子跑挂了/给错了，正式结论、自愈提案、审批状态
// 一丁点都不能变。所以用源码断言把「影子文件里出现 rca_finding 的写操作」
// 钉死为失败（读 finding_id 的外键除外）。
func TestShadowNeverWritesFindingTable(t *testing.T) {
	src := readRCASrc(t, "shadow.go")
	for _, bad := range []string{"UPDATE rca_finding", "INSERT INTO rca_finding", "DELETE FROM rca_finding"} {
		if strings.Contains(src, bad) {
			t.Errorf("shadow.go 里出现了对正式结论表的写操作 %q —— 影子不能改正式结论", bad)
		}
	}
	if !strings.Contains(src, "rca_shadow_finding") {
		t.Error("shadow.go 没有读写 rca_shadow_finding")
	}
	// 自愈提案只落影子表的 remediation 列；不能写进 rca_finding.remediation / remediation_status。
	if strings.Contains(src, "remediation_status") {
		t.Error("shadow.go 提到了 remediation_status —— 影子提案绝不能进自愈生命周期")
	}
}

// 影子表必须有一致的迁移：0064 建表；rcad 的 waitForSchema 要等这张表就绪。
func TestShadowMigrationAndSchemaWait(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mig, err := os.ReadFile(filepath.Join(root, "internal/platform/db/migrations/0064_rca_shadow.sql"))
	if err != nil {
		t.Fatalf("缺 0064 迁移：%v", err)
	}
	for _, want := range []string{"CREATE TABLE IF NOT EXISTS rca_shadow_finding", "REFERENCES rca_finding(id)", "UNIQUE (finding_id, engine)"} {
		if !strings.Contains(string(mig), want) {
			t.Errorf("0064 迁移缺少 %q", want)
		}
	}
	mainSrc, err := os.ReadFile(filepath.Join(root, "cmd/rcad/main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mainSrc), "表 rca_shadow_finding") {
		t.Error("cmd/rcad/main.go 的 waitForSchema 没等 rca_shadow_finding —— 迁移没跑完时影子会每轮失败")
	}
	if !strings.Contains(string(mainSrc), "RCA_SHADOW_ENGINE") {
		t.Error("cmd/rcad/main.go 没读 RCA_SHADOW_ENGINE —— 部署配了也没有入口")
	}
}

// 影子请求必须有独立的超时保护：runShadow 里要带 context.WithTimeout。
func TestShadowHasOwnTimeout(t *testing.T) {
	src := readRCASrc(t, "shadow.go")
	body := funcBodyRCA(t, src, "func (s *Service) runShadow(")
	if !strings.Contains(body, "context.WithTimeout(") {
		t.Error("runShadow 没有独立超时：影子卡住会永远占着 goroutine 与连接")
	}
	if !strings.Contains(body, "s.callAgentAt(") {
		t.Error("runShadow 没有调 callAgentAt")
	}
}

// 编译期占位：确保 shadow.go 里时间类型未被误删（测试导入 time 的使用）。
var _ = time.Second

// 手动触发调查的 INSERT 里 incident_id 参数必须始终按 text 再转 uuid。
//
// 2026-12-22 实测：原写法 VALUES ($1, $6, ...) 又写 NULLIF($6::text, ”)::uuid，
// 同一个 $6 被 PostgreSQL 推断成 uuid 与 text 两种类型 → SQLSTATE 42P08
// "inconsistent types deduced for parameter $6"，手动「分析根因」接口直接 500。
// 两处都统一成 NULLIF($6::text, ”)::uuid 后参数只有 text 一种推断。
func TestTriggerScopedIncidentParamTypeConsistent(t *testing.T) {
	src := readRCASrc(t, "rca.go")
	body := funcBodyRCA(t, src, "func (s *Service) triggerScoped(")
	if !strings.Contains(body, "VALUES ($1, NULLIF($6::text, '')::uuid,") {
		t.Error("triggerScoped 的 INSERT 未把 $6 统一成 text 再转 uuid —— PG 会报 42P08")
	}
	if strings.Contains(body, "VALUES ($1, $6,") {
		t.Error("triggerScoped 的 VALUES 里 $6 被直接当 uuid 用，与 NULLIF($6::text...) 冲突")
	}
}
