package release

// 发布单状态机（PRD §4，v0.11 语义）。
//
//	 draft ──submit──▶ pending_approval ──approve──▶ approved
//	                      │                            │
//	                      └─reject──▶ draft            ├─start──▶ promoting_next
//	                                                   │              │
//	                                                   │      ┌───────┴───────┐
//	                                                   │      ▼               ▼
//	                                                   │   observing        failed ──retry──┐
//	                                                   │      │               ▲           │
//	                                                   │      ├─verdict FAIL──┘           │
//	                                                   │      ├─release──▶ promoting_main │
//	                                                   │      │               │           │
//	                                                   │      │               ▼           │
//	                                                   │      │          succeeded        │
//	                                                   │      │               │           │
//	                                                   │      └─rollback──▶ rolling_back ──┘
//	                                                   │                            │
//	                                                   │                       rolled_back
//	                                                   └─cancel──▶ cancelled
//
// 关键语义：
//   - 只有 approved → promoting_next（start）与回滚（rollback）会写 gitops；
//     observing → promoting_main（release）**不写 git**，只调一次 sync。
//   - 单侧应用（无 next 侧，ADR 0008）没有 promoting_next / observing 两段：
//     start 直接到 promoting_main（StartState(true)），收敛即 succeeded；
//     失败只能 retry_main / rollback，回滚只 sync 主侧。
//   - succeeded → rolling_back 允许（先校验本单仍是该组 key 的最新写入者，否则 409）。
//   - failed 之后只能 retry（按 current_leg 回到 promoting_next / promoting_main）或 rollback。
//   - 并发锁：同一应用同一时刻只允许一张单处于 RunningStates（见 store 的部分唯一索引）。

// 状态常量。
const (
	StateDraft           = "draft"
	StatePendingApproval = "pending_approval"
	StateApproved        = "approved"
	StatePromotingNext   = "promoting_next"
	StateObserving       = "observing"
	StatePromotingMain   = "promoting_main"
	StateSucceeded       = "succeeded"
	StateFailed          = "failed"
	StateRollingBack     = "rolling_back"
	StateRolledBack      = "rolled_back"
	StateCancelled       = "cancelled"
)

// 动作常量（release_events.action 与状态机迁移共用一套词）。
const (
	ActionSubmit        = "submit"
	ActionApprove       = "approve"
	ActionReject        = "reject"
	ActionStart         = "start"
	ActionNextConverged = "next_converged"
	ActionRelease       = "release"
	ActionMainConverged = "main_converged"
	ActionFail          = "fail"
	ActionVerdictFail   = "verdict_fail"
	ActionRetryNext     = "retry_next"
	ActionRetryMain     = "retry_main"
	ActionRollback      = "rollback"
	ActionRollbackDone  = "rollback_done"
	ActionCancel        = "cancel"
)

// transitions 是「(当前状态, 动作) → 目标状态」的完整白名单；不在表里的一律 409。
var transitions = map[[2]string]string{
	{StateDraft, ActionSubmit}:            StatePendingApproval,
	{StatePendingApproval, ActionApprove}: StateApproved,
	{StatePendingApproval, ActionReject}:  StateDraft,
	{StateDraft, ActionCancel}:            StateCancelled,
	{StatePendingApproval, ActionCancel}:  StateCancelled,
	{StateApproved, ActionCancel}:         StateCancelled,

	{StateApproved, ActionStart}:              StatePromotingNext,
	{StatePromotingNext, ActionNextConverged}: StateObserving,
	{StatePromotingNext, ActionFail}:          StateFailed,

	{StateObserving, ActionRelease}:     StatePromotingMain,
	{StateObserving, ActionFail}:        StateFailed,
	{StateObserving, ActionVerdictFail}: StateFailed,
	{StateObserving, ActionRollback}:    StateRollingBack,

	{StatePromotingMain, ActionMainConverged}: StateSucceeded,
	{StatePromotingMain, ActionFail}:          StateFailed,
	{StatePromotingMain, ActionRollback}:      StateRollingBack,

	{StateSucceeded, ActionRollback}: StateRollingBack,

	{StateFailed, ActionRetryNext}: StatePromotingNext,
	{StateFailed, ActionRetryMain}: StatePromotingMain,
	{StateFailed, ActionRollback}:  StateRollingBack,

	{StateRollingBack, ActionRollbackDone}: StateRolledBack,
	{StateRollingBack, ActionFail}:         StateFailed,
}

// NextState 按状态机白名单给出迁移结果；非法跃迁返回 ("", false)（handler 回 409）。
func NextState(from, action string) (string, bool) {
	to, ok := transitions[[2]string{from, action}]
	return to, ok
}

// StartState 返回 approved + start 的目标状态：
//   - 两侧应用（有 next 侧）：promoting_next，先升小流量侧、观察、放行后主侧；
//   - 单侧应用（无 next 侧，ADR 0008）：promoting_main，一次 commit 只写 main key + 一次 sync 主侧，
//     不经过 promoting_next / observing（没有可观察的小流量侧）。
//
// 迁移白名单仍由 NextState(approved, start) 把关；本函数只决定 start 落到哪一侧。
func StartState(singleSide bool) string {
	if singleSide {
		return StatePromotingMain
	}
	return StatePromotingNext
}

// RunningStates 是占并发锁（同一应用同时只允许一张）的状态集合。
var RunningStates = map[string]bool{
	StatePromotingNext: true,
	StateObserving:     true,
	StatePromotingMain: true,
	StateRollingBack:   true,
}

// IsRunning 报告该状态是否占「同一应用同时只有一张在跑」的锁。
func IsRunning(state string) bool { return RunningStates[state] }

// TerminalStates 是不能再往下走的状态（succeeded / rolled_back / cancelled）。
func IsTerminal(state string) bool {
	return state == StateSucceeded || state == StateRolledBack || state == StateCancelled
}

// RetryAction 根据失败时所在的侧给出重试动作（current_leg：next → retry_next；main → retry_main）。
func RetryAction(leg string) string {
	if leg == LegMain {
		return ActionRetryMain
	}
	return ActionRetryNext
}

// 版本模式的合法动作子集（independent 是每组件一条链，但单的状态仍是同一套）。
// 这里只做「不可对 independent 单调 locked 专属动作」这类保护：两者状态迁移相同，
// 区别在 components[].state 与执行粒度，所以不单独分流状态机。
