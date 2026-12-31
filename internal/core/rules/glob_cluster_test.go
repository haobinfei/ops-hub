package rules

import (
	"testing"

	"github.com/haobinfei/ops-hub/internal/alertengine"
)

// 同一对规则落在多个 class 桶里，只能生成一条 implies 链边
//（主键 (from,to,kind) 不含 scope；2027-01-01 生产导入撞主键的回归测试）。
func TestImpliesClusterEdgesDedupsAcrossClasses(t *testing.T) {
	rules := []RuleJSON{
		{ID: "a", Name: "PG 慢"},
		{ID: "b", Name: "5xx 高"},
	}
	maps := []faultMapping{
		{pattern: "*PG*", class: "db", notify: "ticket"},
		{pattern: "*5xx*", class: "db", notify: "evidence"},
		{pattern: "PG 慢", class: "latency", notify: ""},
		{pattern: "5xx 高", class: "latency", notify: ""},
	}
	edges, unmatched := impliesClusterEdges(maps, rules)
	if len(edges) != 1 {
		t.Fatalf("跨 class 重复对应只留 1 条边，得到 %d 条: %+v", len(edges), edges)
	}
	if edges[0].From != "a" || edges[0].To != "b" || edges[0].Kind != alertengine.EdgeImplies {
		t.Fatalf("链边方向错: %+v", edges[0])
	}
	if len(unmatched) != 0 {
		t.Fatalf("不应有未匹配 glob: %v", unmatched)
	}
}

func TestImpliesClusterEdgesChainAndNotify(t *testing.T) {
	rules := []RuleJSON{
		{ID: "b", Name: "PG 死锁"},
		{ID: "a", Name: "PG 慢"},
		{ID: "c", Name: "PG 连接满"},
	}
	maps := []faultMapping{
		{pattern: "PG *", class: "db", notify: "evidence"},
		{pattern: "没有命中的模式", class: "db", notify: "ticket"},
	}
	edges, unmatched := impliesClusterEdges(maps, rules)
	// a→b→c（按 id 排序后的相邻链）
	if len(edges) != 2 || edges[0].From != "a" || edges[0].To != "b" || edges[1].From != "b" || edges[1].To != "c" {
		t.Fatalf("链边错: %+v", edges)
	}
	for _, r := range rules {
		if r.Notify != "evidence" {
			t.Fatalf("规则 %s 的 notify 未写回: %q", r.ID, r.Notify)
		}
	}
	if len(unmatched) != 1 || unmatched[0] != "没有命中的模式" {
		t.Fatalf("unmatched 应只含未命中的 pattern: %v", unmatched)
	}
}

func TestImpliesClusterEdgesSkipsSingletonBucket(t *testing.T) {
	rules := []RuleJSON{{ID: "a", Name: "PG 慢"}}
	edges, unmatched := impliesClusterEdges(
		[]faultMapping{{pattern: "PG *", class: "db", notify: ""}}, rules)
	if len(edges) != 0 {
		t.Fatalf("单规则桶不应生成边: %+v", edges)
	}
	if len(unmatched) != 0 {
		t.Fatalf("不应有 unmatched: %v", unmatched)
	}
}
