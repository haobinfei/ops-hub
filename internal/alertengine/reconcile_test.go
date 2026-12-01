package alertengine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// recordingSink 记录投递了哪些事件，可以按需让投递失败。
type recordingSink struct {
	fires    []Event
	resolves []Event
	fireErr  error
	resolErr error
}

func (s *recordingSink) Fire(_ context.Context, ev Event) error {
	s.fires = append(s.fires, ev)
	return s.fireErr
}

func (s *recordingSink) Resolve(_ context.Context, ev Event) error {
	s.resolves = append(s.resolves, ev)
	return s.resolErr
}

func newTestEngine(t *testing.T) (*Engine, *recordingSink, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), DB: 1})
	t.Cleanup(func() { _ = rdb.Close() })
	sink := &recordingSink{}
	e := &Engine{State: NewStateStore(rdb), Sink: sink, Metrics: NewMetrics()}
	return e, sink, mr
}

// 规则下线必须补 resolved：库里那条 firing 只能靠它覆盖。
// 只删 Redis 状态不补事件，告警就永久挂在页面上（实测复现过）。
func TestRetireGoneResolvesAndClearsState(t *testing.T) {
	e, sink, _ := newTestEngine(t)
	ctx := context.Background()

	for _, fp := range []string{"fp1", "fp2"} {
		if err := e.State.SeedFiring(ctx, "ruleA", fp, 0); err != nil {
			t.Fatalf("准备状态失败: %v", err)
		}
	}

	e.retireGone(ctx, []Rule{{ID: "ruleA", Name: "已删除的规则", TeamName: "serving"}}, nil)

	if len(sink.resolves) != 2 {
		t.Fatalf("应该补发 2 条 resolved，实际 %d", len(sink.resolves))
	}
	left, err := e.State.SeriesOf(ctx, "ruleA")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("状态应被清空，还剩 %v", left)
	}
}

// 还在评估的规则不能被误清 —— 这是 retireGone 最容易写错的地方：
// 拿「新集合里找不到」当判据时，如果漏判分片，会把别的副本的规则一起清掉。
func TestRetireGoneKeepsAliveRules(t *testing.T) {
	e, sink, _ := newTestEngine(t)
	ctx := context.Background()

	_ = e.State.SeedFiring(ctx, "ruleA", "fp1", 0)

	e.retireGone(ctx, []Rule{{ID: "ruleA"}}, []Rule{{ID: "ruleA"}})

	if len(sink.resolves) != 0 {
		t.Errorf("规则还在，不该补发 resolved，实际 %d 条", len(sink.resolves))
	}
	if ok, _ := e.State.Exists(ctx, "ruleA", "fp1"); !ok {
		t.Error("规则还在，状态不该被清")
	}
}

// 补发失败时状态必须留着，否则下次对账也捞不回来。
func TestRetireGoneKeepsStateWhenResolveFails(t *testing.T) {
	e, sink, _ := newTestEngine(t)
	ctx := context.Background()
	sink.resolErr = errors.New("库挂了")

	_ = e.State.SeedFiring(ctx, "ruleA", "fp1", 0)
	e.retireGone(ctx, []Rule{{ID: "ruleA"}}, nil)

	if ok, _ := e.State.Exists(ctx, "ruleA", "fp1"); !ok {
		t.Error("补发失败时状态要保留，等下次再试")
	}
}

// SeedFiring 是 resolved 投递失败后的补救：种回去之后，下一轮才能重新走
// recovering → resolved，否则 Lua 已经把 key 删了，永远发不出第二次。
func TestSeedFiringMakesResolveRetryable(t *testing.T) {
	e, _, _ := newTestEngine(t)
	ctx := context.Background()

	if err := e.State.SeedFiring(ctx, "ruleA", "fp1", 0); err != nil {
		t.Fatalf("SeedFiring 失败: %v", err)
	}
	ok, err := e.State.Exists(ctx, "ruleA", "fp1")
	if err != nil || !ok {
		t.Fatalf("种下之后应该存在，got exists=%v err=%v", ok, err)
	}

	// 条件已不满足 → 应该走 recovering/resolved，而不是 inactive
	st, err := e.State.Update(ctx, "ruleA", "fp1", false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if st != StatusResolved {
		t.Errorf("recover=0 时应立刻 resolved，得到 %q（若为 inactive 说明状态没种上，resolved 会永久丢失）", st)
	}
}

// 规则下线后 ActiveRuleIDs 应该看不到它。
func TestActiveRuleIDsAfterReset(t *testing.T) {
	e, _, _ := newTestEngine(t)
	ctx := context.Background()

	_ = e.State.SeedFiring(ctx, "ruleA", "fp1", 0)
	_ = e.State.SeedFiring(ctx, "ruleB", "fp2", 0)

	ids, err := e.State.ActiveRuleIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ids["ruleA"] || !ids["ruleB"] {
		t.Fatalf("应该同时看到两条规则，实际 %v", ids)
	}

	_ = e.State.Reset(ctx, "ruleA", "fp1")
	ids, _ = e.State.ActiveRuleIDs(ctx)
	if ids["ruleA"] {
		t.Error("Reset 之后不该再出现 ruleA")
	}
}

// Exists 是对账的判据：DB 有 firing、这里返回 false 才补 resolved。
func TestExistsReflectsState(t *testing.T) {
	e, _, mr := newTestEngine(t)
	ctx := context.Background()

	_ = e.State.SeedFiring(ctx, "ruleA", "fp1", 0)
	if ok, _ := e.State.Exists(ctx, "ruleA", "fp1"); !ok {
		t.Fatal("刚种下应该存在")
	}

	// 模拟 Redis 丢数据（TTL 到期 / 重启）
	mr.FastForward(25 * time.Hour)

	if ok, _ := e.State.Exists(ctx, "ruleA", "fp1"); ok {
		t.Error("超过 24h TTL 后应该已经不存在 —— 这正是对账要捡的场景")
	}
}

// limit=0 必须表示「不限」。
// 曾经写成 len(out) >= limit，传 0 时恒成立，直接返回空列表 ——
// 对账拿 0 想扫全量状态，结果一条都看不到，反向对账完全失效且不报错。
func TestActiveStatesZeroLimitMeansAll(t *testing.T) {
	e, _, _ := newTestEngine(t)
	ctx := context.Background()

	for _, r := range []struct{ id, fp string }{{"ruleA", "fp1"}, {"ruleB", "fp2"}} {
		if err := e.State.SeedFiring(ctx, r.id, r.fp, 0); err != nil {
			t.Fatal(err)
		}
	}

	states, err := e.State.ActiveStates(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 {
		t.Fatalf("limit=0 应该返回全部 2 条，实际 %d 条", len(states))
	}
}
