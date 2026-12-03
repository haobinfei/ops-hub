package iac

import (
	"testing"
	"time"
)

func validWS() Workspace {
	return Workspace{
		ID: "ws-1", Name: "aliyun-prod-network", RepoURL: "https://gitlab.example.com/infra/tf.git",
		Path: "infra/aliyun/network", DefaultRef: "main", AccountID: "acc-1",
		Env: "prod", TFVersion: "1.10", OwnerTeam: "platform", Enabled: true,
	}
}

func TestValidateWorkspace(t *testing.T) {
	if err := ValidateWorkspace(validWS()); err != nil {
		t.Fatalf("合法工作区被拒: %v", err)
	}

	cases := []struct {
		name string
		mod  func(*Workspace)
	}{
		{"大写名字", func(w *Workspace) { w.Name = "Aliyun-Prod" }},
		{"名字带下划线", func(w *Workspace) { w.Name = "aliyun_prod" }},
		{"SSH 地址", func(w *Workspace) { w.RepoURL = "git@gitlab.example.com:infra/tf.git" }},
		{"绝对路径", func(w *Workspace) { w.Path = "/infra/network" }},
		{"路径穿越", func(w *Workspace) { w.Path = "infra/../../etc" }},
		{"未知环境", func(w *Workspace) { w.Env = "production" }},
		{"未白名单版本", func(w *Workspace) { w.TFVersion = "0.12" }},
		{"没有归属团队", func(w *Workspace) { w.OwnerTeam = "" }},
		{"变量名非法", func(w *Workspace) { w.Vars = map[string]string{"1bad": "x"} }},
		{"密钥引用不是环境变量", func(w *Workspace) { w.SecretRefs = map[string]string{"db_pass": "db-pass"} }},
		{"cron 段数不对", func(w *Workspace) { w.AutoPlan = "0 3 * *" }},
	}
	for _, c := range cases {
		w := validWS()
		c.mod(&w)
		if err := ValidateWorkspace(w); err == nil {
			t.Errorf("%s：应当报错但没有", c.name)
		}
	}

	// 根目录是允许的（只有一个 main.tf 的小仓库很常见）
	w := validWS()
	w.Path = ""
	if err := ValidateWorkspace(w); err != nil {
		t.Errorf("空目录应允许: %v", err)
	}
}

func TestBackendKey(t *testing.T) {
	if got := BackendKey("aliyun", "prod", "network"); got != "aliyun/prod/network" {
		t.Errorf("backend key = %q", got)
	}
}

func TestValidateRunApply(t *testing.T) {
	ws := validWS()
	now := time.Now()
	recent := now.Add(-time.Hour)
	old := now.Add(-48 * time.Hour)

	good := &Run{
		ID: "p1", WorkspaceID: ws.ID, Kind: KindPlan, State: StatePlanned, CommitSHA: "abc", FinishedAt: &recent,
	}
	if err := ValidateRun(KindApply, ws, good, now); err != nil {
		t.Fatalf("合法的 apply 被拒: %v", err)
	}

	cases := []struct {
		name string
		kind string
		plan *Run
	}{
		{"没有引用计划", KindApply, nil},
		{"计划属于别的工作区", KindApply, &Run{WorkspaceID: "other", Kind: KindPlan, State: StatePlanned, FinishedAt: &recent}},
		{"引用的是 apply", KindApply, &Run{WorkspaceID: ws.ID, Kind: KindApply, State: StatePlanned, FinishedAt: &recent}},
		{"计划还没跑完", KindApply, &Run{WorkspaceID: ws.ID, Kind: KindPlan, State: StateRunning}},
		{"计划已过期", KindApply, &Run{WorkspaceID: ws.ID, Kind: KindPlan, State: StatePlanned, FinishedAt: &old}},
		{"未知类型", "shell", nil},
	}
	for _, c := range cases {
		if err := ValidateRun(c.kind, ws, c.plan, now); err == nil {
			t.Errorf("%s：应当报错但没有", c.name)
		}
	}
}

func TestValidateRunDestroy(t *testing.T) {
	ws := validWS()
	if err := ValidateRun(KindDestroy, ws, nil, time.Now()); err == nil {
		t.Error("未开启 allow_destroy 时必须拒绝 destroy")
	}
	ws.AllowDestroy = true
	if err := ValidateRun(KindDestroy, ws, nil, time.Now()); err != nil {
		t.Errorf("开启后应当允许: %v", err)
	}

	ws.Enabled = false
	if err := ValidateRun(KindPlan, ws, nil, time.Now()); err == nil {
		t.Error("停用的工作区不应允许发起任何运行")
	}
}

func TestValidatePlanDoesNotNeedPlanRef(t *testing.T) {
	ws := validWS()
	if err := ValidateRun(KindPlan, ws, nil, time.Now()); err != nil {
		t.Errorf("plan 不该要求引用计划: %v", err)
	}
	if err := ValidateRun(KindDrift, ws, nil, time.Now()); err != nil {
		t.Errorf("drift 不该要求引用计划: %v", err)
	}
}
