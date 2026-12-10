package incident

// 排斥表（PRD 02 · E1 / US-105 后半）。
//
// 拆分之后必须挡住"下一条同指纹告警又把它并回原实例"，否则拆分是个
// **假动作**：人点了拆分，界面刷新看着单出来了，几秒后同一告警再响，
// 单又回去了 —— 而且这次连投诉都无从投诉（工单时间线上只有一次"创建"）。
//
// 为什么不能只在拆分时把 incident_id 置空了事：
//   - Ingest 的写路径上是 `incident_id = COALESCE(incident_id, $4::uuid)`，
//     单被拆走（NULL）之后，下一条同指纹告警会**正好**把这个孔填上，
//     写回原来那个实例 —— 语义上完全"正确"，正是这条静默失效的来源；
//   - 就算不走这条，Decide 阶段缺了记忆，引擎会重新把同一个候选挑出来
//     （维度、因果边、证据门全都没变），结论自然也一样。
//
// 所以必须在**决策阶段**就带上"这张单说过不要再并进这个实例"。
//
// ## 为什么按 fingerprint 而不是 ticket_id
//
// 决策发生在建单**之前**（Ingest 先 Resolve 后建单）—— 那一刻还没有单 id，
// 只有告警指纹。而拆分时的场景是"这张单的这条告警不该属于这个实例"，
// 指纹正是这两端的共同标识。
//
// ## 为什么按 (fingerprint, incident_id) 成对而不是只按 fingerprint
//
// 只按指纹的话，"这张单不该进实例 A"会顺带禁止它进实例 B ——
// 而人拆分的理由是"它不属于**这次**故障"，不是"这张单谁也不许并"。
// 下一条真·同类故障发生时（换了实例），它该被正常并进去。
// 过度排斥的后果是同一个故障反复建单，那是另一种降噪失效。

import (
	"context"
	"strings"
)

// RepelLookup 是排斥门需要的查询能力，由 core 实现（它才有数据库）。
type RepelLookup interface {
	// Repelled 返回该指纹是否被显式排斥并进这个实例。
	// 实现方应吞掉自己的错误并返回 false：**排斥是"锦上添花的记忆"，
	// 查不到就当作没有排斥** —— 与证据门同一条降级原则，
	// 不能让一次数据库抖动把正常合并全挡掉。
	Repelled(ctx context.Context, fingerprint, incidentID string) bool
}

// Repel 是排斥判定器。nil 表示不做排斥（等价于改造前行为）——
// 这是有意的：排斥表的读写出问题时，去掉注入就能回到旧路径。
type Repel struct {
	lookup RepelLookup
}

func NewRepel(l RepelLookup) *Repel { return &Repel{lookup: l} }

// Blocked 判断这个候选实例是否被该指纹排斥。
//
// 语义与 Gate.Allow 相反（那边是"允许吗"，这边是"挡掉吗"），
// 因为挡掉是**例外**：默认不挡，只有人显式拆过才挡。
// 写成 Blocked 而不是 Allow，是为了让 Decide 里的调用点读起来就是
// `if e.repelBlocked(...) { continue }` —— 一眼看出这是淘汰分支。
func (r *Repel) Blocked(ctx context.Context, fingerprint, incidentID string) bool {
	if r == nil || r.lookup == nil {
		return false
	}
	fp := strings.TrimSpace(fingerprint)
	if fp == "" || incidentID == "" {
		return false
	}
	return r.lookup.Repelled(ctx, fp, incidentID)
}
