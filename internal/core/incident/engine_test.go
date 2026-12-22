package incident

import (
	"context"
	"fmt"
	"strings"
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

// replay 按给定顺序喂告警，返回最终存活（未关闭）的实例，以及落下来的父子关系。
// 这套"回放"就是 PRD 的验收方式：两种到达顺序都必须收敛成同一个形状。
//
// 父子模型（PRD 05 §#2）之后，"收敛"的含义变了：不再是"全部合成 1 个实例"
// （那正是被推翻的旧模型 —— 它让 DB 告警去改业务实例的锚点），
// 而是「1 个资源实例（父）+ N 个症状实例（子），且关系与到达顺序无关」。
func replay(t *testing.T, alerts []Alert) ([]Incident, map[string][]string) {
	t.Helper()
	e := NewEngine(newTree())
	var live []Incident
	// links：child → parents（与 core_incident_links 的读法一致）
	links := map[string][]string{}
	addLink := func(parent, child string) {
		for _, p := range links[child] {
			if p == parent {
				return
			}
		}
		links[child] = append(links[child], parent)
	}
	for i, a := range alerts {
		d := e.Decide(context.Background(), a, live)
		switch d.Action {
		case ActionCreate:
			id := fmt.Sprintf("i%d", i)
			live = append(live, Incident{
				ID:        id,
				RuleID:    a.RuleID,
				Dims:      a.Dims,
				Scope:     a.Scope,
				MergeKey:  e.MergeKey(a),
				Status:    "open",
				OpenedAt:  a.At,
				UpdatedAt: a.At,
			})
			for _, c := range d.LinkChildren {
				addLink(id, c)
			}
			for _, p := range d.LinkParents {
				addLink(p, id)
			}
		case ActionMerge:
			for k := range live {
				if live[k].ID != d.IncidentID {
					continue
				}
				if d.AnchorUp {
					// 锚点只上移：类别、维度都跟着换（US-103）
					live[k].RuleID = a.RuleID
					live[k].Dims = a.Dims
					live[k].Scope = a.Scope
				}
				live[k].UpdatedAt = a.At
			}
			for _, p := range d.LinkParents {
				addLink(p, d.IncidentID)
			}
		case ActionAmbiguous:
			t.Fatalf("第 %d 条告警判成平局（%s），验收要求能自动收敛", i+1, d.Reason)
		}
	}
	return live, links
}

// 两种到达顺序下，**形状必须一致**：1 个资源实例（父）+ 1 个业务实例（子），
// 且父子关系指向资源实例。
//
// 改造前这里断的是"1 个实例且锚点为 db_conn"。父子模型推翻了它：
// DB 告警不再去改业务实例的锚点（那会让一次共享资源故障在页面上
// 表现成"某个业务的故障"），而是自己独立成一个资源实例，
// 用父子关系表达"这些业务都受它影响"。两种到达顺序仍然收敛 ——
// 这是 US-101 真正要的东西 —— 只是收敛形状换了。
func TestMergeBothArrivalOrders(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	root := Alert{RuleID: "db_conn", Scope: "global", Dep: "rds:pg-prod-01", Dims: map[string]string{}, At: t0}
	timeout := Alert{RuleID: "timeout", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0.Add(time.Minute)}
	gateway := Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0.Add(2 * time.Minute)}

	check := func(order string, live []Incident, links map[string][]string) {
		t.Helper()
		if len(live) != 2 {
			t.Fatalf("%s：期望 2 个实例（1 资源父 + 1 业务子），得到 %d", order, len(live))
		}
		var parent, child string
		for _, inc := range live {
			if isResourceIncident(inc) {
				parent = inc.ID
			} else {
				child = inc.ID
			}
		}
		if parent == "" || child == "" {
			t.Fatalf("%s：应恰好 1 个资源实例与 1 个业务实例，得到 %v", order, live)
		}
		// 业务实例的类别不该被 DB 告警改掉（锚点升级只发生在同一实例内部）
		for _, inc := range live {
			if inc.ID == child && inc.RuleID == "db_conn" {
				t.Errorf("%s：业务实例的锚点被共享资源告警改成了 db_conn —— "+
					"父子模型下 DB 不该并入业务实例", order)
			}
		}
		// 关系必须成立，且方向是 资源 → 业务
		ps := links[child]
		if len(ps) != 1 || ps[0] != parent {
			t.Errorf("%s：期望子 %s 的父恰为资源实例 %s，得到 %v", order, child, parent, ps)
		}
	}

	// 顺序一：根因先到（DB 先告警，此时还没有业务实例）
	live1, links1 := replay(t, []Alert{root, timeout, gateway})
	check("根因先到", live1, links1)

	// 顺序二：症状先到（业务先告警，DB 迟到）
	live2, links2 := replay(t, []Alert{gateway, timeout, root})
	check("症状先到", live2, links2)
}

func TestCrossClusterNeverMerges(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	a := Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0}
	b := Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c2", "service": "api"}, At: t0.Add(time.Minute)}
	if live, _ := replay(t, []Alert{a, b}); len(live) != 2 {
		t.Fatalf("跨集群：期望 2 个实例（绝不合并），得到 %d", len(live))
	}
}

// 改造前叫 TestGlobalDepWithMultipleClustersGoesToHuman：同一个共享 DB 打满、
// 同时挂着 c1/c2 两个实例时，引擎没有维度证据判断它影响谁 → 判 ambiguous 留人工。
//
// 父子模型（PRD 05 §#2）之后这条**不再成立，也不该成立**：ambiguous 的代价是
// 那次故障**没有任何实例承载**（Resolve 返回空串 → 工单没有 incident_id），
// 而"10 app 依赖 1 DB"恰恰就是多候选 —— 也就是说最需要被解释的那类故障
// 反而被判成了"没人知道它影响谁"。父实例的身份是 dep 键，它不依赖
// "影响哪个业务"才能确定，所以不存在需要人工消歧的地方。
func TestGlobalDepWithMultipleClustersMakesParent(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	open := []Incident{
		{ID: "i1", RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, Status: "open", OpenedAt: t0, UpdatedAt: t0},
		{ID: "i2", RuleID: "gateway", Dims: map[string]string{"cluster": "c2", "service": "api"}, Status: "open", OpenedAt: t0, UpdatedAt: t0},
	}
	db := Alert{RuleID: "db_conn", Scope: "global", Dep: "rds:pg-prod-01", At: t0.Add(2 * time.Minute)}
	d := NewEngine(newTree()).Decide(context.Background(), db, open)

	if d.Action != ActionCreate {
		t.Fatalf("共享资源告警应建资源实例（父），得到 %s（%s）", d.Action, d.Reason)
	}
	if d.MergeKey != "dep:rds:pg-prod-01" {
		t.Errorf("资源实例的键应是 dep:rds:pg-prod-01，得到 %q", d.MergeKey)
	}
	if len(d.LinkChildren) != 2 {
		t.Errorf("两个集群的实例都受这个 DB 影响，都应记为子，得到 %v", d.LinkChildren)
	}
}

func TestTimeWindowRejectsStale(t *testing.T) {
	// 两天前那张同类单不该把今天的告警吞进去（否则"巧合"会被时间串起来）
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	open := []Incident{{ID: "old", RuleID: "gateway",
		Dims:      map[string]string{"cluster": "c1", "service": "api"},
		Status:    "open",
		OpenedAt:  t0.Add(-48 * time.Hour),
		UpdatedAt: t0.Add(-48 * time.Hour)}}
	in := Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0}
	if d := NewEngine(newTree()).Decide(context.Background(), in, open); d.Action != ActionCreate {
		t.Fatalf("超出时间窗应新建，得到 %s", d.Action)
	}

	// 窗内则并入
	open[0].UpdatedAt = t0.Add(-30 * time.Minute)
	if d := NewEngine(newTree()).Decide(context.Background(), in, open); d.Action != ActionMerge {
		t.Fatalf("窗口内应并入，得到 %s", d.Action)
	}
}

// 平局不再「不落库留人工」，而是**新建一组**（ADR 0002 Q2）。
//
// 改造前判 ActionAmbiguous，调用方只记一条 Warn 就返回空 id —— 那次故障
// 没有任何实例承载。分组是可重算的标注，新建一组的代价只是页面上多一组。
func TestTieCreatesNewGroup(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	open := []Incident{
		{ID: "a", RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, Status: "open", OpenedAt: t0},
		{ID: "b", RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, Status: "open", OpenedAt: t0},
	}
	in := Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0.Add(time.Minute)}
	d := NewEngine(newTree()).Decide(context.Background(), in, open)
	if d.Action != ActionCreate {
		t.Fatalf("平局应新建一组（不猜、也不丢），得到 %s（%s）", d.Action, d.Reason)
	}
	if !strings.Contains(d.Reason, "平局") {
		t.Errorf("新建理由里应保留平局原因供审计，得到 %q", d.Reason)
	}
}

func TestMergeKey(t *testing.T) {
	e := NewEngine(newTree())
	cases := []struct {
		in   Alert
		want string
	}{
		{Alert{RuleID: "gateway", Scope: "global", Dep: "rds:pg-prod-01"}, "dep:rds:pg-prod-01"},
		{Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "node": "n1"}}, "cluster:c1|gateway"},
		{Alert{RuleID: "timeout", Dims: map[string]string{"node": "n1", "service": "api"}}, "node:n1|timeout"},
		{Alert{RuleID: "gateway"}, ""},
	}
	for _, c := range cases {
		if got := e.MergeKey(c.in); got != c.want {
			t.Errorf("MergeKey(%+v) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// 锚点只上移：根因已恢复、症状还在时，新到的症状告警不能把锚点拉回去（US-104）。
//
// 这条在父子模型（PRD 05 §#2）下的形态变了：共享资源实例**不能当宿主**，
// 所以"症状后到"不再表现为"并入资源实例且不升锚点"，而是"新建业务实例，
// 同时把它记成资源实例的子"。锚点不回落这件事仍然成立 —— 它现在由
// isResourceIncident 保证（资源实例压根不会被并进），比"判定时不动手"更硬。
func TestAnchorNeverDowngrades(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	open := []Incident{{
		ID: "a", RuleID: "db_conn", Dims: map[string]string{}, Scope: "global",
		MergeKey: "dep:rds:pg-prod-01", Status: "open", OpenedAt: t0,
	}}
	in := Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0.Add(time.Minute)}
	d := NewEngine(newTree()).Decide(context.Background(), in, open)

	if d.Action != ActionCreate {
		t.Fatalf("共享资源实例不能当宿主（否则会改它的锚点），应新建，得到 %s", d.Action)
	}
	if len(d.LinkParents) != 1 || d.LinkParents[0] != "a" {
		t.Errorf("新建的业务实例应记 db_conn 资源实例为父，得到 %v", d.LinkParents)
	}
	if d.AnchorUp {
		t.Error("新建不该有锚点升级")
	}
	// 资源实例自身必须在这次判定里**一个字都没被改** —— 它没被并入，
	// 调用方也就无从改它。上面断言 Action=create 已经保证这一点。
}

// 事件型告警用更短的窗（US-503）。
//
// 场景来自 PRD 05 §六.4 的原话：「上午的抖动和下午的真故障混成一个实例」。
// 用状态型的 2 小时窗，两个相隔 40 分钟的点事件会被聚成同一次故障 ——
// 而它们其实是两次独立的事，页面上看不出区别。
func TestEventWindowIsShorter(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	open := []Incident{{
		ID: "a", RuleID: "gateway",
		Dims:      map[string]string{"cluster": "c1", "service": "api"},
		Status:    "open",
		OpenedAt:  t0,
		UpdatedAt: t0,
	}}
	// 40 分钟前开的实例：状态型窗（2h）内，事件型窗（20m）外
	in := Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"},
		At: t0.Add(40 * time.Minute), Rule: "Pod 重启次数异常", Event: true}

	e := NewEngine(newTree()).WithEventWindow(20 * time.Minute)
	if d := e.Decide(context.Background(), in, open); d.Action != ActionCreate {
		t.Fatalf("事件型告警超出事件窗（20 分钟）应新建，得到 %s（%s）", d.Action, d.Reason)
	}

	// 同样的输入，非事件型（状态型）在 2 小时窗内 → 并入。
	// 这一半是关键：不能把窗口一刀切成短的，状态型该照旧用 2 小时。
	in.Event = false
	if d := e.Decide(context.Background(), in, open); d.Action != ActionMerge {
		t.Fatalf("状态型告警在 2 小时窗内应并入，得到 %s（把窗口一刀切短了？）", d.Action)
	}
}

// 事件窗内的点事件仍要能聚（改短不等于不聚）。
//
// 少了这条，把窗口写成 0 或极短也能让上面那条测试通过 ——
// 而症状正是"一次滚动发布引起的连续重启被拆成几十个实例"（PRD 05 §六.4 的另一端）。
func TestEventWindowStillMergesWithinWindow(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	open := []Incident{{
		ID: "a", RuleID: "gateway",
		Dims:      map[string]string{"cluster": "c1", "service": "api"},
		Status:    "open",
		OpenedAt:  t0,
		UpdatedAt: t0,
	}}
	e := NewEngine(newTree()).WithEventWindow(20 * time.Minute)
	for _, delta := range []time.Duration{time.Second, 5 * time.Minute, 19 * time.Minute} {
		in := Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"},
			At: t0.Add(delta), Rule: "Pod 重启次数异常", Event: true}
		if d := e.Decide(context.Background(), in, open); d.Action != ActionMerge {
			t.Errorf("事件窗内（+%v）的同类事件应收进同一实例，得到 %s", delta, d.Action)
		}
	}
}

// 事件窗与状态窗必须**各自可调且互不影响**：注入事件窗不能改到状态窗。
//
// 一份判据两处实现的典型翻车方式就是这个：windowFor 里若写成"永远返回
// eventWindow()"，上面两条都还能过，但状态型的 2 小时闸门被悄悄关掉了。
func TestWindowForKeepsStateWindowIntact(t *testing.T) {
	e := NewEngine(newTree()).WithEventWindow(time.Minute)
	if got := e.windowFor(Alert{Event: true}); got != time.Minute {
		t.Errorf("事件型应取事件窗，得到 %v", got)
	}
	if got := e.windowFor(Alert{}); got != DefaultWindow {
		t.Errorf("状态型应取 DefaultWindow（%v），得到 %v —— "+
			"注入事件窗把状态窗也改了的话，跨小时的真故障续报会被拆开", DefaultWindow, got)
	}
	// 没注入时的回退值必须与 alertkind.EventWindow 同值（20 分钟），
	// 见 DefaultEventWindow 的注释：产线会注入，这里只是兜底。
	if got := NewEngine(newTree()).windowFor(Alert{Event: true}); got != 20*time.Minute {
		t.Errorf("未注入时事件窗回退值应为 20 分钟（与 alertkind.EventWindow 同值），得到 %v", got)
	}
}
