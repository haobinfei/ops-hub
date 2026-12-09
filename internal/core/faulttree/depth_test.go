package faulttree

import (
	"context"
	"testing"
	"time"
)

// Depth 只读内存里的 classes/edges，不碰 DB，所以可以脱离数据库测。
func newTestResolver(edges []Edge, classes ...string) *Resolver {
	r := &Resolver{
		classes: map[string]FaultClass{},
		edges:   edges,
		loaded:  time.Now(),
		ttl:     1 << 30,
	}
	for _, c := range classes {
		r.classes[c] = FaultClass{ID: c}
	}
	return r
}

func TestDepth(t *testing.T) {
	r := newTestResolver(
		[]Edge{
			{From: "db_conn", To: "timeout", Kind: "causes"},
			{From: "timeout", To: "gateway", Kind: "causes"},
			{From: "db_conn", To: "gateway", Kind: "causes"}, // 直连也算
		},
		"db_conn", "timeout", "gateway",
	)
	ctx := context.Background()
	cases := map[string]int{
		"db_conn": 0, // 没有上游 → 最靠根因
		"timeout": 1,
		"gateway": 2,
	}
	for class, want := range cases {
		if got := r.Depth(ctx, class); got != want {
			t.Errorf("Depth(%s)=%d，期望 %d", class, got, want)
		}
	}
	// 未知类别按最靠症状处理
	if got := r.Depth(ctx, "不存在"); got < 1<<19 {
		t.Errorf("未知类别应返回很深的层级，得到 %d", got)
	}
	if got := r.Depth(ctx, ""); got < 1<<19 {
		t.Errorf("空类别应返回很深的层级，得到 %d", got)
	}
}

// 环状配置不能死循环
func TestDepthCycleSafe(t *testing.T) {
	r := newTestResolver(
		[]Edge{
			{From: "a", To: "b", Kind: "causes"},
			{From: "b", To: "a", Kind: "causes"},
		},
		"a", "b",
	)
	got := r.Depth(context.Background(), "a")
	if got < 0 || got > 3 {
		t.Errorf("环状配置应截断，得到 %d", got)
	}
}

// 抑制边不算因果层级
func TestDepthIgnoresSuppresses(t *testing.T) {
	r := newTestResolver(
		[]Edge{{From: "node", To: "gateway", Kind: "suppresses"}},
		"node", "gateway",
	)
	if got := r.Depth(context.Background(), "gateway"); got != 0 {
		t.Errorf("suppresses 边不该贡献层级，得到 %d", got)
	}
}
