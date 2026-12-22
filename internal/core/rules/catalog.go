package rules

import (
	"context"
	"sync"
	"time"

	"github.com/haobinfei/ops-hub/internal/alertengine"
)

// Catalog 是运行时只读视图（incident.Tree / ticket 分诊的规则元数据）。
// 按 active_version 缓存；版本变了才重读全量快照（与 alertd 的传播语义一致）。
type Catalog struct {
	store *Store

	mu       sync.RWMutex
	version  int
	loaded   bool
	rules    []alertengine.Rule
	ruleMap  map[string]alertengine.Rule
	edges    []alertengine.RuleEdge
	depth    map[string]int
	loadedAt time.Time
}

func NewCatalog(store *Store) *Catalog {
	return &Catalog{store: store}
}

func NewStaticCatalog(rules []alertengine.Rule, edges []alertengine.RuleEdge) *Catalog {
	c := &Catalog{}
	c.set(rules, edges)
	return c
}

func (c *Catalog) set(rules []alertengine.Rule, edges []alertengine.RuleEdge) {
	cpRules := append([]alertengine.Rule(nil), rules...)
	cpEdges := append([]alertengine.RuleEdge(nil), edges...)
	rm := make(map[string]alertengine.Rule, len(cpRules))
	snap := make([]RuleJSON, 0, len(cpRules))
	for _, r := range cpRules {
		rm[r.ID] = r
		snap = append(snap, RuleFromEngine(r))
	}
	c.mu.Lock()
	c.rules, c.ruleMap, c.edges = cpRules, rm, cpEdges
	c.depth = computeDepths(snap, cpEdges)
	c.loaded = true
	c.loadedAt = time.Now()
	c.mu.Unlock()
}

func (c *Catalog) refresh(ctx context.Context) {
	if c.store == nil {
		return
	}
	c.mu.RLock()
	ver := c.version
	loaded := c.loaded
	c.mu.RUnlock()
	if loaded && time.Since(c.loadedAt) < 2*time.Second {
		return
	}
	v, err := c.store.ActiveVersion(ctx)
	if err != nil {
		return // 读失败保留上一份有效视图
	}
	c.mu.RLock()
	same := c.loaded && v == ver
	c.mu.RUnlock()
	if same {
		c.mu.Lock()
		c.loadedAt = time.Now()
		c.mu.Unlock()
		return
	}
	snap, err := c.store.LoadRelease(ctx, v)
	if err != nil {
		if v == 0 {
			c.set(nil, nil)
		}
		return
	}
	engRules, engEdges := snap.engine()
	c.mu.Lock()
	c.version = v
	c.mu.Unlock()
	c.set(engRules, engEdges)
}

func (c *Catalog) Version() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.version
}

// Causes 返回 ruleID 的直接上游规则（causes 边 from → to 的 from）。
func (c *Catalog) Causes(ctx context.Context, ruleID string) []string {
	c.refresh(ctx)
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []string
	for _, e := range c.edges {
		if e.Kind == alertengine.EdgeCauses && e.To == ruleID {
			out = append(out, e.From)
		}
	}
	return out
}

// Depth 返回规则到最远上游的层数（没有上游 = 0，越小越靠根因）。
func (c *Catalog) Depth(ctx context.Context, ruleID string) int {
	c.refresh(ctx)
	c.mu.RLock()
	defer c.mu.RUnlock()
	if ruleID == "" {
		return 1 << 20
	}
	if _, ok := c.ruleMap[ruleID]; !ok {
		return 1 << 20
	}
	if d, ok := c.depth[ruleID]; ok {
		return d
	}
	return 0
}

// Suppressors 返回抑制 ruleID 的上游边（kind=suppresses, to=ruleID）。
func (c *Catalog) Suppressors(ctx context.Context, ruleID string) []alertengine.RuleEdge {
	c.refresh(ctx)
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []alertengine.RuleEdge
	for _, e := range c.edges {
		if e.Kind == alertengine.EdgeSuppresses && e.To == ruleID {
			out = append(out, e)
		}
	}
	return out
}

func (c *Catalog) Rule(ctx context.Context, ruleID string) (alertengine.Rule, bool) {
	c.refresh(ctx)
	c.mu.RLock()
	defer c.mu.RUnlock()
	r, ok := c.ruleMap[ruleID]
	return r, ok
}

func (c *Catalog) RuleByName(ctx context.Context, name string) (alertengine.Rule, bool) {
	c.refresh(ctx)
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, r := range c.rules {
		if r.Name == name {
			return r, true
		}
	}
	return alertengine.Rule{}, false
}

func (c *Catalog) Rules(ctx context.Context) []alertengine.Rule {
	c.refresh(ctx)
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]alertengine.Rule(nil), c.rules...)
}

// EngineRules 把快照转成告警引擎的规则与边（导出给 alertd 与测试）。
func (s Snapshot) EngineRules() ([]alertengine.Rule, []alertengine.RuleEdge) {
	return s.engine()
}
