package authz

// 能力清单：代码常量，不可运行时修改。
//
// 加一个能力意味着「系统里真的多了这个动作」，所以它必须跟实现它的代码
// 一起评审 —— 这也是为什么它不进 Git 配置、不进数据库。
const (
	AlertRead    = "alert:read"
	AlertSilence = "alert:silence"

	JobRead    = "job:read"
	JobExecute = "job:execute"

	ReleaseRead   = "release:read"
	ReleaseCreate = "release:create"

	AssetRead   = "asset:read"
	AssetExport = "asset:export"
	AssetWrite  = "asset:write"

	TicketRead  = "ticket:read"
	TicketWrite = "ticket:write"
	// 根因分析会消耗模型额度，和「能改工单」分开：
	// 只读审计、发布工程师不该顺手点一下就把钱花掉。
	RCAnalyze = "rca:analyze"

	// 基础设施域（Terraform）。apply 与 destroy 是「会改变云上资源」的动作，
	// 与「能看」严格分开：只读审计角色不该有 iac:plan 之外的东西。
	IACRead   = "iac:read"
	IACPlan   = "iac:plan"
	IACApply  = "iac:apply"
	IACManage = "iac:admin"

	IAMManage = "iam:manage"
	AuditRead = "audit:read"
)

// All 是全部能力的白名单，用于校验 roles.yaml 里没有拼错的名字。
var All = map[string]struct{}{
	AlertRead: {}, AlertSilence: {},
	JobRead: {}, JobExecute: {},
	ReleaseRead: {}, ReleaseCreate: {},
	AssetRead: {}, AssetExport: {}, AssetWrite: {},
	TicketRead: {}, TicketWrite: {}, RCAnalyze: {},
	IACRead: {}, IACPlan: {}, IACApply: {}, IACManage: {},
	IAMManage: {}, AuditRead: {},
}

// Wildcard 表示「全部能力」，只有 sre 这类角色用。
const Wildcard = "*"
