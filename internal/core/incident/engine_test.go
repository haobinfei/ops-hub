package incident

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// fakeTree：db_conn → timeout → gateway（越靠左越靠根因）
type fakeTree struct{ edges map[string][]string }

func (t fakeTree) Causes(_ context.Context, class string) []string { return t.edges[class] }

func (t fakeTree) Depth(_ context.Context, class string) int {
	var depth func(string, map[string]bool) int
	depth = func(c string, seen map[string]bool) int {
		if seen[c] {
			return 0
		}
		seen[c] = true
		best := 0
		for _, up := range t.edges[c] {
			if d := 1 + depth(up, seen); d > best {
				best = d
			}
		}
		return best
	}
	return depth(class, map[string]bool{})
}

func newTree() fakeTree {
	return fakeTree{edges: map[string][]string{
		"timeout": {"db_conn"},
		"gateway": {"timeout"},
	}}
}

// replay 按给定顺序喂告警，返回最终存活（未关闭）的实例。
// 这套"回放"就是 PRD 的验收方式：两种到达顺序都必须收敛成 1 个实例。
func replay(t *testing.T, alerts []Alert) []Incident {
	t.Helper()
	e := NewEngine(newTree())
	var live []Incident
	for i, a := range alerts {
		d := e.Decide(context.Background(), a, live)
		switch d.Action {
		case ActionCreate:
			live = append(live, Incident{
				ID:        fmt.Sprintf("i%d", i),
				Class:     a.Class,
				Dims:      a.Dims,
				Scope:     a.Scope,
				Status:    "open",
				OpenedAt:  a.At,
				UpdatedAt: a.At,
			})
		case ActionMerge:
			for k := range live {
				if live[k].ID != d.IncidentID {
					continue
				}
				if d.AnchorUp {
					// 锚点只上移：类别、维度都跟着换（US-103）
					live[k].Class = a.Class
					live[k].Dims = a.Dims
					live[k].Scope = a.Scope
				}
				live[k].UpdatedAt = a.At
			}
		case ActionAmbiguous:
			t.Fatalf("第 %d 条告警判成平局（%s），验收要求能自动收敛", i+1, d.Reason)
		}
	}
	return live
}

func TestMergeBothArrivalOrders(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	root := Alert{Class: "db_conn", Scope: "global", Dep: "rds:pg-prod-01", Dims: map[string]string{}, At: t0}
	timeout := Alert{Class: "timeout", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0.Add(time.Minute)}
	gateway := Alert{Class: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0.Add(2 * time.Minute)}

	// 顺序一：根因先到（DB 先告警）
	live := replay(t, []Alert{root, timeout, gateway})
	if len(live) != 1 {
		t.Fatalf("根因先到：期望 1 个实例，得到 %d", len(live))
	}
	if live[0].Class != "db_conn" {
		t.Errorf("根因先到：锚点应为 db_conn，得到 %s", live[0].Class)
	}

	// 顺序二：症状先到（5xx 先告警，根因迟到）
	live = replay(t, []Alert{gateway, timeout, root})
	if len(live) != 1 {
		t.Fatalf("症状先到：期望 1 个实例，得到 %d", len(live))
	}
	if live[0].Class != "db_conn" {
		t.Errorf("症状先到：锚点应升级到 db_conn，得到 %s", live[0].Class)
	}
}

func TestCrossClusterNeverMerges(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	a := Alert{Class: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0}
	b := Alert{Class: "gateway", Dims: map[string]string{"cluster": "c2", "service": "api"}, At: t0.Add(time.Minute)}
	if live := replay(t, []Alert{a, b}); len(live) != 2 {
		t.Fatalf("跨集群：期望 2 个实例（绝不合并），得到 %d", len(live))
	}
}

func TestGlobalDepWithMultipleClustersGoesToHuman(t *testing.T) {
	// 同一个共享 DB 打满，同时挂着 c1、c2 两个实例：引擎没有维度证据判断
	// 它影响谁，不能按"症状起点更早"去猜 —— 判 ambiguous 留给人工。
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	open := []Incident{
		{ID: "i1", Class: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, Status: "open", OpenedAt: t0, UpdatedAt: t0},
		{ID: "i2", Class: "gateway", Dims: map[string]string{"cluster": "c2", "service": "api"}, Status: "open", OpenedAt: t0, UpdatedAt: t0},
	}
	db := Alert{Class: "db_conn", Scope: "global", Dep: "rds:pg-prod-01", At: t0.Add(2 * time.Minute)}
	d := NewEngine(newTree()).Decide(context.Background(), db, open)
	if d.Action != ActionAmbiguous {
		t.Fatalf("共享资源多候选应留人工，得到 %s（%s）", d.Action, d.Reason)
	}
}

func TestTimeWindowRejectsStale(t *testing.T) {
	// 两天前那张同类单不该把今天的告警吞进去（否则"巧合"会被时间串起来）
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	open := []Incident{{ID: "old", Class: "gateway",
		Dims:      map[string]string{"cluster": "c1", "service": "api"},
		Status:    "open",
		OpenedAt:  t0.Add(-48 * time.Hour),
		UpdatedAt: t0.Add(-48 * time.Hour)}}
	in := Alert{Class: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0}
	if d := NewEngine(newTree()).Decide(context.Background(), in, open); d.Action != ActionCreate {
		t.Fatalf("超出时间窗应新建，得到 %s", d.Action)
	}

	// 窗内则并入
	open[0].UpdatedAt = t0.Add(-30 * time.Minute)
	if d := NewEngine(newTree()).Decide(context.Background(), in, open); d.Action != ActionMerge {
		t.Fatalf("窗口内应并入，得到 %s", d.Action)
	}
}

func TestTieGoesToHuman(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	open := []Incident{
		{ID: "a", Class: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, Status: "open", OpenedAt: t0},
		{ID: "b", Class: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, Status: "open", OpenedAt: t0},
	}
	in := Alert{Class: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0.Add(time.Minute)}
	d := NewEngine(newTree()).Decide(context.Background(), in, open)
	if d.Action != ActionAmbiguous {
		t.Fatalf("平局应该留给人工，得到 %s（%s）", d.Action, d.Reason)
	}
}

func TestMergeKey(t *testing.T) {
	e := NewEngine(newTree())
	cases := []struct {
		in   Alert
		want string
	}{
		{Alert{Class: "gateway", Scope: "global", Dep: "rds:pg-prod-01"}, "dep:rds:pg-prod-01"},
		{Alert{Class: "gateway", Dims: map[string]string{"cluster": "c1", "node": "n1"}}, "cluster:c1|gateway"},
		{Alert{Class: "timeout", Dims: map[string]string{"node": "n1", "service": "api"}}, "node:n1|timeout"},
		{Alert{Class: "gateway"}, ""},
	}
	for _, c := range cases {
		if got := e.MergeKey(c.in); got != c.want {
			t.Errorf("MergeKey(%+v) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

func TestAnchorNeverDowngrades(t *testing.T) {
	// 根因已恢复、症状还在：新到的是症状告警，锚点不能落回 gateway（US-104）
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	open := []Incident{{ID: "a", Class: "db_conn", Dims: map[string]string{}, Scope: "global",
		Status: "open", OpenedAt: t0}}
	in := Alert{Class: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0.Add(time.Minute)}
	d := NewEngine(newTree()).Decide(context.Background(), in, open)
	if d.Action != ActionMerge || d.AnchorUp {
		t.Fatalf("症状后到应该并入且不升级锚点，得到 action=%s anchorUp=%v", d.Action, d.AnchorUp)
	}
}
