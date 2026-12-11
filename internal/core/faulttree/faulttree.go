// Package faulttree 故障树：规则分诊 + 因果归因 + 按单求值。
//
// 对齐 portal 的判定逻辑，但保留 ops-hub 的组织模型（团队，不引入业务组/多棵树）：
//
//	分诊（Route）：规则名 → 类别 + 响应级别（page/ticket/evidence）
//	归因（CauseOf / Suppressors）：因果边与抑制边
//	求值（Evaluate）：拿到整单告警集合后按分支条件判定类别，指标条件必须验证
//
// 配置存 DB（fault_classes / fault_edges / fault_rule_map / fault_branches），
// 进程内存缓存 + 30s 轮询失效，页面改完半分钟内生效，不发版。
package faulttree

import (
	"context"
	"encoding/json"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Notify 响应级别：只决定**建不建单**，不再决定"叫不叫人"。
//
// 为什么没有 page（2026-09 拍板删除）：
// "谁能被叫"由 incident 严重度 + 升级策略决定（core_escalation_policy），
// 而不是由单条规则决定。保留一个"page"字段等于有两套叫人逻辑，
// 而它在建单层从来没实现过（只判断了 IsEvidence）。
//
//	ticket    建单；叫不叫人由实例严重度 + 升级策略决定
//	evidence  不建单，做证据（挂宿主单或落孤儿单）
//
// 严重度的事交给规则作者：需要"立刻叫人"的规则，把严重度配成 S1
// （S1 的升级时长默认 5 分钟），用一套机制表达。
type Notify string

const (
	NotifyTicket   Notify = "ticket"
	NotifyEvidence Notify = "evidence"
)

func (n Notify) Valid() bool {
	return n == NotifyTicket || n == NotifyEvidence
}

// IsEvidence 只有字面 evidence 为真。
// 空值与非法值都按 ticket 处理 —— 默认"建单"，漏配不会丢告警。
func (n Notify) IsEvidence() bool { return n == NotifyEvidence }

// FaultClass 一个故障类别（树节点）。
type FaultClass struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Layer string `json:"layer"` // infra 根因层 / app 症状层
	// Bidirectional 表示这个类别**既可当根因也可当症状**（US-504）。
	//
	// 为什么不能靠 layer 表达：layer 是"在树的哪一侧"的位置描述，而
	// "能不能两头都站"是另一件事。dependency（PG/Redis）就是典型 ——
	// PG 慢可能本身是根因（连接数打满），也可能是宿主磁盘满的后果。
	// 标 infra 则它在建单侧永远不降级；标 app 则它当根因时上游链断掉。
	// 所以单开一列，语义与 layer **正交**：layer 定位置，本字段定可变性。
	Bidirectional bool   `json:"bidirectional"`
	Action        string `json:"action"`
	// ⚠️ 这里**刻意没有** Notify 字段（US-604，2026-12-11 移除）。
	//
	// 表上有 fault_classes.notify 这一列，但它是**死配置**：判定只用
	// fault_rule_map.notify（见 Route），类别上的那份从来没有被任何判定读过。
	// 迁移 0039 已经给它加了 COMMENT 说明、并把值域收口成与规则表一致，
	// 但结构体仍在读写它 —— 于是 /fault-tree 把它当"可配项"下发，
	// 页面（历史版本）也能改它，而改完什么都不会发生。
	//
	// 移除的是**代码里的读写**，不是列本身：滚动发布期间删列会出现
	// "新代码读旧表 / 旧代码读新表"的窗口（0039 已说明这一点），
	// 列留在那里、只是不再有人当它是配置。这与 PRD 05 #17 里
	// 「要么赋予语义、要么移除」的取舍一致，选后者是因为赋予语义会造出
	// 第二套分诊判据（规则未显式配时用类别默认）—— 两套判据必然漂移。
	Description string `json:"description"`
	Position    int    `json:"position"`
}

// Edge 类别间关系。
//
//	causes     from 成立时 to 的告警降级为证据（仍然建单/挂到 from 的单）
//	suppresses from 成立时 to 的告警被抑制（不建单），必须带 equal 维度
type Edge struct {
	ID    string `json:"id"`
	From  string `json:"from"`
	To    string `json:"to"`
	Kind  string `json:"kind"` // causes | suppresses
	When  string `json:"when,omitempty"`
	Equal string `json:"equal,omitempty"` // 逗号分隔维度，如 node
	Note  string `json:"note"`
}

// Branch 类别分支（与门）。conditions 见 eval.go 的 BranchSpec。
type Branch struct {
	ID         string          `json:"id"`
	FaultClass string          `json:"fault_class"`
	Conditions json.RawMessage `json:"conditions"`
	Runbook    string          `json:"runbook"`
	Position   int             `json:"position"`
	Enabled    bool            `json:"enabled"`
}

// ruleMap 一条规则名 → 类别的匹配（glob 模式）+ 响应级别。
type ruleMap struct {
	Pattern string
	Class   string
	Notify  Notify
}

// Resolver 分类器：内存缓存 + 轮询失效。
type Resolver struct {
	pool     *pgxpool.Pool
	mu       sync.RWMutex
	classes  map[string]FaultClass // id → class
	edges    []Edge
	rules    []ruleMap // 按 pattern 长度降序，长模式优先匹配
	branches []Branch  // 按 position 升序
	loaded   time.Time
	ttl      time.Duration
}

const defaultTTL = 30 * time.Second

func NewResolver(pool *pgxpool.Pool) *Resolver {
	return &Resolver{pool: pool, ttl: defaultTTL}
}

// reload 从 DB 重载全部配置。
func (r *Resolver) reload(ctx context.Context) error {
	classes := map[string]FaultClass{}
	// 列清单里没有 notify：它是死配置（见 FaultClass 的注释）。
	// 不查它比查了不用好 —— 读回来放着，迟早有人以为它在起作用。
	rows, err := r.pool.Query(ctx, `
		SELECT id, name, layer, bidirectional, action, description, position
		FROM fault_classes ORDER BY position`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var c FaultClass
		if err := rows.Scan(&c.ID, &c.Name, &c.Layer, &c.Bidirectional, &c.Action, &c.Description, &c.Position); err != nil {
			rows.Close()
			return err
		}
		classes[c.ID] = c
	}
	rows.Close()

	var edges []Edge
	rows, err = r.pool.Query(ctx, `SELECT id, "from", "to", kind, equal, note FROM fault_edges`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var e Edge
		if err := rows.Scan(&e.ID, &e.From, &e.To, &e.Kind, &e.Equal, &e.Note); err != nil {
			rows.Close()
			return err
		}
		edges = append(edges, e)
	}
	rows.Close()

	var rules []ruleMap
	rows, err = r.pool.Query(ctx, `SELECT pattern, fault_class, notify FROM fault_rule_map`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var m ruleMap
		if err := rows.Scan(&m.Pattern, &m.Class, &m.Notify); err != nil {
			rows.Close()
			return err
		}
		if !m.Notify.Valid() {
			// 存量 'page' / 空值 / 笔误都落到 ticket：
			// 与改造前行为一致（page 本来也不叫人），且不会丢告警
			m.Notify = NotifyTicket
		}
		rules = append(rules, m)
	}
	rows.Close()

	// 长模式优先（"serving 单副本流量倾斜" 比 "serving*" 更具体）
	sort.Slice(rules, func(i, j int) bool { return len(rules[i].Pattern) > len(rules[j].Pattern) })

	var branches []Branch
	rows, err = r.pool.Query(ctx, `
		SELECT id, fault_class, conditions, runbook, position, enabled
		FROM fault_branches WHERE enabled ORDER BY position, id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var b Branch
		if err := rows.Scan(&b.ID, &b.FaultClass, &b.Conditions, &b.Runbook, &b.Position, &b.Enabled); err != nil {
			rows.Close()
			return err
		}
		branches = append(branches, b)
	}
	rows.Close()

	r.mu.Lock()
	r.classes, r.edges, r.rules, r.branches = classes, edges, rules, branches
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
	class, _, _ := r.Route(ctx, ruleName)
	return class
}

// Route 规则名 → 类别 + 响应级别 + 是否显式声明过。
//
// 「是否声明」要单独返回：落库时只记录显式声明过的级别，未声明留空，
// 以后回看历史才能分清「当时配的是 page」和「当时根本还没这一层」。
func (r *Resolver) Route(ctx context.Context, ruleName string) (string, Notify, bool) {
	if err := r.ensure(ctx); err != nil {
		return "", NotifyTicket, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, m := range r.rules {
		if ok, _ := path.Match(m.Pattern, ruleName); ok {
			return m.Class, m.Notify, true
		}
	}
	return "", NotifyTicket, false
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
//
// ⚠️ **不要用它当"这条告警是症状"的判据**。它是"在树的哪一侧"的位置判断，
// 而"这条告警现在该不该当症状"还要看双向标记与上游是否在响 —— 见 Bidirectional。
// 历史上（US-504 之前）建单侧写的是 `!IsRoot(class) → 降为证据`，
// 那个"取反"就是个错误的代理：它把「不在根因层」等同于「是症状」，
// 于是双向节点（dependency）只要标在 infra 层就永远不降级，
// 标在 app 层则它当根因时反倒被人当症状 —— 两头都不对。
func (r *Resolver) IsRoot(ctx context.Context, classID string) bool {
	c, ok := r.Class(ctx, classID)
	return ok && c.Layer == "infra"
}

// Bidirectional 判断一个类别是否「既可当根因也可当症状」（US-504）。
//
// 未知类别返回 false：把不认识的类别当成双向，会让它在任何 infra 告警在响时
// 都被降级 —— 而"不认识"的正确处理是保守（当根因，照常建单），
// 不是猜它能当症状。漏配不丢告警的原则在这里同样适用。
func (r *Resolver) Bidirectional(ctx context.Context, classID string) bool {
	c, ok := r.Class(ctx, classID)
	return ok && c.Bidirectional
}

// Causes 是 CauseOf 的别名，用来满足 incident.Tree 接口。
// 两个名字都存在是历史原因：CauseOf 的读法是"谁导致 to"，从 incident 侧看
// 更自然是 Causes(class) 返回上游。语义完全一样。
func (r *Resolver) Causes(ctx context.Context, class string) []string {
	return r.CauseOf(ctx, class)
}

// Depth 返回类别到最远上游的层数（没有上游 = 0，越小越靠根因）。
//
// 给 incident 引擎用：多候选时"更靠根因的当主"、根因迟到时决定要不要升级锚点，
// 都要比较两个类别谁更接近根因。环状配置（A→B→A）按已访问集合截断，
// 不会死循环 —— 配置写错时宁可层级算错，也不能让建单卡住。
func (r *Resolver) Depth(ctx context.Context, class string) int {
	if class == "" {
		return 1 << 20
	}
	if err := r.ensure(ctx); err != nil {
		return 1 << 20
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	seen := map[string]bool{}
	var depth func(string) int
	depth = func(c string) int {
		if seen[c] {
			return 0
		}
		seen[c] = true
		best := 0
		for _, e := range r.edges {
			if e.To != c || e.Kind != "causes" {
				continue
			}
			if d := 1 + depth(e.From); d > best {
				best = d
			}
		}
		return best
	}
	// 未知类别按最靠症状处理（层级最深），避免把不认识的类别当根因
	if _, ok := r.classes[class]; !ok {
		return 1 << 20
	}
	return depth(class)
}

// CauseOf 返回「哪些根因会导致 to 这个类别」（kind=causes 的边）。
func (r *Resolver) CauseOf(ctx context.Context, to string) []string {
	if err := r.ensure(ctx); err != nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var from []string
	for _, e := range r.edges {
		if e.To == to && e.Kind == "causes" {
			from = append(from, e.From)
		}
	}
	return from
}

// Suppressors 返回「哪些上游会抑制 to」（kind=suppresses 的边）。
// 调用方必须按 Equal 比对维度，空 Equal 不参与匹配（失败即不抑制）。
func (r *Resolver) Suppressors(ctx context.Context, to string) []Edge {
	if err := r.ensure(ctx); err != nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Edge
	for _, e := range r.edges {
		if e.To == to && e.Kind == "suppresses" {
			out = append(out, e)
		}
	}
	return out
}

// Snapshot 返回完整配置（给前端编辑器）。
type Snapshot struct {
	Classes  []FaultClass `json:"classes"`
	Edges    []Edge       `json:"edges"`
	Rules    []RuleEntry  `json:"rules"`
	Branches []Branch     `json:"branches"`
}

type RuleEntry struct {
	Pattern string `json:"pattern"`
	Class   string `json:"class"`
	Notify  string `json:"notify"`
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
		rules = append(rules, RuleEntry{Pattern: m.Pattern, Class: m.Class, Notify: string(m.Notify)})
	}
	return &Snapshot{Classes: classes, Edges: r.edges, Rules: rules, Branches: r.branches}, nil
}

// ---------- 写入（页面编辑） ----------

func (r *Resolver) UpsertClass(ctx context.Context, c FaultClass) error {
	// 不写 notify（死配置，见 FaultClass 的注释）：新类别会落到列的默认值
	// 'ticket'，既有行的 notify 保持原样、不被覆盖 —— 这正是我们要的，
	// 因为在它被移除之前，页面发上来的那个值本来也不参与任何判定。
	_, err := r.pool.Exec(ctx, `
		INSERT INTO fault_classes (id, name, layer, bidirectional, action, description, position)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (id) DO UPDATE SET name=$2, layer=$3, bidirectional=$4, action=$5, description=$6, position=$7`,
		c.ID, c.Name, c.Layer, c.Bidirectional, c.Action, c.Description, c.Position)
	if err == nil {
		r.loaded = time.Time{} // 失效缓存，下次访问重载
	}
	return err
}

func (r *Resolver) UpsertEdge(ctx context.Context, e Edge) error {
	if e.ID == "" {
		e.ID = e.From + "-" + e.To
	}
	if e.Kind == "" {
		e.Kind = "causes"
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO fault_edges (id, "from", "to", kind, equal, note)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT ("from","to") DO UPDATE
		SET kind=$4, equal=$5, note=$6`,
		e.ID, e.From, e.To, e.Kind, e.Equal, e.Note)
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

func (r *Resolver) UpsertRule(ctx context.Context, pattern, class string, notify Notify) error {
	if !notify.Valid() {
		notify = NotifyTicket
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO fault_rule_map (pattern, fault_class, notify) VALUES ($1,$2,$3)
		ON CONFLICT (pattern) DO UPDATE SET fault_class=$2, notify=$3`, pattern, class, string(notify))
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
