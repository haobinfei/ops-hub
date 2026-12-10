package incident

// 归并决策引擎（方案 B · M1 · US-101/102/103/104）。
//
// 这里只做「判断」，不碰数据库：给定一条新告警和一批未关闭的 incident，
// 回答并到哪一个、还是新建、还是平局留给人工。好处是可以用回放测试把
// 「两种到达顺序都收敛成 1 个实例」这条验收标准钉住，不依赖 PG。
//
// 三条硬规则（来自 PRD 02 §2.3 / §2.4）：
//   ① 维度不相容就不并（cluster 是硬边界；scope=global 的共享资源例外）
//   ② 多候选：维度重合多 → 层级更靠根因 → 症状起点更早；仍平局则不并
//   ③ 锚点只上移不回落：更靠根因的类别到了就升级，反过来不降级

import (
	"context"
	"sort"
	"strings"
	"time"
)

// Alert 是引擎需要的告警信息，与 core 的 AlertEvent 解耦。
type Alert struct {
	Class string            `json:"class"`         // 故障类别（故障树上的 class）
	Dims  map[string]string `json:"dims"`          // 已知维度：cluster / node / service / namespace
	Scope string            `json:"scope"`         // cluster:<name> 或 global（来自资源台账）
	Dep   string            `json:"dep,omitempty"` // scope=global 时：<kind>:<id>，如 rds:pg-prod-01
	At    time.Time         `json:"at"`
	Rule  string            `json:"rule,omitempty"`
	// Fingerprint 是告警指纹。只用于排斥表匹配（US-105 拆分后"别再并回来"）：
	// 判定发生在建单之前，那时还没有工单 id，指纹是唯一的两端共同标识。
	Fingerprint string `json:"fingerprint,omitempty"`
}

// Incident 是已存在的故障实例（引擎只读它需要的字段）。
type Incident struct {
	ID          string            `json:"id"`
	Class       string            `json:"fault_class"`
	AnchorLevel string            `json:"anchor_level"`
	Dims        map[string]string `json:"dims"`
	MergeKey    string            `json:"merge_key"`
	Scope       string            `json:"scope"`
	Status      string            `json:"status"`
	OpenedAt    time.Time         `json:"opened_at"`
	UpdatedAt   time.Time         `json:"updated_at"` // 最近一次并告警/锚点升级的时间，用来卡时间窗
}

// Tree 是引擎需要的故障树能力：谁能导致谁、谁更靠根因。
//
// 带 ctx 是因为实现方（faulttree.Resolver）会查库并缓存，不能假设是纯内存。
type Tree interface {
	// Causes 返回 class 的直接上游类别（causes 边 from → to 中的 from）。
	Causes(ctx context.Context, class string) []string
	// Depth 越小越靠根因（没有上游的类别 depth=0）。
	Depth(ctx context.Context, class string) int
}

// cand 是内部候选，排序与平局判断都用它。
type cand struct {
	inc     Incident
	overlap int
	edge    string
	level   string
}

// Decision 是一次归并判断的结果，也是要落库的审计内容（US-105）。
type Decision struct {
	Action     string `json:"action"` // merge | create | ambiguous
	IncidentID string `json:"incident_id,omitempty"`
	Reason     string `json:"reason"`
	Edge       string `json:"edge,omitempty"` // 依据的因果边，如 "db_conn → timeout"
	Candidates int    `json:"candidates"`
	AnchorUp   bool   `json:"anchor_up,omitempty"` // 是否把锚点上移了
	MergeKey   string `json:"merge_key"`
	Scope      string `json:"scope"`
	// LowConfidence 表示靠 namespace 这类弱维度兜底合并的，界面上要标出来
	LowConfidence bool `json:"low_confidence,omitempty"`
}

const (
	ActionMerge     = "merge"
	ActionCreate    = "create"
	ActionAmbiguous = "ambiguous"
	levelOrderDims  = "cluster,node,service,namespace"
	scopeGlobal     = "global"
)

// levels 是回退链的顺序：越靠前越强。
var levels = []string{"cluster", "node", "service", "namespace"}

// DefaultWindow 是「多久没动静的实例就不再吸收新告警」。
//
// 时间窗是防「巧合同时故障被并成一次」的第一道闸：两天前那张同类单不该
// 把今天的告警吞进去。PRD 02 把具体时长列为待确认项，先给一个保守值，
// 通过 Engine.Window 可调。
const DefaultWindow = 2 * time.Hour

// Engine 是有状态的（tree + 时间窗 + 证据门 + 排斥门），并发安全：字段只读。
type Engine struct {
	tree   Tree
	Window time.Duration
	// gate 判断"共享资源是否真的服务了某个 app"。nil 时不做证据校验
	// （等价于改造前行为）—— 这是有意的：没有依赖表不该让合并完全停摆。
	gate *Gate
	// repel 判断"这条告警被人工明令不许并进某个实例吗"（US-105 拆分）。
	// nil 时不做排斥判定 —— 同样是有意的回退路径。
	repel *Repel
}

func NewEngine(tree Tree) *Engine { return &Engine{tree: tree, Window: DefaultWindow} }

// WithGate 注入依赖证据门。
func (e *Engine) WithGate(g *Gate) *Engine {
	e.gate = g
	return e
}

// WithRepel 注入排斥表（拆分后"别再并回这个实例"）。
func (e *Engine) WithRepel(r *Repel) *Engine {
	e.repel = r
	return e
}

// MergeKey 计算一个 incident / 告警的合并键。
//
// 集群外共享资源优先：scope=global 时用 dep:<kind>:<id>，故意不带 class ——
// 同一个 DB 的连接打满和它引发的超时属于同一次故障，键必须能撞上。
func (e *Engine) MergeKey(a Alert) string {
	if a.Scope == scopeGlobal && a.Dep != "" {
		return "dep:" + a.Dep
	}
	for _, lv := range levels {
		if v := a.Dims[lv]; v != "" {
			return lv + ":" + v + "|" + a.Class
		}
	}
	return ""
}

// Decide 对一条告警做归并判断。openIncidents 调用方应只传未关闭的实例。
func (e *Engine) Decide(ctx context.Context, in Alert, openIncidents []Incident) Decision {
	d := Decision{MergeKey: e.MergeKey(in), Scope: in.Scope}

	var cands []cand

	for _, inc := range openIncidents {
		if inc.Status != "" && inc.Status != "open" {
			continue
		}
		// 时间窗：太久没活动的实例不再吸收 —— 否则「同类」会把不同时间的事串起来
		last := inc.UpdatedAt
		if last.IsZero() {
			last = inc.OpenedAt
		}
		if !last.IsZero() && in.At.Sub(last) > e.window() {
			continue
		}
		overlap, level := dimOverlap(in, inc)
		edge, related, crossScope := e.related(ctx, in, inc)
		if !related {
			continue
		}
		if !compatible(in, inc) {
			continue
		}
		// 证据门：共享资源告警必须"确实服务了"对方，才允许关联。
		// 这一条挡的是"两个不相干业务同时报警被并成一张"。
		if !e.depAllowed(ctx, in, inc) {
			continue
		}
		// 排斥门：人明确拆过"这条告警不属于这个实例"（US-105）。
		// 放在证据门之后：证据门是物理事实、排斥是人给的指令，
		// 事实先过一遍能省掉绝大多数查库（只有真的可能并的才去查排斥）。
		//
		// 淘汰而不是"并入后再撤销"：后者会先写 incident_id 再改回来，
		// 中间那段时间页面上是错的（而且 alert_count 已经 +1 过了）。
		if e.repelBlocked(ctx, in, inc) {
			continue
		}
		// 维度完全不重合、又不是跨 scope 的共享资源 → 不并（宁可多开一个实例）
		if overlap == 0 && !crossScope {
			continue
		}
		cands = append(cands, cand{inc: inc, overlap: overlap, edge: edge, level: level})
	}

	d.Candidates = len(cands)
	switch len(cands) {
	case 0:
		d.Action = ActionCreate
		d.Reason = "没有维度相容且存在因果关系的活实例，新建"
		return d
	case 1:
		d.Action = ActionMerge
		d.IncidentID = cands[0].inc.ID
		d.Edge = cands[0].edge
		d.Reason = mergeReason(cands[0].inc, cands[0].level)
		d.LowConfidence = cands[0].level == "namespace"
		d.AnchorUp = e.moreRoot(ctx, in.Class, cands[0].inc.Class)
		return d
	}

	// 只有一个候选时也必须小心：共享资源告警（dep 键、没有集群维度）能和
	// 任何集群的实例"因果相关"但与它们零维度交集。这种情况按"症状起点更早"
	// 去挑一个，等于用时间先后猜，正是误并的来源 —— 交给人工。
	if allZeroOverlap(cands) {
		d.Action = ActionAmbiguous
		d.Reason = "共享资源告警与多个实例无维度交集，无法判断受哪个影响，留人工"
		return d
	}

	// 多候选排序：重合维度多 → 层级更靠根因 → 症状起点更早（US-102）
	rank := func(c cand) rankKey {
		return rankKey{overlap: -c.overlap, depth: e.depth(ctx, c.inc.Class), opened: c.inc.OpenedAt}
	}
	sort.SliceStable(cands, func(i, j int) bool { return less(rank(cands[i]), rank(cands[j])) })
	best := cands[0]
	if tie(rank(cands[0]), rank(cands[1])) {
		// 平局不猜：留人工。并错单比不并难发现得多（PRD 03 §2.2）。
		d.Action = ActionAmbiguous
		d.Reason = "多个实例并列最优，不自动合并，留人工消歧"
		return d
	}
	d.Action = ActionMerge
	d.IncidentID = best.inc.ID
	d.Edge = best.edge
	d.Reason = mergeReason(best.inc, best.level)
	d.LowConfidence = best.level == "namespace"
	d.AnchorUp = e.moreRoot(ctx, in.Class, best.inc.Class)
	return d
}

// depAllowed 用证据门校验"共享资源告警与该实例是否真的相关"。
//
// 只在涉及共享资源（dep 键）时校验：
//   - 告警本身是 dep 类（DB 打满）→ 校验 dep 是否服务了实例对应的 service
//   - 实例是 dep 类（根因先到）→ 校验 dep 是否服务了告警的 service
//
// 拿不到证据（gate 为 nil 或查不到表）时放行 —— 降级而不是停摆。
func (e *Engine) depAllowed(ctx context.Context, in Alert, inc Incident) bool {
	if e.gate == nil {
		return true
	}
	if dep, _, ok := depOfAlert(in); ok {
		return e.gate.Allow(ctx, dep, inc.Dims["service"])
	}
	if dep, _, ok := depOfMergeKey(inc.MergeKey); ok {
		return e.gate.Allow(ctx, dep, in.Dims["service"])
	}
	return true
}

// repelBlocked 判断"这条告警被人工明令不许并进这个实例"（US-105 拆分）。
//
// 只挡**当前**这条候选：被排斥的是 (指纹, 实例) 这一对，
// 别的实例照常参与。理由见 repel.go 文件头 —— 过度排斥会让同一个
// 故障反复建单，那是另一种降噪失效。
func (e *Engine) repelBlocked(ctx context.Context, in Alert, inc Incident) bool {
	if e.repel == nil {
		return false
	}
	return e.repel.Blocked(ctx, in.Fingerprint, inc.ID)
}

// depOfAlert 从告警里取依赖标识（scope=global 时才有）。
func depOfAlert(a Alert) (dep, label string, ok bool) {
	if a.Scope != scopeGlobal || a.Dep == "" {
		return "", "", false
	}
	kind, id := SplitDep(a.Dep)
	if kind == "" {
		return "", "", false
	}
	return a.Dep, kind + ":" + id, true
}

// depOfMergeKey 从合并键里取依赖标识（dep:<kind>:<id>）。
func depOfMergeKey(key string) (dep, label string, ok bool) {
	if !strings.HasPrefix(key, "dep:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(key, "dep:")
	kind, id := SplitDep(rest)
	if kind == "" {
		return "", "", false
	}
	return rest, kind + ":" + id, true
}

// related 判断这条告警与实例之间有没有因果通路，返回依据边。
//
// 三个方向都算"同一次故障"：
//   - 同类续报
//   - 告警是实例锚点的下游（症状后到）
//   - 告警是实例锚点的上游（根因迟到）—— 这时还要升级锚点
func (e *Engine) related(ctx context.Context, in Alert, inc Incident) (edge string, ok, crossScope bool) {
	crossScope = in.Scope == scopeGlobal || inc.Scope == scopeGlobal
	if in.Class == inc.Class {
		return "", true, crossScope
	}
	// 症状后到：in 的上游链里有 inc.Class
	if up := e.upstreamChain(ctx, in.Class); contains(up, inc.Class) {
		return inc.Class + " → " + in.Class, true, crossScope
	}
	// 根因迟到：inc 的上游链里有 in.Class
	if up := e.upstreamChain(ctx, inc.Class); contains(up, in.Class) {
		return in.Class + " → " + inc.Class, true, crossScope
	}
	return "", false, crossScope
}

// moreRoot 判断 a 是否比 b 更靠根因（depth 更小），用于锚点升级。
func (e *Engine) moreRoot(ctx context.Context, a, b string) bool {
	if a == "" || b == "" || a == b {
		return false
	}
	return e.depth(ctx, a) < e.depth(ctx, b)
}

func (e *Engine) depth(ctx context.Context, class string) int {
	if e.tree == nil || class == "" {
		return 1 << 20
	}
	return e.tree.Depth(ctx, class)
}

// upstreamChain 返回 class 的所有上游（含间接），用于因果通路判断。
func (e *Engine) upstreamChain(ctx context.Context, class string) []string {
	if e.tree == nil || class == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	var walk func(string)
	walk = func(c string) {
		for _, up := range e.tree.Causes(ctx, c) {
			if up == "" || seen[up] {
				continue
			}
			seen[up] = true
			out = append(out, up)
			walk(up)
		}
	}
	walk(class)
	return out
}

// dimOverlap 返回两边都非空且相等的维度个数，以及命中的最强维度级别。
func dimOverlap(a Alert, inc Incident) (int, string) {
	n := 0
	level := ""
	for _, lv := range levels {
		av, iv := a.Dims[lv], inc.Dims[lv]
		if av == "" || iv == "" {
			continue
		}
		if av != iv {
			// 同一个维度值不同 → 由 compatible 拦掉
			continue
		}
		n++
		if level == "" {
			level = lv
		}
	}
	return n, level
}

// compatible 检查硬边界：cluster / node / service 两边都有值时不允许冲突。
//
// scope=global 的共享资源天然没有 cluster —— 这不是"缺维度"，是跨集群，
// 由 related+crossScope 放行（见 PRD 02 §2.2）。
func compatible(a Alert, inc Incident) bool {
	for _, lv := range []string{"cluster", "node", "service"} {
		av, iv := a.Dims[lv], inc.Dims[lv]
		if av != "" && iv != "" && av != iv {
			return false
		}
	}
	return true
}

func (e *Engine) window() time.Duration {
	if e.Window <= 0 {
		return DefaultWindow
	}
	return e.Window
}

// allZeroOverlap：所有候选与告警都没有共享维度 —— 说明唯一的关联只有"因果边"，
// 没有位置证据。一个候选还好（只能是它），多个就是猜。
func allZeroOverlap(cands []cand) bool {
	if len(cands) < 2 {
		return false
	}
	for _, c := range cands {
		if c.overlap > 0 {
			return false
		}
	}
	return true
}

func mergeReason(inc Incident, level string) string {
	if level == "" {
		return "同类续报，并入实例"
	}
	return "按 " + level + " 维度命中实例（锚点 " + inc.Class + "）"
}

func contains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

type rankKey struct {
	overlap int
	depth   int
	opened  time.Time
}

func less(a, b rankKey) bool {
	if a.overlap != b.overlap {
		return a.overlap < b.overlap
	}
	if a.depth != b.depth {
		return a.depth < b.depth
	}
	return a.opened.Before(b.opened)
}

func tie(a, b rankKey) bool {
	return a.overlap == b.overlap && a.depth == b.depth && a.opened.Equal(b.opened)
}
