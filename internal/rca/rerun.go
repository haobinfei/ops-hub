package rca

// RCA 重跑策略（PRD 02 §2.6 / E4，实施计划 #10）。
//
// 为什么把决策抽成纯函数：这是一棵**分场景 + 带配额**的判断树，而它每个分支
// 的后果都很重 —— 「已采纳的结论被静默覆盖」是事故级的（值班人基于旧结论处置
// 完了，系统又悄悄换了一套说法）；「在跑的调查被打断」是白花模型预算。
// 这类逻辑塞进 SQL 或散在 worker 里，边界（正好到 30 分钟、正好第 2 次/第 3 次）
// 没法测，只能靠上线后观察。
//
// 分层：
//   RerunActionFor —— 场景 A~F 的判定（单条 finding 的状态决定了怎么做）
//   RerunBudget    —— 去抖窗口 + 每单每 30 分钟的次数上限（US-405）
//
// 两者正交：前者说「这种情况该重跑」，后者说「现在允许重跑吗」。

import (
	"strings"
	"time"
)

// RerunAction 是重跑策略给出的动作。
type RerunAction string

const (
	// RerunSkip：不重跑。场景 E（已采纳且非锚点升级）走这里 ——
	// 结论是人确认过的，系统不能背着他改。
	RerunSkip RerunAction = "skip"
	// RerunEnqueue：新建一条 pending 调查（场景 A、D）。
	RerunEnqueue RerunAction = "enqueue"
	// RerunReuse：复用现有的 pending 记录，只刷新 not_before（场景 B）。
	// 不新建 —— 新建会让「同一张单两次调查在排队」，用户看到重复条目。
	RerunReuse RerunAction = "reuse"
	// RerunMarkStale：有 running，不打断，标 stale，跑完补一次（场景 C）。
	RerunMarkStale RerunAction = "mark_stale"
	// RerunReview：有 done 且已采纳，但锚点升级了 —— 不自动重跑，
	// 标 needs_review 让人来看（场景 E 的例外）。
	RerunReview RerunAction = "review"
	// RerunReviewExempt：有 done 且已采纳，锚点也升级了，但结论属资源/容量类
	// —— 判定**不需要**人复核，写一条豁免理由留痕（US-404 / 决策 #21）。
	//
	// 为什么不直接返回 RerunSkip：skip 的含义是「什么都没有发生」，
	// 而这个分支系统**主动做了一个判断**。两者混成一个动作，页面上就分不清
	// 「系统评估过、判定不用看」和「系统压根没处理」—— 后者是漏，前者是设计。
	// 这正是本项目反复栽过的静默失效：状态只有两种却要表达三种含义。
	RerunReviewExempt RerunAction = "review_exempt"
)

// 重跑原因。存进 rca_finding.rerun_reason，页面要显示「为什么又跑了一遍」。
const (
	// ReasonMerge：同一故障实例又并进来新告警，证据变多了。
	ReasonMerge = "merge"
	// ReasonAnchorUp：锚点升级（根因类别上移），结论的前提变了。
	ReasonAnchorUp = "anchor_up"
	// ReasonStaleMakeup：stale 补偿 —— 跑完发现期间证据变了，补一次。
	ReasonStaleMakeup = "stale"
	// ReasonManual：人点的。
	ReasonManual = "manual"
)

// RerunTrigger 是触发一次重跑请求的上下文。
type RerunTrigger struct {
	// Reason 见上面那组常量。
	Reason string
	// AnchorUp 本次是不是锚点升级触发的。它决定了场景 E 的例外分支 ——
	// 只有锚点升级才有资格动已采纳的结论（而且也只是标待复核，不覆盖）。
	AnchorUp bool
	// At 判定时刻。显式传进来而不是取 time.Now()，测试才能钉住时间边界。
	At time.Time
}

// LatestState 是「这张单最近一次调查」的状态摘要。
//
// 为什么不直接传 []Finding：策略只关心其中一条（最新那条决定场景），
// 传全量会让纯函数被无关字段干扰，测试也要构造一堆噪音。
type LatestState struct {
	// Status：pending / running / done / failed；空串 = 从来没有过调查记录。
	Status string
	// Accepted：该条是否已被采纳为结论。
	Accepted bool
	// StartedAt：该条的开始时间，用于预算窗口统计。
	StartedAt time.Time
	// Conclusion 已采纳那条结论的文本（rca_finding.analysis）。
	//
	// 只有 Accepted 为真时才有意义 —— 没采纳的结论本来就会重跑，不需要判类型。
	// 传原文而不是先判好的类型：判类型是纯函数自己的事（classifyConclusion），
	// 让调用方先判再传会把「用什么依据判」变成一个可能被各处改动的实现点。
	Conclusion string
}

// RerunDecision 一次决策的完整结果。
//
// 为什么 action 与 ExemptReason 必须一起返回、而不是让调用方拿到 action 之后
// 自己再去判一次类型：那样就有两次分类（worker 判一次决定动作、另一次生成理由），
// 两边只要有一处忘了同步（漏传 conclusion、或改了关键词表只更新一边），
// 就会出现「动作是豁免、理由是机制类」这种自相矛盾的记录，而页面上看不出来。
// 一次算完，就是一份判据。
type RerunDecision struct {
	Action RerunAction
	// ExemptReason 仅在 Action == RerunReviewExempt 时非空（写入
	// rca_finding.review_skip_reason，也进时间线）。
	ExemptReason string
}

// RerunActionFor 按 PRD 2.6 的 6 个场景决定动作。
//
//	| A. 无任何调查记录        | 立即入队
//	| B. 有 pending（未开跑）   | 复用该条：刷新 not_before 与 prepared_at
//	| C. 有 running            | 不打断；标 stale，跑完自动补入队一次
//	| D. 有 done、未采纳        | 允许重跑，保留历史
//	| E. 有 done 且已采纳       | 默认不重跑；锚点升级时按结论类型分流：
//	|                           |   机制类/未知 → 标「结论待复核」
//	|                           |   资源/容量类 → 判定无需复核，写豁免理由留痕
//	| F. running 超时          | 沿用 StartWorker 清理；带 stale 的失败仍补入队
//
// F 不在本函数里：超时清理由 StartWorker 负责（进程重启时判「明显已经死了」），
// 本函数只要保证**failed 状态也能重跑**即可 —— 失败的单重跑是安全的，
// 没有结论可被覆盖。
func RerunActionFor(st LatestState, tr RerunTrigger) RerunDecision {
	switch st.Status {
	case "":
		// A：这张单还没有任何调查记录
		return RerunDecision{Action: RerunEnqueue}
	case "pending":
		// B：在排队还没开跑 —— 复用，不要新建第二条
		return RerunDecision{Action: RerunReuse}
	case "running":
		// C：正在跑。绝不打断：模型调用可能已经烧掉几分钟和不少 token，
		// 打断它拿不到任何东西；标 stale 让它在写结论后立刻补一次。
		return RerunDecision{Action: RerunMarkStale}
	case "done":
		if !st.Accepted {
			// D：有结论但没人采纳。重跑安全 —— 历史记录都留着，
			// 页面用 alert_snapshot 对比「上次 N 条 / 这次 M 条」。
			return RerunDecision{Action: RerunEnqueue}
		}
		// E：结论已被采纳。
		if tr.AnchorUp {
			// 唯一的例外：锚点升级意味着「根因类别本身变了」，
			// 已采纳的结论大概率不再成立。但也只是标出来让人复核 ——
			// 自动重跑 + 自动覆盖 = 值班人处置完了却不知道系统改了口径。
			//
			// 再细分一层（US-404 的「性能/资源类」）：资源/容量类结论的处置
			// 动作对着容量基线做，不随根因类别变 —— 标待复核的边际价值低，
			// 且会稀释这个信号（连看两次都是资源类，第三次就不看了）。
			if v := classifyConclusion(st.Conclusion); v.Class == ConclusionResource {
				return RerunDecision{Action: RerunReviewExempt, ExemptReason: exemptReason(v)}
			}
			return RerunDecision{Action: RerunReview}
		}
		return RerunDecision{Action: RerunSkip}
	case "failed":
		// F 的一半：失败的调查可以重跑。没有结论，不存在覆盖问题；
		// 而且失败往往是模型侧临时问题（超时、方言漂移），值得再试。
		return RerunDecision{Action: RerunEnqueue}
	default:
		// 认不出的状态（未来加了新状态而这里忘了跟）：不动。
		// 「不知道就什么都不做」比「猜一个」安全 —— 这里最坏是漏一次重跑，
		// 猜错的代价可能是把已采纳结论覆盖掉。
		return RerunDecision{Action: RerunSkip}
	}
}

// Budget 是重跑的配额（US-405 的保护条款）。
type Budget struct {
	// Debounce 去抖窗口：窗口内的多次变化只触发一次。
	Debounce time.Duration
	// Window 统计窗口长度（PRD：30 分钟）。
	Window time.Duration
	// MaxPerWindow 窗口内允许的自动重跑次数（PRD：2 次）。超出转人工。
	MaxPerWindow int
}

// DefaultBudget 是 PRD 定的默认值。
//
// Debounce 取 90s（PRD 给的范围 60~180s 的中间）：太短挡不住「合并成一波
// 的级联告警」（它们往往在几十秒内连续到达）；太长会让单条重要告警的
// 重跑延迟太久，值班人干等。
func DefaultBudget() Budget {
	return Budget{Debounce: 90 * time.Second, Window: 30 * time.Minute, MaxPerWindow: 2}
}

// RerunBudget 判断现在允不允许自动重跑，返回 (允许, 原因)。
//
// 两个约束：
//  1. 去抖：距上一次自动重跑不足 Debounce → 不允许。它的作用是
//     「一次级联合并只触发一次重跑」，而不是把重跑推迟 90 秒。
//  2. 配额：Window 内已经跑了 MaxPerWindow 次 → 不允许，转人工。
//     这条是**预算闸**：防止「一张单被反复合并」把模型额度吃掉。
//
// 已采纳的重跑（RerunReview）不在这两个约束里 —— 它不消耗模型，只是标记。
// 调用方要先看 action，只有 enqueue/reuse/mark_stale 才需要过预算。
//
// autoRuns 是窗口内已发生的自动重跑时间点（调用方从库里取，升序或乱序都行）。
func RerunBudget(now time.Time, autoRuns []time.Time, b Budget) (bool, string) {
	if b.Debounce > 0 {
		// 最近一次自动重跑在去抖窗口内 → 这是同一波变化，不重复触发
		newest := time.Time{}
		for _, t := range autoRuns {
			if t.After(newest) {
				newest = t
			}
		}
		if !newest.IsZero() && now.Sub(newest) < b.Debounce {
			return false, "距离上次重跑不足去抖窗口，本次合并并入上一轮"
		}
	}
	if b.MaxPerWindow > 0 {
		n := 0
		for _, t := range autoRuns {
			// 半开窗口：正好落在 30 分钟前那一刻的不算 ——
			// 与全项目其它时间窗（值班交接、抖动冷却）保持同一口径。
			if !t.Before(now.Add(-b.Window)) && !t.After(now) {
				n++
			}
		}
		if n >= b.MaxPerWindow {
			return false, "本单 30 分钟内已自动重跑达上限，转人工触发"
		}
	}
	return true, ""
}

// ShouldMakeUpAfterRun 判断一次调查跑完之后要不要立刻补一次。
//
// 场景 C 的下半段：跑的过程中证据又变了（stale 被置上），跑完补入队一次。
// 幂等靠调用方在同一事务里「读 stale + 置回 false」，所以本函数只管判断。
//
// 不补的情况：结论**已被采纳**。跑完的瞬间人可能已经采纳了这份结论，
// 立刻再跑一遍并覆盖，等于人刚做的决定被推翻 —— 这种情况转为标待复核。
//
// 这条路径**不适用**资源/容量类的豁免（同 RerunActionFor 场景 E 那层细分）。
// 区别在触发信号：那里是「锚点升级」（根因类别本身变了，是结论前提的定性变化），
// 这里是「证据仍在变化」—— 对资源类结论来说，证据持续变化更可能意味着
// 「容量确实在持续恶化」，恰恰值得人再看一眼。把豁免扩到这里是把
// 「类别变了」和「证据多了」当成一回事，两者对结论的杀伤力不同。
func ShouldMakeUpAfterRun(stale, accepted bool) (makeUp bool, review bool) {
	if !stale {
		return false, false
	}
	if accepted {
		return false, true
	}
	return true, false
}

// NormalizeReason 把任意输入收敛成已知的重跑原因之一。
// 未知原因记成 merge 的近似（"证据变化"）而不是丢弃 ——
// 页面上「为什么跑的」比「原因精确分类」重要。
func NormalizeReason(s string) string {
	switch strings.TrimSpace(s) {
	case ReasonMerge, ReasonAnchorUp, ReasonStaleMakeup, ReasonManual:
		return strings.TrimSpace(s)
	default:
		return ReasonMerge
	}
}

// ReasonLabel 重跑原因的中文标签（页面展示）。
func ReasonLabel(s string) string {
	switch s {
	case ReasonAnchorUp:
		return "锚点升级"
	case ReasonStaleMakeup:
		return "证据变化补偿"
	case ReasonManual:
		return "人工触发"
	case ReasonMerge:
		return "并入新告警"
	default:
		return "证据变化"
	}
}
