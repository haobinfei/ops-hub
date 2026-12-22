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
	RuleID string            `json:"rule_id"`       // 规则 id（规则中心不可变身份）
	Dims   map[string]string `json:"dims"`          // 已知维度：cluster / node / service / namespace
	Scope  string            `json:"scope"`         // cluster:<name> 或 global（来自资源台账）
	Dep    string            `json:"dep,omitempty"` // scope=global 时：<kind>:<id>，如 rds:pg-prod-01
	At     time.Time         `json:"at"`
	Rule   string            `json:"rule,omitempty"`
	// Fingerprint 是告警指纹。只用于排斥表匹配（US-105 拆分后"别再并回来"）：
	// 判定发生在建单之前，那时还没有工单 id，指纹是唯一的两端共同标识。
	Fingerprint string `json:"fingerprint,omitempty"`
	// Event 表示这是**事件型**告警（点事件：重启 / OOM / CrashLoop / 探针失败）。
	//
	// US-503 的全部依据：点事件没有持续状态，"两次算不算同一次故障"只能靠
	// 时间窗回答，而点事件该用更短的窗（EventWindow）—— 用状态型的 2 小时窗
	// 会把上午一次抖动与下午一次真故障聚成同一个实例。
	//
	// 由调用方（ticket 包）按规则名判定后填入，引擎不认识规则名：
	// 判据在 alertkind.IsEventRule 一处实现，引擎只消费结论。
	Event bool `json:"event,omitempty"`
}

// Incident 是已存在的故障实例（引擎只读它需要的字段）。
type Incident struct {
	ID          string            `json:"id"`
	RuleID      string            `json:"rule_id"`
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
// 带 ctx 是因为实现方（rules.Catalog）会查库并缓存，不能假设是纯内存。
type Tree interface {
	// Causes 返回规则 ruleID 的直接上游规则（causes 边 from → to 中的 from）。
	Causes(ctx context.Context, ruleID string) []string
	// Depth 越小越靠根因（没有上游的规则 depth=0）。
	Depth(ctx context.Context, ruleID string) int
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
	// AnchorFrom / AnchorTo 是锚点升级的"从哪到哪"（类别）。
	//
	// 必须显式记下来：merge_decision 只存最后一次判定，被后续并入覆盖掉；
	// 而 US-304 要求"锚点升级时通知新老双方"，通知里得说清"由 X 升为 Y"。
	// 事后从 merge_decision 反推是做不到的（那时已经被覆盖了）。
	//
	// ⚠️ 类别 id 是英文（如 db_conn），给用户看的文案由 core 层
	// 规则中文名由 core 层解析 —— 引擎不认识 UI 文案。
	AnchorFrom string `json:"anchor_from,omitempty"`
	AnchorTo   string `json:"anchor_to,omitempty"`
	MergeKey   string `json:"merge_key"`
	Scope      string `json:"scope"`
	// LowConfidence 表示靠 namespace 这类弱维度兜底合并的，界面上要标出来
	LowConfidence bool `json:"low_confidence,omitempty"`

	// LinkChildren / LinkParents 是本次要落的父子关系（PRD 05 §#2）。
	//
	// 为什么要放在 Decision 里而不是在 Store 里现查：
	// 父子判定的依据（时间窗 / 因果通路 / 维度相容 / 证据门）与合并判定
	// **完全是同一套**，各写一遍必然漂移。判定在这里一次算完，
	// Store 只负责把结果写进 core_incident_links。
	//
	//   LinkChildren：本次落库的实例是**父**，这些 id 是它的子（共享资源首次出现）
	//   LinkParents：本次落库的实例是**子**，这些 id 是它的父（业务实例遇到已存在的资源实例）
	//
	// 两者都由同一个 linkable 谓词决定，不会出现"父方向认、子方向不认"。
	//
	// 引擎**不回填自己那一侧的 id**：create 时尚未 INSERT，没有 id 可言。
	// Store 落库后拿到自己 id 再拼关系 —— 这样引擎保持纯函数、可回放测试。
	LinkChildren []string `json:"link_children,omitempty"`
	LinkParents  []string `json:"link_parents,omitempty"`
}

const (
	ActionMerge     = "merge"
	ActionCreate    = "create"
	ActionAmbiguous = "ambiguous"
	scopeGlobal     = "global"
	// roleAffected 是 core_incident_links.role 目前唯一合法值（迁移 0051 的 CHECK）。
	//
	// 只一层、禁止成图：父记"影响了谁"，不记"谁导致了谁"。写成 causes 会让
	// 这张表慢慢长成一棵树，而"禁止成图"正是 0038 定这张表时就写下的约束。
	roleAffected = "affected"
)

// levels 是回退链的顺序：越靠前越强。
var levels = []string{"cluster", "node", "service", "namespace"}

// weakestLevel 是回退链里最弱的一级，靠它兜底合并的实例要标「低置信」。
//
// 抽成常量而不是在判定处写两遍字面量：`cands[0].level == weakestLevel` 这样的
// 比较在文件里有两处（单候选与多候选各一处），任一处拼错都是**静默**的 ——
// 表现是某个实例没被标成低置信，而页面上"没标"与"这次确实是强维度合并"
// 完全同形。命名之后，拼错会变成编译错误。
const weakestLevel = "namespace"

// DimensionChain 返回合并回退链（从强到弱）—— 给配置页做**只读**展示。
//
// 这是链条的权威来源：MergeKey / dimOverlap / anchorLevel 三处都遍历它。
// 返回副本，调用方拿不到内部 slice。
//
// 为什么只读而不是可配：这三处都在合并判定的热路径上，链条的顺序变化会
// 直接改变"哪条告警并进哪个实例"的结果，而现有测试（回放/纯函数）全部
// 按这个顺序写死。运行期改它等于绕过测试覆盖 —— 与抖动冷却期、重启分档
// 阈值同一处理方式（PRD 05 §三：写死在代码里，改它走 PR）。
func DimensionChain() []string {
	return append([]string(nil), levels...)
}

// DimensionNote 返回某一级维度的人话说明（给配置页展示）。
//
// 说明跟着链条一起住在同一个包，而不是让接口层写一份 map：
// 那样接口层的 key 集合就是 levels 的第二份抄写 —— 链条加了新一级，
// 页面上会漏掉它的说明；链条删了一级，接口还留着一个永远不会被显示的 key。
// 两个方向都不报错，只是"说明少了一条"或"多了一条没人看"。
func DimensionNote(level string) string {
	switch level {
	case "cluster":
		return "硬边界：跨集群绝不合并"
	case "node":
		return "根因层主键：同一台机器上的故障"
	case "service":
		return "症状层主键：同一个服务出问题"
	case "namespace":
		return "弱兜底：按命名空间兜底合并的会标「低置信」"
	}
	return ""
}

// DimensionNotes 按链条顺序返回「级别 → 说明」，供页面直接渲染。
func DimensionNotes() map[string]string {
	out := make(map[string]string, len(levels))
	for _, lv := range levels {
		out[lv] = DimensionNote(lv)
	}
	return out
}

// WeakestDimension 返回回退链里最弱的一级。配置页据此标注哪一级是弱兜底。
func WeakestDimension() string { return weakestLevel }

// DefaultWindow 是「多久没动静的实例就不再吸收新告警」（**状态型**告警用）。
//
// 时间窗是防「巧合同时故障被并成一次」的第一道闸：两天前那张同类单不该
// 把今天的告警吞进去。PRD 02 把具体时长列为待确认项，先给一个保守值，
// 通过 Engine.Window 可调。
const DefaultWindow = 2 * time.Hour

// DefaultEventWindow 是**事件型**告警的时间窗回退值（US-503）。
//
// 为什么事件型要单独一个更短的窗：点事件（重启 / OOM / 探针失败）没有持续
// 状态，靠"两次之间隔多久"聚合。2 小时窗对状态型是对的（故障确实可能持续
// 那么久），对点事件就太宽 —— 上午一次抖动与下午一次真故障会被聚成同一个
// 实例，而页面上看不出这是两次独立的事。
//
// ⚠️ 这个值**必须与 alertkind.EventWindow 一致**，真正的来源是那里
// （窗口只能有一处定义）。这里给的是"调用方没注入时的回退值"，不是第二套
// 口径：产线在 core 的组合根（server.go）把 alertkind.EventWindow 注进来，
// 所以线上跑的一定是同一个数。若哪天两边不一致，回退值只在单测里生效。
//
// 之所以不 import alertkind 直接引用：incident 包对 alertkind **零依赖**
// 是既有设计（它要能脱离故障树单独测、能回放），Tree 接口就是这个边界的产物。
// 为了一个常量破坏它，会把"合并策略"和"故障树数据结构"焊在一起。
const DefaultEventWindow = 20 * time.Minute

// Engine 是有状态的（tree + 时间窗 + 证据门 + 排斥门），并发安全：字段只读。
type Engine struct {
	tree Tree
	// Window 是状态型告警的时间窗。
	Window time.Duration
	// EventWindow 是事件型告警（Alert.Event=true）的时间窗，通常调小。
	// <=0 时回退 DefaultEventWindow。
	EventWindow time.Duration
	// gate 判断"共享资源是否真的服务了某个 app"。nil 时不做证据校验
	// （等价于改造前行为）—— 这是有意的：没有依赖表不该让合并完全停摆。
	gate *Gate
	// repel 判断"这条告警被人工明令不许并进某个实例吗"（US-105 拆分）。
	// nil 时不做排斥判定 —— 同样是有意的回退路径。
	repel *Repel
}

func NewEngine(tree Tree) *Engine {
	return &Engine{tree: tree, Window: DefaultWindow, EventWindow: DefaultEventWindow}
}

// WithEventWindow 注入事件型告警的时间窗（产线传 alertkind.EventWindow）。
//
// 用注入而不是让 incident 自己写一个 20 分钟：窗口是"唯一常量"那条纪律的
// 直接产物，两处各写一个 20 分钟同样是第二定义（改一处漏一处就漂移）。
func (e *Engine) WithEventWindow(d time.Duration) *Engine {
	e.EventWindow = d
	return e
}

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
func (e *Engine) MergeKey(a Alert) string { return mergeKeyOf(a) }

// MergeKeyOf 是 MergeKey 的包级形态：不依赖 Engine 实例，给"手里只有
// 告警标签、需要按建单口径重算一张工单的合并键"的调用方用（人工并回的
// 同键校验，见 core.PlanMergeBackTo）。两份实现会漂移，所以只留这里一份。
func MergeKeyOf(a Alert) string { return mergeKeyOf(a) }

func mergeKeyOf(a Alert) string {
	if a.Scope == scopeGlobal && a.Dep != "" {
		return "dep:" + a.Dep
	}
	for _, lv := range levels {
		if v := a.Dims[lv]; v != "" {
			return lv + ":" + v + "|" + a.RuleID
		}
	}
	return ""
}

// Decide 对一条告警做归并判断。openIncidents 调用方应只传未关闭的实例。
//
// 分两条路（PRD 05 §#2 拍板：统一父/子模型）：
//
//	A. 共享资源告警（scope=global）→ decideSharedDep：永远归到**资源实例**（父），
//	   并把相关业务实例记成它的子。**不并入业务实例、不抬业务实例的锚点。**
//	B. 其余告警 → decideInner：照旧在业务实例里找宿主；若命中的实例是
//	   共享资源实例（父），则把本条挂成父子关系而不是并进去。
//
// 为什么 A 要独立成一条路：共享资源告警没有 cluster 维度，与业务实例零维度
// 交集，两者之间只有"因果边"这一个依据。改造前单候选时并入业务实例并升锚点
// （US-103 的 dep 分支），多候选时判 ambiguous 留人工 —— 而 PRD 05 #2 点名的
// "10 app 依赖 1 DB" 恰恰就是多候选，于是那次故障**没有实例承载**，
// 运维看到 10 个孤立实例 + 1 张无归属的 DB 单，看不出是同一件事。
func (e *Engine) Decide(ctx context.Context, in Alert, openIncidents []Incident) Decision {
	if in.Scope == scopeGlobal {
		return e.decideSharedDep(ctx, in, openIncidents)
	}
	return e.decideInner(ctx, in, openIncidents)
}

// decideSharedDep 处理集群外共享资源告警（DB / Redis / MQ）。
//
// 三条动作，没有 ambiguous：
//   - 已有同 dep 的活实例（父）→ 并入它（续报）
//   - 没有 → 新建资源实例，并把当前受它影响的活实例记成子
//
// 为什么不判 ambiguous：父实例的身份是 dep 键，它**不依赖**"影响了哪个业务"
// 才能确定。改造前判 ambiguous 是因为要点名"并进哪一个业务实例"——
// 而那是错的问法：DB 打满不是某个业务的故障，它是这些业务共同的根因。
func (e *Engine) decideSharedDep(ctx context.Context, in Alert, openIncidents []Incident) Decision {
	d := Decision{MergeKey: e.MergeKey(in), Scope: in.Scope}

	// ① 同一个 dep 的活资源实例 → 续报并入（父自己不会既是父又是子）
	for _, inc := range openIncidents {
		if inc.Status != "" && inc.Status != "open" {
			continue
		}
		if inc.MergeKey != d.MergeKey || inc.MergeKey == "" {
			continue
		}
		d.Action = ActionMerge
		d.IncidentID = inc.ID
		d.Reason = "同一共享资源的续报，并入资源实例（父）"
		return d
	}

	// ② 新建资源实例，并认领当前受影响的业务实例作为子。
	d.Action = ActionCreate
	d.Reason = "共享资源故障先建资源实例（父），并把相关业务实例记为受影响"
	d.LinkChildren = e.pickChildren(ctx, in, openIncidents)
	if len(d.LinkChildren) > 0 {
		d.Reason = "共享资源故障：新建资源实例（父）" +
			"，关联 " + itoa(len(d.LinkChildren)) + " 个症状实例为受影响（子）"
	}
	return d
}

// decideInner 处理集群内告警（原有路径），额外做一件事：
// **不把共享资源实例（父）当宿主**，而是与它建立父子关系。
//
// 改造前 dep 实例会和业务实例竞争同一个宿主位（related 只看因果边），
// 于是"同一时刻到底是 DB 并进业务、还是业务并进 DB"取决于谁先到 ——
// 两种到达顺序收敛结果不同，而 PRD 的验收标准恰恰是"任意顺序都收敛成 1 张单"。
func (e *Engine) decideInner(ctx context.Context, in Alert, openIncidents []Incident) Decision {
	d := Decision{MergeKey: e.MergeKey(in), Scope: in.Scope}

	var cands []cand
	// parents 是"命中但属于共享资源实例"的候选：不能当宿主，只能当父。
	var parents []string

	for _, inc := range openIncidents {
		if inc.Status != "" && inc.Status != "open" {
			continue
		}
		hit, ok := e.linkable(ctx, in, inc)
		if !ok {
			continue
		}
		// 共享资源实例不能当宿主：它承的是"根因"，本条是它的症状。
		// 单独收集，作为 linkParents 落库 —— 不是丢弃。
		if isResourceIncident(inc) {
			parents = append(parents, inc.ID)
			continue
		}
		// 维度完全不重合、又不是跨 scope 的共享资源 → 不并（宁可多开一个实例）
		if hit.overlap == 0 && !hit.crossScope {
			continue
		}
		cands = append(cands, cand{inc: inc, overlap: hit.overlap, edge: hit.edge, level: hit.level})
	}

	d.Candidates = len(cands)
	d.LinkParents = parents
	switch len(cands) {
	case 0:
		d.Action = ActionCreate
		d.Reason = "没有维度相容且存在因果关系的活实例，新建"
		if len(parents) > 0 {
			d.Reason = "没有可并入的业务实例，新建；同时记下 " + itoa(len(parents)) +
				" 个共享资源实例为父（本条是它的症状）"
		}
		return d
	case 1:
		d.Action = ActionMerge
		d.IncidentID = cands[0].inc.ID
		d.Edge = cands[0].edge
		d.Reason = mergeReason(cands[0].inc, cands[0].level)
		d.LowConfidence = cands[0].level == weakestLevel
		e.anchorUp(ctx, &d, in.RuleID, cands[0].inc.RuleID)
		return d
	}

	// 多候选排序：重合维度多 → 层级更靠根因 → 症状起点更早（US-102）
	rank := func(c cand) rankKey {
		return rankKey{overlap: -c.overlap, depth: e.depth(ctx, c.inc.RuleID), opened: c.inc.OpenedAt}
	}
	sort.SliceStable(cands, func(i, j int) bool { return less(rank(cands[i]), rank(cands[j])) })
	best := cands[0]
	if tie(rank(cands[0]), rank(cands[1])) {
		// 平局不猜：**新建一组**，而不是"留人工什么都不落"（ADR 0002 Q2）。
		//
		// 改造前判 ActionAmbiguous，调用方只记一条 Warn 就 return 空 id ——
		// 实例不落库、工单 incident_id 为空，事后谁也查不到那次故障去了哪。
		// 分组是可重算的标注，新建一组的代价只是页面上多一个组，
		// 而"丢掉这次故障"是不可恢复的。平局原因仍记进 merge_decision 供审计。
		d.Action = ActionCreate
		d.Reason = "多个实例并列最优，不自动并入；新建一组（平局保守拆分）"
		return d
	}
	d.Action = ActionMerge
	d.IncidentID = best.inc.ID
	d.Edge = best.edge
	d.Reason = mergeReason(best.inc, best.level)
	d.LowConfidence = best.level == weakestLevel
	e.anchorUp(ctx, &d, in.RuleID, best.inc.RuleID)
	return d
}

// anchorUp 判断并记录锚点升级（US-103 / US-304）。
//
// 收成一个函数是因为两处候选分支（单候选 / 多候选选出的 best）**判据完全一样**，
// 各写一遍的话，"记下了 from/to"这件事迟早只在其中一处发生 —— 而 US-304
// 的通知正是靠它拼"由 X 升为 Y"的，漏一处就会变成一条说不出升级内容的通知。
//
// 只上移不回落（US-104）：moreRoot 为假时不改任何东西。
func (e *Engine) anchorUp(ctx context.Context, d *Decision, newRule, oldRule string) {
	if !e.moreRoot(ctx, newRule, oldRule) {
		return
	}
	d.AnchorUp = true
	d.AnchorFrom = oldRule
	d.AnchorTo = newRule
}

// linkHit 是一次"关联成立"的细节，给宿主排序用。
type linkHit struct {
	overlap    int
	level      string
	edge       string
	crossScope bool
}

// linkable 判断"这条告警与这个实例之间是否成立一条关联"。
//
// **父子两个方向共用它**：父方向（共享资源告警 → 认领症状实例）与
// 子方向（症状告警 → 找自己的根因实例）如果各写一遍判据，迟早出现
// "父方向认、子方向不认"—— 表现是一条单向的关系，页面上一个方向有父、
// 另一个方向没有子，而两段代码单看都对（这是本项目最熟悉的一类缺陷）。
//
// 它只回答"能不能关联"；"关联之后是并进去还是挂父子"由调用方决定。
func (e *Engine) linkable(ctx context.Context, in Alert, inc Incident) (linkHit, bool) {
	// 时间窗：太久没活动的实例不再吸收 —— 否则「同类」会把不同时间的事串起来。
	//
	// US-503：窗口按**传入告警的类型**取。事件型（重启/OOM/探针失败）用事件窗
	// （默认 20 分钟），状态型用 2 小时 —— 用 2 小时聚合点事件，会把上午一次
	// 抖动与下午一次真故障聚成同一个实例，而页面上看不出这是两次独立的事。
	//
	// 取的是 in.At 与实例最近活动时刻的差，所以是一个**滑动窗**：不停有事件进来
	// 的实例会一直吸收，隔了超过一个窗口没动静才断开（PRD 05 §六.4 的"滑动窗"）。
	last := inc.UpdatedAt
	if last.IsZero() {
		last = inc.OpenedAt
	}
	if !last.IsZero() && in.At.Sub(last) > e.windowFor(in) {
		return linkHit{}, false
	}
	edge, related, crossScope := e.related(ctx, in, inc)
	if !related {
		return linkHit{}, false
	}
	if !compatible(in, inc) {
		return linkHit{}, false
	}
	// 证据门：共享资源告警必须"确实服务了"对方，才允许关联。
	// 这一条挡的是"两个不相干业务同时报警被并成一张"。
	if !e.depAllowed(ctx, in, inc) {
		return linkHit{}, false
	}
	// 排斥门：人明确拆过"这条告警不属于这个实例"（US-105）。
	// 放在证据门之后：证据门是物理事实、排斥是人给的指令，
	// 事实先过一遍能省掉绝大多数查库（只有真的可能并的才去查排斥）。
	//
	// 淘汰而不是"并入后再撤销"：后者会先写 incident_id 再改回来，
	// 中间那段时间页面上是错的（而且 alert_count 已经 +1 过了）。
	if e.repelBlocked(ctx, in, inc) {
		return linkHit{}, false
	}
	overlap, level := dimOverlap(in, inc)
	return linkHit{overlap: overlap, level: level, edge: edge, crossScope: crossScope}, true
}

// pickChildren 找出"当前受这个共享资源影响的业务实例"（父方向的子）。
//
// 只认非资源实例：资源实例之间不互为父子 —— 两个不同的 DB 实例
// 类别相同（都是 dependency）、都没有 cluster 维度，related 会判"同类续报"为真，
// 于是它们会互相认成父。那是把"两个独立的资源故障"说成了一次。
func (e *Engine) pickChildren(ctx context.Context, in Alert, openIncidents []Incident) []string {
	out := make([]string, 0, 4)
	for _, inc := range openIncidents {
		if inc.Status != "" && inc.Status != "open" {
			continue
		}
		if isResourceIncident(inc) {
			continue
		}
		if _, ok := e.linkable(ctx, in, inc); ok {
			out = append(out, inc.ID)
		}
	}
	return out
}

// isResourceIncident 判断一个实例是不是共享资源实例（父子模型里的"父"）。
func isResourceIncident(inc Incident) bool {
	return IsResourceKey(inc.MergeKey, inc.Scope)
}

// IsResourceKey 是"是不是共享资源"的**唯一判据**（isResourceIncident 也用它）。
//
// 只看建实例时就定下来的两个字段（merge_key / scope），**不看类别**：
// 类别会随锚点升级变化（US-103），拿它判会得出"同一个实例一会儿是父、
// 一会儿不是"。merge_key 前缀 dep: 是最直接的证据（见 MergeKey）。
//
// 拆出这个函数是因为 Store 侧手上只有 Decision（有 key 与 scope，没有 Incident），
// 而它也必须用同一判据 —— 各写一遍的话，"引擎认为是父、Store 认为不是"
// 会让通知层按错误的身份决定发不发通知。
//
// **导出**是因为读接口（core/incidents_api.go）与前端列表也要用同一判据判
// "这行是不是共同根因"。读侧自己按 `anchor_level == 'dep'` 或
// `scope == 'global'` 再推一遍的话，就会出现"通知层认它是父、列表页不认"——
// 页面上那个"覆盖 10 个症状实例"的标记会时有时无，而两处代码单看都对。
func IsResourceKey(mergeKey, scope string) bool {
	return scope == scopeGlobal || strings.HasPrefix(mergeKey, "dep:")
}

// itoa 只在这里拼一句中文原因，不值得引 strconv 的两行调用。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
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
	if in.RuleID == inc.RuleID {
		return "", true, crossScope
	}
	// 症状后到：in 的上游链里有 inc.RuleID
	if up := e.upstreamChain(ctx, in.RuleID); contains(up, inc.RuleID) {
		return inc.RuleID + " → " + in.RuleID, true, crossScope
	}
	// 根因迟到：inc 的上游链里有 in.RuleID
	if up := e.upstreamChain(ctx, inc.RuleID); contains(up, in.RuleID) {
		return in.RuleID + " → " + inc.RuleID, true, crossScope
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

func (e *Engine) depth(ctx context.Context, ruleID string) int {
	if e.tree == nil || ruleID == "" {
		return 1 << 20
	}
	return e.tree.Depth(ctx, ruleID)
}

// upstreamChain 返回 class 的所有上游（含间接），用于因果通路判断。
func (e *Engine) upstreamChain(ctx context.Context, ruleID string) []string {
	if e.tree == nil || ruleID == "" {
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
	walk(ruleID)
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
// ⚠️ scope=global（或任一方 global）时**跳过 cluster**：中间件一律按集群外部处理
// （ADR 0002 决定二），资源实例自己可能带着采集侧的 cluster 标签（vmagent 的
// externalLabels 会给所有序列打上 cluster），而业务实例的 cluster 是另一个值 ——
// 若还比 cluster，跨集群的共享依赖父实例会被全部挡掉，dep: 路径永远不成立。
func compatible(a Alert, inc Incident) bool {
	crossScope := a.Scope == scopeGlobal || inc.Scope == scopeGlobal
	for _, lv := range []string{"cluster", "node", "service"} {
		if lv == "cluster" && crossScope {
			continue
		}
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

func (e *Engine) eventWindow() time.Duration {
	if e.EventWindow <= 0 {
		return DefaultEventWindow
	}
	return e.EventWindow
}

// windowFor 按告警类型选时间窗（US-503）。
//
// 只按**传入告警**的类型取，不看实例那侧 —— 这是本轮的边界，也是刻意的：
//
//	实例表里没有"这是不是事件型实例"这个字段。要按实例侧取，得先给
//	core_incidents 加一列并在建实例时写入（属 US-504 那一轮的表结构改动）。
//
// 只按告警侧取会产生一个**已知的**不对称：
//
//	事件告警 → 状态实例：用事件窗（短），可能不入——正确，点事件不该把
//	                      两小时前开的状态实例再激活一次
//	状态告警 → 事件实例：用状态窗（长），可能入——这是**遗留**方向
//
// 后一个方向本轮不改，且它的风险很小：状态告警本身有持续状态，与事件实例
// 落在同一 merge_key 上时，多半确实是同一次故障的延续（比如重启之后 5xx 起来了）。
// 把它显式写在这里，是为了让"为什么只判一边"有据可查 ——
// 而不是让后人以为漏了接线，再补一个和 US-504 冲突的判据。
func (e *Engine) windowFor(in Alert) time.Duration {
	if in.Event {
		return e.eventWindow()
	}
	return e.window()
}

// ⚠️ 这里原本有一个 allZeroOverlap（「所有候选与告警都没有共享维度 → 留人工」），
// 2026-12-10 随父子模型（PRD 05 §#2）删除。删它的理由是**它已经不可达**，
// 而不是"不需要这道闸"：
//
//	它守的是"共享资源告警与多个业务实例零维度交集时不要猜"。改造后
//	共享资源告警走 decideSharedDep（根本不进候选比较），业务告警那侧
//	共享资源实例已被路由进 LinkParents，`cands` 里的项必然有 cluster/node
//	等维度交集 —— 也就是说 crossScope && overlap==0 这一组合再也构造不出来。
//
// 留一段永不执行的守卫比删掉更危险：后人会以为这道闸还在，而它已经不在了。
// 真正的保护现在在别处：证据门（depAllowed）+ 共享资源实例不当宿主（isResourceIncident）。

func mergeReason(inc Incident, level string) string {
	if level == "" {
		return "同类续报，并入实例"
	}
	return "按 " + level + " 维度命中实例（锚点规则 " + inc.RuleID + "）"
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
