package rca

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 运行期配置默认值/区间契约：与迁移 0065 的 DEFAULT / CHECK 约束一致。
func TestRuntimeConfigDefaultsAndValidate(t *testing.T) {
	d := DefaultRuntimeConfig()
	if d.OrphanAfterSeconds != 120 || d.MaxAttempts != 3 ||
		d.ResumeWindowMinutes != 30 || d.CheckpointTTLHours != 24 {
		t.Fatalf("默认值与迁移 0065 不一致: %+v", d)
	}
	if err := d.Validate(); err != nil {
		t.Fatalf("默认值应通过校验: %v", err)
	}
	// 边界合法
	ok := RuntimeConfig{OrphanAfterSeconds: 30, MaxAttempts: 1, ResumeWindowMinutes: 1, CheckpointTTLHours: 1}
	if err := ok.Validate(); err != nil {
		t.Errorf("下边界应合法: %v", err)
	}
	ok = RuntimeConfig{OrphanAfterSeconds: 3600, MaxAttempts: 10, ResumeWindowMinutes: 1440, CheckpointTTLHours: 720}
	if err := ok.Validate(); err != nil {
		t.Errorf("上边界应合法: %v", err)
	}
	bad := []RuntimeConfig{
		{OrphanAfterSeconds: 29, MaxAttempts: 3, ResumeWindowMinutes: 30, CheckpointTTLHours: 24},
		{OrphanAfterSeconds: 3601, MaxAttempts: 3, ResumeWindowMinutes: 30, CheckpointTTLHours: 24},
		{OrphanAfterSeconds: 120, MaxAttempts: 0, ResumeWindowMinutes: 30, CheckpointTTLHours: 24},
		{OrphanAfterSeconds: 120, MaxAttempts: 11, ResumeWindowMinutes: 30, CheckpointTTLHours: 24},
		{OrphanAfterSeconds: 120, MaxAttempts: 3, ResumeWindowMinutes: 0, CheckpointTTLHours: 24},
		{OrphanAfterSeconds: 120, MaxAttempts: 3, ResumeWindowMinutes: 1441, CheckpointTTLHours: 24},
		{OrphanAfterSeconds: 120, MaxAttempts: 3, ResumeWindowMinutes: 30, CheckpointTTLHours: 0},
		{OrphanAfterSeconds: 120, MaxAttempts: 3, ResumeWindowMinutes: 30, CheckpointTTLHours: 721},
		{},
	}
	for i, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("case %d 应被拒绝: %+v", i, c)
		}
	}
}

// 迁移 0065 契约：租约列 / 运行期配置表 + 默认行 / checkpoint schema。
func TestMigration0065ResumeContract(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "internal/platform/db/migrations/0065_rca_resume.sql"))
	if err != nil {
		t.Fatalf("缺 0065 迁移：%v", err)
	}
	src := string(raw)
	for _, want := range []string{
		"ADD COLUMN IF NOT EXISTS runner_id text NOT NULL DEFAULT ''",
		"ADD COLUMN IF NOT EXISTS heartbeat_at timestamptz",
		"ADD COLUMN IF NOT EXISTS attempt int NOT NULL DEFAULT 0",
		"CREATE TABLE IF NOT EXISTS rca_runtime_config",
		"orphan_after_seconds   int NOT NULL DEFAULT 120",
		"max_attempts           int NOT NULL DEFAULT 3",
		"resume_window_minutes  int NOT NULL DEFAULT 30",
		"checkpoint_ttl_hours   int NOT NULL DEFAULT 24",
		"INSERT INTO rca_runtime_config (id) VALUES (1)",
		"CREATE SCHEMA IF NOT EXISTS rca_agent",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("0065 迁移缺少 %q", want)
		}
	}
}

// rcad 的 waitForSchema 必须等 0065 的新列/新表，否则半上线时领取/回收整轮报错。
func TestSchemaWaitCoversResume(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "cmd/rcad/main.go"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, want := range []string{
		"to_regclass('rca_runtime_config') IS NOT NULL",
		"column_name = 'runner_id'",
		"column_name = 'heartbeat_at'",
		"column_name = 'attempt'",
		"const drainWait = 200 * time.Second",
		"svc.Wait()",
		"RCA_SHADOW_ENGINE",
		"rca.EngineHolmes",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("cmd/rcad/main.go 缺少 %q", want)
		}
	}
}

// 领取要写租约 + 引擎 + attempt+1；在跑调查用 wg 跟踪。
func TestRunDueClaimsLease(t *testing.T) {
	src := readRCASrc(t, "rca.go")
	body := funcBodyRCA(t, src, "func (s *Service) runDue(")
	for _, want := range []string{
		"runner_id = $1", "heartbeat_at = now()", "attempt = f.attempt + 1", "engine = $2",
		"s.wg.Add(1)", "defer s.wg.Done()",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("runDue 领取 SQL/跟踪缺少 %q", want)
		}
	}
}

// run() 必须真的启动心跳、并在失败/成功两条写回路径上都带 runner_id 条件与丢弃分支。
func TestRunHeartbeatAndConditionalWriteBack(t *testing.T) {
	src := readRCASrc(t, "rca.go")
	body := funcBodyRCA(t, src, "func (s *Service) run(")
	for _, want := range []string{
		"s.startHeartbeat(findingID)",
		"runner_id=$4 AND status='running'",
		"runner_id=$9 AND status='running'",
		"tag.RowsAffected() == 0",
		"WHERE id = $1 AND runner_id = $3 AND status = 'running'",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("run() 缺少 %q —— 心跳/条件写回没接线或丢了所有权保护", want)
		}
	}
	if strings.Count(body, "tag.RowsAffected() == 0") < 2 {
		t.Error("失败写回与成功写回都应有 RowsAffected()==0 的丢弃分支")
	}
}

// 孤儿回收契约：只对 multi_agent、按心跳超时、两段式（超限 failed / 未超限 pending）。
func TestReclaimOrphansContract(t *testing.T) {
	src := readRCASrc(t, "resume.go")
	for _, want := range []string{
		"if s.cfg.Engine != EngineMultiAgent",
		"make_interval(secs => $2)",
		"attempt >= $3",
		"attempt < $3",
		"SET status = 'failed', error = '调查中断且已达重试上限'",
		"SET status = 'pending', runner_id = '', heartbeat_at = NULL, not_before = now()",
		"rca_failed",
		"const heartbeatInterval = 10 * time.Second",
		"heartbeat_at = now()",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("resume.go 缺少 %q", want)
		}
	}
	// StartWorker 必须每轮调用 reclaimOrphans，并清理遗留的影子 running 行；
	// 旧 30 分钟清理只留给非 multi_agent。
	rcaSrc := readRCASrc(t, "rca.go")
	sw := funcBodyRCA(t, rcaSrc, "func (s *Service) StartWorker(")
	if strings.Count(sw, "s.reclaimOrphans(ctx)") < 2 {
		t.Errorf("StartWorker 应在启动与每轮 tick 都调用 reclaimOrphans，实际 %d 次", strings.Count(sw, "s.reclaimOrphans(ctx)"))
	}
	if !strings.Contains(sw, "UPDATE rca_shadow_finding") || !strings.Contains(sw, "影子调查中断") {
		t.Error("StartWorker 缺少影子 running 行的启动清理")
	}
	if !strings.Contains(sw, "COALESCE(engine, '') <> 'multi_agent'") {
		t.Error("旧的 30 分钟清理应排除 multi_agent（交给租约回收）")
	}
}

// 反向影子：正式 multi_agent + 影子 holmes 必须合法；同引擎组合必须被清掉。
func TestShadowReverseDirectionConfig(t *testing.T) {
	s := New(nil, nil, Config{
		Engine:       EngineMultiAgent,
		URL:          "http://ops-hub-rca-agent:8090",
		Model:        "openai/deepseek-v4-flash",
		ShadowEngine: EngineHolmes,
		ShadowURL:    "http://holmes-holmes.holmes.svc",
		ShadowModel:  "deepseek",
	})
	if !s.ShadowEnabled() {
		t.Fatalf("正式 multi_agent + 影子 holmes 应启用，得到 ShadowEngine=%q ShadowURL=%q",
			s.cfg.ShadowEngine, s.cfg.ShadowURL)
	}
	if s.cfg.Engine != EngineMultiAgent || s.cfg.ShadowEngine != EngineHolmes {
		t.Errorf("引擎/影子配置被意外改写: %+v", s.cfg)
	}
	// 同一引擎当影子 → 关闭
	for _, cfg := range []Config{
		{Engine: EngineHolmes, ShadowEngine: EngineHolmes, ShadowURL: "http://holmes"},
		{Engine: EngineMultiAgent, ShadowEngine: EngineMultiAgent, ShadowURL: "http://agent:8090"},
	} {
		s := New(nil, nil, cfg)
		if s.ShadowEnabled() {
			t.Errorf("影子与正式同引擎应被关闭: engine=%s shadow=%s", cfg.Engine, cfg.ShadowEngine)
		}
	}
	// 未知引擎值 → 关闭
	s = New(nil, nil, Config{Engine: EngineMultiAgent, ShadowEngine: "nonsense", ShadowURL: "http://x"})
	if s.ShadowEnabled() {
		t.Error("未知影子引擎应被关闭")
	}
}

// 反向影子必须真的把请求发到「影子的地址」而不是正式引擎地址（参数化 endpoint）。
func TestCallHolmesWithEndpointUsesGivenAddress(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		analysis, _ := json.Marshal(map[string]any{
			"conclusion":          "上游流量源停止（机制未确认）",
			"candidates":          []map[string]any{{"cause": "压测停止", "evidence": "QPS=0", "verify": "查压测任务"}},
			"verdict":             "real_incident",
			"history_consistency": "none",
			"verify_first":        "查流量源",
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"analysis":   string(analysis),
			"tool_calls": []map[string]any{{"tool": "query", "result": "ok"}},
		})
	}))
	defer srv.Close()

	s := New(nil, nil, Config{URL: "http://unused.example.invalid", Model: "deepseek"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := s.callHolmesWithEndpoint(ctx, srv.URL, holmesAsk{
		Ask:                    "事实包",
		Model:                  "deepseek",
		AdditionalSystemPrompt: systemPrompt,
		ResponseFormat:         map[string]any{"type": "json_object"},
	})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if gotPath != "/api/chat" {
		t.Errorf("应把请求发到传入 endpoint 的 /api/chat，实际 %q", gotPath)
	}
	if res.Verdict != "real_incident" {
		t.Errorf("verdict 应解析为 real_incident，得到 %q", res.Verdict)
	}
	if len(res.ToolCalls) != 1 {
		t.Errorf("工具调用应保留 1 条，得到 %d", len(res.ToolCalls))
	}
}

// 切主引擎踩过的坑：New() 的 Model 默认值 "deepseek" 是 Holmes 的别名，
// multi_agent 下必须保持空串（让 rca-agent 用 DEFAULT_MODEL = openai/...）。
func TestMultiAgentModelNotDefaultedToHolmesAlias(t *testing.T) {
	s := New(nil, nil, Config{Engine: EngineMultiAgent, URL: "http://ops-hub-rca-agent:8090"})
	if s.cfg.Model != "" {
		t.Errorf("正式 multi_agent 且未配 AGENT_MODEL 时应保持空串，得到 %q —— "+
			"会把 Holmes 裸别名传给 litellm 导致每次调用失败", s.cfg.Model)
	}
	sh := New(nil, nil, Config{Engine: EngineHolmes, URL: "http://holmes"})
	if sh.cfg.Model != "deepseek" {
		t.Errorf("Holmes 默认模型仍应为 deepseek，得到 %q", sh.cfg.Model)
	}
}

// 反向影子（holmes 影子）必须与正式 Holmes 路径一样处理 DSML 方言：
// 实测影子直接调用 71~72 次工具后返回原生工具调用方言，没有收口/重试就永远 failed。
func TestShadowHolmesHandlesToolMarkup(t *testing.T) {
	src := readRCASrc(t, "shadow.go")
	for _, want := range []string{
		"errors.Is(err, errToolMarkup)",
		"callHolmesClosureAt(",
		"影子收口请求仍返回工具调用方言",
		"影子重试一次后仍然失败",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("shadow.go 的 holmes 影子缺少 %q —— 反向影子会被 DSML 打挂", want)
		}
	}
}

// callHolmesClosureAt 必须用传入的 endpoint/model（影子收口发往影子地址）。
func TestCallHolmesClosureAtUsesGivenEndpointAndModel(t *testing.T) {
	var gotPath, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		gotModel, _ = in["model"].(string)
		analysis, _ := json.Marshal(map[string]any{
			"conclusion":          "收口结论",
			"candidates":          []map[string]any{},
			"verdict":             "data_missing",
			"history_consistency": "none",
			"verify_first":        "补证据",
		})
		_ = json.NewEncoder(w).Encode(map[string]any{"analysis": string(analysis)})
	}))
	defer srv.Close()

	s := New(nil, nil, Config{URL: "http://unused.example.invalid", Model: "deepseek"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := s.callHolmesClosureAt(ctx, srv.URL, "shadow-model",
		[]map[string]any{{"role": "system", "content": ""}, {"role": "user", "content": "x"}},
		systemPrompt, closureAsk)
	if err != nil {
		t.Fatalf("收口调用失败: %v", err)
	}
	if gotPath != "/api/chat" {
		t.Errorf("应发往传入 endpoint 的 /api/chat，实际 %q", gotPath)
	}
	if gotModel != "shadow-model" {
		t.Errorf("应使用传入的模型影子名，实际 %q", gotModel)
	}
	if res.Verdict != "data_missing" {
		t.Errorf("verdict 应为 data_missing，得到 %q", res.Verdict)
	}
}
