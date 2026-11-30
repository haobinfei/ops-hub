// Package faulttree 故障树（简化版）：故障分类 + 因果归因。
//
// 不搬 portal 的完整树引擎，只做两件事：
//   分类（Classify）：规则名 → 故障类别（node/k8s/dependency/service/traffic）
//   归因（RootCause）：因果边 from → to，from 成立时 to 的告警降级为 evidence
//
// 配置存 DB（fault_classes / fault_edges / fault_rule_map 三张表），
// 进程内存缓存 + 30s 轮询失效，页面改完半分钟内生效，不发版。
package faulttree

import (
	"context"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// FaultClass 一个故障类别（树节点）。
type FaultClass struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Layer       string `json:"layer"` // infra 根因层 / app 症状层
	Action      string `json:"action"`
	Notify      string `json:"notify"`
	Description string `json:"description"`
	Position    int    `json:"position"`
}

// Edge 因果边：From 成立时 To 的告警降级为证据。
type Edge struct {
	ID   string `json:"id"`
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
	Note string `json:"note"`
}

// ruleMap 一条规则名 → 类别的匹配（glob 模式）。
type ruleMap struct {
	Pattern string
	Class   string
}

// Resolver 分类器：内存缓存 + 轮询失效。
type Resolver struct {
	pool    *pgxpool.Pool
	mu      sync.RWMutex
	classes map[string]FaultClass // id → class
	edges   []Edge
	rules   []ruleMap // 按 pattern 长度降序，长模式优先匹配
	loaded  time.Time
	ttl     time.Duration
}

const defaultTTL = 30 * time.Second

func NewResolver(pool *pgxpool.Pool) *Resolver {
	return &Resolver{pool: pool, ttl: defaultTTL}
}

// reload 从 DB 重载三类配置。
func (r *Resolver) reload(ctx context.Context) error {
	classes := map[string]FaultClass{}
	rows, err := r.pool.Query(ctx, `
		SELECT id, name, layer, action, notify, description, position
		FROM fault_classes ORDER BY position`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var c FaultClass
		if err := rows.Scan(&c.ID, &c.Name, &c.Layer, &c.Action, &c.Notify, &c.Description, &c.Position); err != nil {
			rows.Close()
			return err
		}
		classes[c.ID] = c
	}
	rows.Close()

	var edges []Edge
	rows, err = r.pool.Query(ctx, `SELECT id, "from", "to", kind, note FROM fault_edges`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var e Edge
		if err := rows.Scan(&e.ID, &e.From, &e.To, &e.Kind, &e.Note); err != nil {
			rows.Close()
			return err
		}
		edges = append(edges, e)
	}
	rows.Close()

	var rules []ruleMap
	rows, err = r.pool.Query(ctx, `SELECT pattern, fault_class FROM fault_rule_map`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var m ruleMap
		if err := rows.Scan(&m.Pattern, &m.Class); err != nil {
			rows.Close()
			return err
		}
		rules = append(rules, m)
	}
	rows.Close()

	// 长模式优先（"serving 单副本流量倾斜" 比 "serving*" 更具体）
	sort.Slice(rules, func(i, j int) bool { return len(rules[i].Pattern) > len(rules[j].Pattern) })

	r.mu.Lock()
	r.classes, r.edges, r.rules = classes, edges, rules
	r.loaded = time.Now()
	r.mu.Unlock()
	return nil
}

func (r *Resolver) ensure(ctx context.Context) error {
	r.mu.RLock()
	fresh := !r.loaded.IsZero() && time.Since(r.loaded) < r.ttl
	r.mu.RUnlock()
	if fresh {
		return nil
	}
	return r.reload(ctx)
}

// Classify 规则名 → 故障类别。匹配不到返回空串。
func (r *Resolver) Classify(ctx context.Context, ruleName string) string {
	if err := r.ensure(ctx); err != nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, m := range r.rules {
		if ok, _ := path.Match(m.Pattern, ruleName); ok {
			return m.Class
		}
	}
	return ""
}

// Class 取类别详情。
func (r *Resolver) Class(ctx context.Context, id string) (FaultClass, bool) {
	if err := r.ensure(ctx); err != nil {
		return FaultClass{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.classes[id]
	return c, ok
}

// IsRoot 判断一个类别是否根因层（infra）。根因层的告警是 root。
func (r *Resolver) IsRoot(ctx context.Context, classID string) bool {
	c, ok := r.Class(ctx, classID)
	return ok && c.Layer == "infra"
}

// CauseOf 返回「哪些根因会导致 to 这个类别」（from → to 的边）。
// 用于归因：to 类别的告警在 from 成立时降为 evidence。
func (r *Resolver) CauseOf(ctx context.Context, to string) []string {
	if err := r.ensure(ctx); err != nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var from []string
	for _, e := range r.edges {
		if e.To == to {
			from = append(from, e.From)
		}
	}
	return from
}

// Snapshot 返回完整配置（给前端编辑器）。
type Snapshot struct {
	Classes []FaultClass `json:"classes"`
	Edges   []Edge       `json:"edges"`
	Rules   []RuleEntry  `json:"rules"`
}

type RuleEntry struct {
	Pattern string `json:"pattern"`
	Class   string `json:"class"`
}

func (r *Resolver) Snapshot(ctx context.Context) (*Snapshot, error) {
	if err := r.ensure(ctx); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	classes := make([]FaultClass, 0, len(r.classes))
	for _, c := range r.classes {
		classes = append(classes, c)
	}
	sort.Slice(classes, func(i, j int) bool { return classes[i].Position < classes[j].Position })
	rules := make([]RuleEntry, 0, len(r.rules))
	for _, m := range r.rules {
		rules = append(rules, RuleEntry{Pattern: m.Pattern, Class: m.Class})
	}
	return &Snapshot{Classes: classes, Edges: r.edges, Rules: rules}, nil
}

// ---------- 写入（页面编辑） ----------

func (r *Resolver) UpsertClass(ctx context.Context, c FaultClass) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO fault_classes (id, name, layer, action, notify, description, position)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (id) DO UPDATE SET name=$2, layer=$3, action=$4, notify=$5, description=$6, position=$7`,
		c.ID, c.Name, c.Layer, c.Action, c.Notify, c.Description, c.Position)
	if err == nil {
		r.loaded = time.Time{} // 失效缓存，下次访问重载
	}
	return err
}

func (r *Resolver) UpsertEdge(ctx context.Context, e Edge) error {
	if e.ID == "" {
		e.ID = e.From + "-" + e.To
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO fault_edges (id, "from", "to", kind, note)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT ("from","to") DO UPDATE SET note=$5`,
		e.ID, e.From, e.To, e.Kind, e.Note)
	if err == nil {
		r.loaded = time.Time{}
	}
	return err
}

func (r *Resolver) DeleteEdge(ctx context.Context, from, to string) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM fault_edges WHERE "from"=$1 AND "to"=$2`, from, to)
	if err == nil {
		r.loaded = time.Time{}
	}
	return err
}

func (r *Resolver) UpsertRule(ctx context.Context, pattern, class string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO fault_rule_map (pattern, fault_class) VALUES ($1,$2)
		ON CONFLICT (pattern) DO UPDATE SET fault_class=$2`, pattern, class)
	if err == nil {
		r.loaded = time.Time{}
	}
	return err
}

func (r *Resolver) DeleteRule(ctx context.Context, pattern string) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM fault_rule_map WHERE pattern=$1`, pattern)
	if err == nil {
		r.loaded = time.Time{}
	}
	return err
}

// TrimRuleName 把规则名去掉环境前缀（k8s-test / test 集群），
// 归约到「业务维度」再看分类。前缀不影响故障类型。
func TrimRuleName(name string) string {
	for _, p := range []string{"k8s-test ", "test 集群 "} {
		name = strings.TrimPrefix(name, p)
	}
	return name
}
