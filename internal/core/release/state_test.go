package release

import "testing"

func TestNextStateHappyPath(t *testing.T) {
	steps := []struct{ from, action, want string }{
		{StateDraft, ActionSubmit, StatePendingApproval},
		{StatePendingApproval, ActionApprove, StateApproved},
		{StateApproved, ActionStart, StatePromotingNext},
		{StatePromotingNext, ActionNextConverged, StateObserving},
		{StateObserving, ActionRelease, StatePromotingMain},
		{StatePromotingMain, ActionMainConverged, StateSucceeded},
		{StateSucceeded, ActionRollback, StateRollingBack},
		{StateRollingBack, ActionRollbackDone, StateRolledBack},
	}
	for _, s := range steps {
		got, ok := NextState(s.from, s.action)
		if !ok || got != s.want {
			t.Errorf("%s --%s--> 期望 %s，实际 %q（ok=%v）", s.from, s.action, s.want, got, ok)
		}
	}
}

func TestNextStateRejectThenResubmit(t *testing.T) {
	if got, ok := NextState(StatePendingApproval, ActionReject); !ok || got != StateDraft {
		t.Fatalf("驳回应回 draft，实际 %q ok=%v", got, ok)
	}
	// 驳回后可以再次提交
	if got, ok := NextState(StateDraft, ActionSubmit); !ok || got != StatePendingApproval {
		t.Fatalf("驳回后应可再提交，实际 %q ok=%v", got, ok)
	}
}

func TestNextStateObservingPaths(t *testing.T) {
	// 判据 FAIL → failed（之后只能 retry / rollback）
	if got, ok := NextState(StateObserving, ActionVerdictFail); !ok || got != StateFailed {
		t.Fatalf("observing + verdict_fail 应到 failed，实际 %q ok=%v", got, ok)
	}
	// 观察期回滚
	if got, ok := NextState(StateObserving, ActionRollback); !ok || got != StateRollingBack {
		t.Fatalf("observing + rollback 应到 rolling_back，实际 %q ok=%v", got, ok)
	}
}

func TestNextStateFailedRetryByLeg(t *testing.T) {
	if got, ok := NextState(StateFailed, RetryAction(LegNext)); !ok || got != StatePromotingNext {
		t.Fatalf("failed + retry(next) 应回 promoting_next，实际 %q ok=%v", got, ok)
	}
	if got, ok := NextState(StateFailed, RetryAction(LegMain)); !ok || got != StatePromotingMain {
		t.Fatalf("failed + retry(main) 应回 promoting_main，实际 %q ok=%v", got, ok)
	}
	if got, ok := NextState(StateFailed, ActionRollback); !ok || got != StateRollingBack {
		t.Fatalf("failed + rollback 应到 rolling_back，实际 %q ok=%v", got, ok)
	}
}

func TestNextStateCancel(t *testing.T) {
	for _, st := range []string{StateDraft, StatePendingApproval, StateApproved} {
		if got, ok := NextState(st, ActionCancel); !ok || got != StateCancelled {
			t.Errorf("%s + cancel 应到 cancelled，实际 %q ok=%v", st, got, ok)
		}
	}
	// 已在跑的单不能取消
	for _, st := range []string{StatePromotingNext, StateObserving, StatePromotingMain} {
		if _, ok := NextState(st, ActionCancel); ok {
			t.Errorf("%s 不应允许 cancel", st)
		}
	}
}

func TestNextStateIllegal(t *testing.T) {
	cases := [][2]string{
		{StateDraft, ActionStart},            // 没审批不能开始
		{StateDraft, ActionRelease},          // 没升 next 不能放行
		{StatePendingApproval, ActionStart},  // 待审批不能开始
		{StateApproved, ActionRelease},       // 没开始就放行
		{StateApproved, ActionRollback},      // 没开始不能回滚
		{StateSucceeded, ActionRelease},      // 成功单不能再放行
		{StateSucceeded, ActionStart},        // 成功单不能重新开始
		{StateRolledBack, ActionRollback},    // 已回滚不能再回滚
		{StateCancelled, ActionSubmit},       // 已取消不能再提交
		{StateObserving, ActionStart},        // 不能重复 start
		{StatePromotingNext, ActionRelease},  // 没收敛不能放行主侧
		{StatePromotingNext, ActionRollback}, // 收敛中不允许直接回滚（失败后可回滚）
	}
	for _, c := range cases {
		if to, ok := NextState(c[0], c[1]); ok {
			t.Errorf("%s + %s 不应合法，却到了 %s", c[0], c[1], to)
		}
	}
}

func TestRunningAndTerminalStates(t *testing.T) {
	for _, st := range []string{StatePromotingNext, StateObserving, StatePromotingMain, StateRollingBack} {
		if !IsRunning(st) {
			t.Errorf("%s 应占并发锁", st)
		}
	}
	for _, st := range []string{StateDraft, StatePendingApproval, StateApproved, StateSucceeded, StateFailed, StateRolledBack, StateCancelled} {
		if IsRunning(st) {
			t.Errorf("%s 不应占并发锁", st)
		}
	}
	for _, st := range []string{StateSucceeded, StateRolledBack, StateCancelled} {
		if !IsTerminal(st) {
			t.Errorf("%s 应是终态", st)
		}
	}
}

func TestRetryAction(t *testing.T) {
	if RetryAction(LegNext) != ActionRetryNext || RetryAction(LegMain) != ActionRetryMain {
		t.Fatal("retry 动作与侧不匹配")
	}
	if RetryAction("") != ActionRetryNext {
		t.Fatal("空 leg 应保守回 next")
	}
}

// 单侧应用（无 next 侧，ADR 0008）：start 直接到 promoting_main；不经过 promoting_next / observing。
func TestStartStateSingleSide(t *testing.T) {
	if got := StartState(false); got != StatePromotingNext {
		t.Fatalf("两侧应用 start 应到 promoting_next，实际 %s", got)
	}
	if got := StartState(true); got != StatePromotingMain {
		t.Fatalf("单侧应用 start 应到 promoting_main，实际 %s", got)
	}
	// 单侧路径的后续迁移：promoting_main + main_converged → succeeded；
	// 失败 + retry_main → promoting_main；失败 + rollback → rolling_back。
	if got, ok := NextState(StartState(true), ActionMainConverged); !ok || got != StateSucceeded {
		t.Fatalf("单侧收敛应到 succeeded：%q ok=%v", got, ok)
	}
	if got, ok := NextState(StateFailed, ActionRetryMain); !ok || got != StatePromotingMain {
		t.Fatalf("单侧失败 retry_main 应回 promoting_main：%q ok=%v", got, ok)
	}
	if _, ok := NextState(StateApproved, ActionRelease); ok {
		t.Fatal("approved 不能直接 release（单侧也不需要 release）")
	}
}
