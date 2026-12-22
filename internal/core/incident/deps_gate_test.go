package incident

import (
	"context"
	"testing"
	"time"
)

// 测试内部用小写，避免与 engine_test 里的帮助函数重名
func timeForGate() time.Time { return time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC) }

type fakeLookup struct {
	served map[string][]string
	known  bool
}

func (f fakeLookup) ServedApps(_ context.Context, dep string) ([]string, bool) {
	if !f.known {
		return nil, false
	}
	return f.served[dep], true
}

// 核心场景：两个不相干业务同时报警，不能因为"同一个 DB 类别"被并成一张。
// 只有当 DB 确实服务了这个 app 时才放行。
func TestGateBlocksUnrelatedApp(t *testing.T) {
	g := NewGate(fakeLookup{
		known: true,
		served: map[string][]string{
			// db-a 只服务 api；db-b 服务 order
			"postgresql:db-a": {"api"},
			"postgresql:db-b": {"order"},
		},
	})
	ctx := context.Background()

	if !g.Allow(ctx, "postgresql:db-a", "api") {
		t.Error("db-a 确实服务 api，应放行")
	}
	if g.Allow(ctx, "postgresql:db-a", "order") {
		t.Error("db-a 不服务 order，必须挡住（这就是误并的来源）")
	}
}

// 表在、但没人连：这不是"缺证据"，是"确实没人用"，不该并
func TestGateBlocksWhenNobodyConnected(t *testing.T) {
	g := NewGate(fakeLookup{known: true, served: map[string][]string{}})
	if g.Allow(context.Background(), "postgresql:ghost", "api") {
		t.Error("没有任何 app 在连这个库时不该并")
	}
}

// 查不到依赖表 → 降级放行（等于改造前行为），不能因此让合并完全停摆
func TestGateDegradesWhenLookupUnavailable(t *testing.T) {
	g := NewGate(fakeLookup{known: false})
	if !g.Allow(context.Background(), "postgresql:db-a", "api") {
		t.Error("拿不到证据时保守放行")
	}
}

// 没有 gate（未注入）时等价于不校验
func TestNilGateAllows(t *testing.T) {
	var g *Gate
	if !g.Allow(context.Background(), "postgresql:db-a", "api") {
		t.Error("gate 为 nil 时应放行")
	}
}

func TestSameApp(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"api", "api", true},
		{"API", "api", true},
		{"api-v2", "api", true}, // 版本后缀
		{"api", "api-v2", true},
		{"api", "order", false},
		{"", "api", false},
	}
	for _, c := range cases {
		if got := SameApp(c.a, c.b); got != c.want {
			t.Errorf("SameApp(%q,%q)=%v，期望 %v", c.a, c.b, got, c.want)
		}
	}
}

func TestSplitDep(t *testing.T) {
	kind, id := SplitDep("postgresql:pg-prod-01")
	if kind != "postgresql" || id != "pg-prod-01" {
		t.Errorf("SplitDep 拆错: %q %q", kind, id)
	}
	for _, bad := range []string{"", "nope", ":x", "x:"} {
		if k, _ := SplitDep(bad); k != "" {
			t.Errorf("SplitDep(%q) 应判为非法", bad)
		}
	}
}

// 引擎层：共享资源告警与业务实例零维度交集时，证据门决定**认不认这个子**
//
// 改造前（父子模型之前）这里断的是"并入 / 不并入"；改造后共享资源告警
// 一律走 decideSharedDep 建/复用资源实例（父），业务实例只能成为它的**子**。
// 证据门的作用没变（它管的是"这个资源是否真的服务了那个 app"），
// 只是结论从 merge/create 变成 LinkChildren 里有没有那个实例。
func TestEngineGateDecidesCrossDomainMerge(t *testing.T) {
	t0 := timeForGate()
	tree := newTree()
	open := []Incident{{
		ID: "i1", RuleID: "gateway",
		Dims:   map[string]string{"cluster": "c1", "service": "api"},
		Status: "open", OpenedAt: t0, UpdatedAt: t0,
	}}
	db := Alert{RuleID: "db_conn", Scope: "global", Dep: "postgresql:db-a", At: t0.Add(time.Minute)}

	// 证据说 db-a 服务 api → 认成子
	e := NewEngine(tree).WithGate(NewGate(fakeLookup{
		known: true, served: map[string][]string{"postgresql:db-a": {"api"}},
	}))
	d := e.Decide(context.Background(), db, open)
	if d.Action != ActionCreate {
		t.Errorf("共享资源告警应建资源实例（父），得到 %s", d.Action)
	}
	if len(d.LinkChildren) != 1 || d.LinkChildren[0] != "i1" {
		t.Errorf("有证据时 i1 应记为子，得到 %v", d.LinkChildren)
	}

	// 证据说 db-a 不服务 api → 不认这个子
	e = NewEngine(tree).WithGate(NewGate(fakeLookup{
		known: true, served: map[string][]string{"postgresql:db-a": {"order"}},
	}))
	d = e.Decide(context.Background(), db, open)
	if len(d.LinkChildren) != 0 {
		t.Errorf("证据说没服务 api，不该把它记成子，得到 %v", d.LinkChildren)
	}
}
