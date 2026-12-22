package incident

import (
	"context"
	"testing"
	"time"

	"github.com/haobinfei/ops-hub/internal/alertengine"
	"github.com/haobinfei/ops-hub/internal/core/rules"
)

func testCatalog() *rules.Catalog {
	rulesList := []alertengine.Rule{
		{ID: "pg_conn", Name: "PG 连接数打满", Notify: "ticket", Enabled: true},
		{ID: "api_5xx", Name: "5xx 升高", Notify: "ticket", Enabled: true},
		{ID: "redis_lat", Name: "Redis 延迟", Notify: "ticket", Enabled: true},
		{ID: "dns_fail", Name: "DNS 解析失败", Notify: "ticket", Enabled: true},
	}
	edges := []alertengine.RuleEdge{
		{From: "pg_conn", To: "api_5xx", Kind: alertengine.EdgeCauses, Scope: alertengine.ScopeSameCluster},
		{From: "redis_lat", To: "pg_conn", Kind: alertengine.EdgeCauses, Scope: alertengine.ScopeSameCluster},
		{From: "pg_conn", To: "api_5xx", Kind: alertengine.EdgeSuppresses, Scope: alertengine.ScopeSameNode, Equal: "node"},
	}
	return rules.NewStaticCatalog(rulesList, edges)
}

func TestMergeKeyUsesRuleID(t *testing.T) {
	eng := NewEngine(testCatalog())
	a := Alert{RuleID: "api_5xx", Dims: map[string]string{"cluster": "c1", "service": "api"}}
	if got, want := eng.MergeKey(a), "cluster:c1|api_5xx"; got != want {
		t.Fatalf("merge_key = %q, want %q（<level>:<value>|<rule_id>）", got, want)
	}
	// 同规则重复告警按同键并入
	open := []Incident{{
		ID: "i1", RuleID: "api_5xx", Dims: a.Dims, MergeKey: eng.MergeKey(a),
		Status: "open", OpenedAt: a.At.Add(-time.Minute), UpdatedAt: a.At.Add(-time.Minute),
	}}
	d := eng.Decide(context.Background(), a, open)
	if d.Action != ActionMerge || d.IncidentID != "i1" {
		t.Fatalf("同规则重复告警应直接并入同实例，得到 %+v", d)
	}
}

func TestCrossRuleMergeFromRuleGraphBothOrders(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(testCatalog())
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	dims := map[string]string{"cluster": "c1", "service": "api"}

	// 症状先到：api_5xx 建实例，根因 pg_conn 迟到 → 并入并上移锚点
	open := []Incident{{ID: "i1", RuleID: "api_5xx", Dims: dims, MergeKey: "cluster:c1|api_5xx",
		Status: "open", OpenedAt: base, UpdatedAt: base}}
	root := Alert{RuleID: "pg_conn", Dims: dims, At: base.Add(time.Minute)}
	d := eng.Decide(ctx, root, open)
	if d.Action != ActionMerge || d.IncidentID != "i1" {
		t.Fatalf("根因迟到应并入症状实例，得到 %+v", d)
	}
	if !d.AnchorUp || d.AnchorFrom != "api_5xx" || d.AnchorTo != "pg_conn" {
		t.Fatalf("根因更靠上游应上移锚点 api_5xx → pg_conn，得到 %+v", d)
	}

	// 根因先到：pg_conn 先建，症状 api_5xx 后到 → 并入且锚点不回落
	open2 := []Incident{{ID: "i2", RuleID: "pg_conn", Dims: dims, MergeKey: "cluster:c1|pg_conn",
		Status: "open", OpenedAt: base, UpdatedAt: base}}
	sym := Alert{RuleID: "api_5xx", Dims: dims, At: base.Add(time.Minute)}
	d2 := eng.Decide(ctx, sym, open2)
	if d2.Action != ActionMerge || d2.IncidentID != "i2" {
		t.Fatalf("症状后到应并入根因实例，得到 %+v", d2)
	}
	if d2.AnchorUp {
		t.Fatalf("症状不得把锚点下移/回落，得到 %+v", d2)
	}
}

func TestNoEdgeNoMerge(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(testCatalog())
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	dims := map[string]string{"cluster": "c1", "service": "api"}
	// 两条规则之间没有任何 causes 边 → 不归并（多建单但不丢告警）
	open := []Incident{{ID: "i1", RuleID: "dns_fail", Dims: dims, MergeKey: "cluster:c1|dns_fail",
		Status: "open", OpenedAt: base, UpdatedAt: base}}
	in := Alert{RuleID: "api_5xx", Dims: dims, At: base.Add(time.Minute)}
	d := eng.Decide(ctx, in, open)
	if d.Action != ActionCreate {
		t.Fatalf("无规则级边时不得归并（边为零=不归并），得到 %+v", d)
	}
}

func TestSuppressorsFromRuleEdges(t *testing.T) {
	cat := testCatalog()
	edges := cat.SuppressEdges(context.Background(), "api_5xx")
	if len(edges) != 1 || edges[0].From != "pg_conn" || edges[0].Equal != "node" {
		t.Fatalf("应读到规则级抑制边 pg_conn → api_5xx equal=node，得到 %+v", edges)
	}
	// 空 equal 不抑制：这是消费侧的唯一判据（在这里也钉住“字段原样保留”）
	if got := cat.Suppressors(context.Background(), "redis_lat"); len(got) != 0 {
		t.Fatalf("没有抑制边应返回空，得到 %+v", got)
	}
}
