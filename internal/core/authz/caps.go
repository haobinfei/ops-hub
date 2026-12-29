package authz

// 能力清单：代码常量，不可运行时修改。
//
// 加一个能力意味着「系统里真的多了这个动作」，所以它必须跟实现它的代码
// 一起评审 —— 这也是为什么它不进 Git 配置、不进数据库。
const (
	AlertRead    = "alert:read"
	AlertSilence = "alert:silence"
	// AlertWrite 规则中心写能力：保存草稿/发布/回滚/试跑（ADR 0003 §9）。
	AlertWrite = "alert:write"

	JobRead    = "job:read"
	JobExecute = "job:execute"

	ReleaseRead   = "release:read"
	ReleaseCreate = "release:create"
	// v0.11 / 发布域 spec：审批放行与回滚分开、发布应用登记单独一个管理位。
	//   - release:approve  = 审批发布单 + 放行升 main（唯一闸门）
	//   - release:rollback = 回滚（恢复本单写过的两侧 key + sync 已同步侧）
	//   - release:admin    = 新建/编辑/归档发布应用（含凭据）
	ReleaseApprove  = "release:approve"
	ReleaseRollback = "release:rollback"
	ReleaseAdmin    = "release:admin"

	AssetRead   = "asset:read"
	AssetExport = "asset:export"
	AssetWrite  = "asset:write"

	TicketRead  = "ticket:read"
	TicketWrite = "ticket:write"
	// TicketComment 是「能往工单时间线写话，但不能改状态」（US-302）：
	// 订阅者（研发/业务）要能评论与申请接手，而这两件事**都不改状态**。
	//
	// 为什么不直接给他们 ticket:write：write 覆盖了认领（open → in_progress、
	// 写 acknowledged_at）、解决、关闭、拆分 —— 全是要改结构状态的动作。
	// 给了它，研发点一下「申请接手」就会把这单变成处理中并停掉升级倒计时，
	// 运维还没看就不能再升级了（见 0048 迁移的完整理由）。
	//
	// 为什么不放开到 ticket:read：readonly 角色的定义是「全平台可见，
	// 不能做任何写操作」。放到 read 就等于让只读角色悄悄获得写时间线的能力，
	// 与它自己的定义打架 —— 权限表里看不出来，是最难查的那种。
	TicketComment = "ticket:comment"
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
	AlertRead: {}, AlertSilence: {}, AlertWrite: {},
	JobRead: {}, JobExecute: {},
	ReleaseRead: {}, ReleaseCreate: {}, ReleaseApprove: {}, ReleaseRollback: {}, ReleaseAdmin: {},
	AssetRead: {}, AssetExport: {}, AssetWrite: {},
	TicketRead: {}, TicketWrite: {}, TicketComment: {}, RCAnalyze: {},
	IACRead: {}, IACPlan: {}, IACApply: {}, IACManage: {},
	IAMManage: {}, AuditRead: {},
}

// Wildcard 表示「全部能力」，只有 sre 这类角色用。
const Wildcard = "*"
