// Package iac 是基础设施域（Terraform 多云管理）的领域模型与数据访问。
//
// 它被两个进程共用：cored（起 run、看结果）和 tfrun（抢 run、执行、回写）。
// 共用一个包不是图省事 —— 状态机只能有一份实现，两边各写一遍必然分叉，
// 而分叉的表现是「界面显示应用成功、实际卡在 applying」这种最难查的问题。
//
// 本包不碰 HTTP，也不碰 terraform 二进制：执行细节在 internal/iac/exec，
// 这样 cored 不必为了展示一条日志而链接一个会 fork 子进程的包。
package iac

import (
	"encoding/json"
	"time"
)

// run 的种类。只有四种能改变世界或读取世界，其余一律拒绝。
//
// 刻意没有 "cmd" / "shell"：一旦允许自由命令，apply 依据的 plan 就不成立，
// 整套「批的和跑的是同一份」的约束全部失效。
const (
	KindPlan    = "plan"
	KindApply   = "apply"
	KindDestroy = "destroy"
	KindDrift   = "drift"
	// KindRepair 是「按地址把漂移拉回 last_applied_sha」的修复动作。
	// 它和 apply 的区别不是流程，而是约束：一定带 -target，一定基于历史提交，
	// 永远不推进 last_applied_sha，也永远不允许 destroy。
	KindRepair = "repair"
	KindImport = "import"
)

// run 的状态。
//
// stale 不是失败：它表示「这份 plan 在批准之后世界变了」，重跑一次就好。
// 与 failed 分开是为了让前端能直接说「计划已过期，请重跑」而不是「失败」。
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StatePlanned   = "planned"
	StateApplying  = "applying"
	StateSucceeded = "succeeded"
	// StateSuperseded 表示这份计划被后来的计划取代了：state serial 已经变了，
	// 它不可能再被安全 apply。留着记录是为了审计，但界面上不该再算「待应用」。
	StateSuperseded = "superseded"
	StateFailed     = "failed"
	StateCanceled   = "canceled"
	StateStale      = "stale"
)

// 漂移状态。unknown 必须独立存在：检测没跑成（凭证过期、限流）和「没有漂移」
// 是两件事，混成一个绿点等于监控自己坏了也没人知道。
const (
	DriftClean   = "clean"
	DriftDrifted = "drifted"
	DriftUnknown = "unknown"
	DriftPending = "pending_change"
)

// Account 一个云账号。
type Account struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	Name          string `json:"name"`
	AccountID     string `json:"account_id"`
	DefaultRegion string `json:"default_region"`
	CredMode      string `json:"cred_mode"`
	RoleARN       string `json:"role_arn"`
	SecretRef     string `json:"secret_ref"`
	MaxParallel   int    `json:"max_parallel"`
	// InventoryTypes 是同步哪些云资源类型（空 = 默认：网络 + 计算）。
	// 没勾的类型不参与「未纳管」判定，否则拓扑上全是噪音。
	InventoryTypes []string `json:"inventory_types"`
	// InventorySyncedAt 是最近一次清单采集时间；空表示还没采过。
	InventorySyncedAt *time.Time `json:"inventory_synced_at,omitempty"`
	CreatedBy         string     `json:"created_by"`
	CreatedAt         time.Time  `json:"created_at"`
	// Workspaces 引用该账号的工作区数。删除账号前得先知道会挡掉谁。
	Workspaces int `json:"workspaces"`
}

// Workspace 一个 Git 目录 × 一个云账号 × 一个环境。
type Workspace struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	RepoURL     string `json:"repo_url"`
	Path        string `json:"path"`
	DefaultRef  string `json:"default_ref"`
	AccountID   string `json:"account_id"`
	AccountName string `json:"account_name"`
	Provider    string `json:"provider"`
	Env         string `json:"env"`
	TFVersion   string `json:"tf_version"`
	BackendKey  string `json:"backend_key"`
	// Vars 是非敏感变量，明文存；SecretRefs 只存「变量名 → runner 环境变量名」。
	// 值永远不进库，否则平台就成了一台存着所有环境密码的机器。
	Vars           map[string]string `json:"vars"`
	SecretRefs     map[string]string `json:"secret_refs"`
	AutoPlan       string            `json:"auto_plan"`
	AllowDestroy   bool              `json:"allow_destroy"`
	OwnerTeam      string            `json:"owner_team"`
	Enabled        bool              `json:"enabled"`
	LastAppliedSHA string            `json:"last_applied_sha"`
	DriftState     string            `json:"drift_state"`
	DriftCheckedAt *time.Time        `json:"drift_checked_at"`
	CreatedBy      string            `json:"created_by"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
	// OpenDrift 未处置的漂移项数（列表页直接显示，不再二次查询）
	OpenDrift int `json:"open_drift"`
}

// Change 一条资源变更摘要。不含 before/after 的具体值 —— plan 里可能有明文密码，
// 摘要是给人看「改了哪几条」，不是给人看值的。
type Change struct {
	Address string `json:"address"`
	Type    string `json:"type"`
	Actions string `json:"actions"` // create | update | delete | replace | read
}

// Summary plan 的摘要。
type Summary struct {
	Add     int      `json:"add"`
	Change  int      `json:"change"`
	Destroy int      `json:"destroy"`
	Changes []Change `json:"changes"`
	// Truncated 表示变更条数超过展示上限，明细被截断（计数仍然准确）。
	Truncated bool `json:"truncated,omitempty"`
}

// Run 一次运行。也是 tfrun 的任务队列行。
type Run struct {
	ID            string          `json:"id"`
	WorkspaceID   string          `json:"workspace_id"`
	WorkspaceName string          `json:"workspace_name"`
	Kind          string          `json:"kind"`
	Trigger       string          `json:"trigger"`
	Ref           string          `json:"ref"`
	CommitSHA     string          `json:"commit_sha"`
	PlanRunID     string          `json:"plan_run_id,omitempty"`
	Targets       []string        `json:"targets,omitempty"`
	StateSerial   *int64          `json:"state_serial,omitempty"`
	Summary       json.RawMessage `json:"summary"`
	AddCount      int             `json:"add_count"`
	ChangeCount   int             `json:"change_count"`
	DestroyCount  int             `json:"destroy_count"`
	State         string          `json:"state"`
	ExitCode      *int            `json:"exit_code"`
	Error         string          `json:"error"`
	HasLog        bool            `json:"has_log"`
	// LogKey 是对象存储里的位置。不回给前端：前端按 run id 取日志，
	// 拿到 key 只会让它有机会直接拼存储地址。
	LogKey      string `json:"-"`
	Reason      string `json:"reason"`
	RequestedBy string `json:"requested_by"`
	// RequestedID 只用于写库，不回给前端 —— 界面上显示的是邮箱/姓名。
	RequestedID string     `json:"-"`
	CreatedAt   time.Time  `json:"created_at"`
	StartedAt   *time.Time `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at"`
}

// Resource 资源快照。attrs 只保留白名单字段。
type Resource struct {
	WorkspaceID string         `json:"workspace_id"`
	Provider    string         `json:"provider"`
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	ID          string         `json:"id"`
	Region      string         `json:"region"`
	Attrs       map[string]any `json:"attrs"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

// DriftItem 一条未处置的漂移。
type DriftItem struct {
	ID        string    `json:"id"`
	Address   string    `json:"address"`
	Actions   string    `json:"actions"`
	AttrPath  string    `json:"attr_path"`
	Summary   string    `json:"summary"`
	State     string    `json:"state"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}
