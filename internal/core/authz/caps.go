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
	JobApprove = "job:approve"

	ReleaseRead    = "release:read"
	ReleaseCreate  = "release:create"
	ReleaseApprove = "release:approve"

	AssetRead   = "asset:read"
	AssetExport = "asset:export"
	AssetWrite  = "asset:write"

	TicketRead  = "ticket:read"
	TicketWrite = "ticket:write"

	IAMManage = "iam:manage"
	AuditRead = "audit:read"
)

// All 是全部能力的白名单，用于校验 roles.yaml 里没有拼错的名字。
var All = map[string]struct{}{
	AlertRead: {}, AlertSilence: {},
	JobRead: {}, JobExecute: {}, JobApprove: {},
	ReleaseRead: {}, ReleaseCreate: {}, ReleaseApprove: {},
	AssetRead: {}, AssetExport: {}, AssetWrite: {},
	TicketRead: {}, TicketWrite: {},
	IAMManage: {}, AuditRead: {},
}

// Wildcard 表示「全部能力」，只有 sre 这类角色用。
const Wildcard = "*"
