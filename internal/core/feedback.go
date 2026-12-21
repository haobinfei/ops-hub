package core

// 误抑制率 / 合并准确率（PRD 02 · E7 · US-702）+ 拆分后的收尾判定（US-105 后半）。
//
// 这组数字的用途只有一个：**判断"并得对不对、压得对不对"**。所以口径必须能被
// 反着推回去 —— 看到"合并准确率 97%"时，得能立刻说出分子分母各是什么。
// 因此这里全部是纯函数：入参就是分子分母，不做任何隐含的估算。
//
// ## 为什么不复用 ratio()
//
// alert_metrics.go 里的 ratio() 在分母为 0 时返回 **0**，那是对的：它在算
// "窗口内有 500 条告警、其中 0 条缺 cluster" → 缺 cluster 率就是 0，分母
// 不会为 0（窗口无告警时整个漏斗也不展示）。
//
// 这里恰恰相反：**没有标记时不能算成"准确率 100%"**。
// 那正是本功能要防的自欺 —— 谁都没标过，页面显示满分，于是没人去标，
// 引擎再错也看不出来。所以无样本一律返回 nil，让页面显示"暂无标记"。
//
// 两个函数长得像但语义不同（一个是 1-x，一个是 x），刻意**不合并**：
// 合并成"safeRate(part,total,invert bool)"之后，调用点那个 true/false
// 就是下一个读代码的人踩的坑，而这两个率一旦算反，方向性地误导调参。

import (
	"strings"
	"time"
)

// 反馈类型。**判断类**才进分子；split_off 是给人给引擎的指令，不参与评估。
const (
	// FeedbackMergeWrong 「并错了」：某张单其实不属于这个实例（US-702 合并准确率分子）。
	FeedbackMergeWrong = "merge_wrong"
	// FeedbackNotSilence 「不该抑制」：某条静默压住了真告警（US-702 误抑制率分子）。
	FeedbackNotSilence = "should_not_silence"
	// FeedbackSplitOff 「别再并回去」：拆分动作产生的排斥指令（US-105）。
	FeedbackSplitOff = "split_off"
)

// IsJudgementKind 只有"人对引擎的判断"才算进准确率。
//
// split_off 不算：它是人下达的指令（"这张单别再并回去"），把它算成
// "机器并错了"等于**用运维的一次点击自证机器有罪** —— 拆分可能是因为
// 业务变了、可能是因为要分开跟进，不必然是并错了。真觉得并错了，
// 人会在同一个入口上另外点一次「并错了」，那一次才进分子。
func IsJudgementKind(kind string) bool {
	return kind == FeedbackMergeWrong || kind == FeedbackNotSilence
}

// ValidFeedbackKind 是否是已知类型（含 split_off，它的写入口在拆分接口）。
func ValidFeedbackKind(kind string) bool {
	return IsJudgementKind(kind) || kind == FeedbackSplitOff
}

// NormalizeFeedbackKind 把前端/脚本传来的值收敛到规范名。
//
// 接受几种常见写法（中划线、下划线混用），但不做模糊匹配：
// 认不出来就原样返回，交给 ValidateFeedback 报错 —— 静默地把
// "merge-wrong" 归成空串再当成合法值，是最难查的一类事故。
func NormalizeFeedbackKind(s string) string {
	k := strings.ToLower(strings.TrimSpace(s))
	switch k {
	case FeedbackMergeWrong, "merge-wrong", "mergewrong", "wrong_merge":
		return FeedbackMergeWrong
	case FeedbackNotSilence, "not_silence", "should-not-silence", "false_silence":
		return FeedbackNotSilence
	case FeedbackSplitOff, "split-off", "splitoff", "split":
		return FeedbackSplitOff
	}
	return k
}

// FeedbackInput 是一条待写入的标记。
type FeedbackInput struct {
	Kind        string
	TicketID    string
	IncidentID  string
	SilenceID   string
	RuleName    string
	Fingerprint string
	Reason      string
	Source      string
}

// ValidateFeedback 校验标记。返回错误文案；空串 = 通过。
//
// 理由要求至少 4 个字：没有理由的标记攒起来就是一堆无法复盘的布尔值，
// 而复盘能力正是这个功能的全部价值（"并错了"却说不清哪错了，
// 调参的人只能猜）。与工单标题、处理过程同一条规矩。
func ValidateFeedback(in FeedbackInput) string {
	kind := NormalizeFeedbackKind(in.Kind)
	if !ValidFeedbackKind(kind) {
		return "标记类型不合法，应为 merge_wrong / should_not_silence"
	}
	switch kind {
	case FeedbackMergeWrong:
		if strings.TrimSpace(in.TicketID) == "" {
			return "「并错了」必须指明是哪张单"
		}
	case FeedbackNotSilence:
		if strings.TrimSpace(in.SilenceID) == "" {
			return "「不该抑制」必须指明是哪条静默"
		}
	}
	if len([]rune(strings.TrimSpace(in.Reason))) < 4 {
		return "请写清理由（至少 4 个字），否则事后无法复盘"
	}
	return ""
}

// rateOrNil 是这组率唯一的安全求比。
//
// total <= 0 → nil（不知道），**不是 0、也不是 1**。
// 另见文件头：不复用 ratio() 是刻意的。
func rateOrNil(part, total int) *float64 {
	if total <= 0 {
		return nil
	}
	r := float64(part) / float64(total)
	// 夹到 [0,1]：标记可能多于分母（静默/工单事后被清理，标记还在）。
	// 让它溢出成 130% 的话，页面会显示一个数学上不可能的数，
	// 那比显示"暂无标记"更误导。溢出的事实由 Orphaned 字段单独讲。
	if r < 0 {
		r = 0
	}
	if r > 1 {
		r = 1
	}
	return &r
}

// MergeAccuracy 是合并准确率的一次计算。
//
// 口径（分子分母同粒度 —— 都是**单**，不拿"单"去除"告警"）：
//
//	分母 Samples = 窗口内「被并入已有实例」的告警单数
//	               （即 incident 建得比这张单早，它是被并进去的那个）
//	分子 Wrong   = 其中被人标了「并错了」的单数
//	Rate         = 1 - Wrong/Samples
//
// **首单不进分母**：每个实例的第一张单是自己开出这个实例的，不存在
// "被并"这回事。把它算进分母，等于给每个实例白送一次"并对了"，
// 实例越多准确率越虚高 —— 而实例多恰恰说明合并没起作用。
type MergeAccuracy struct {
	Samples int      `json:"samples"`
	Wrong   int      `json:"wrong"`
	Rate    *float64 `json:"rate"`
}

// NewMergeAccuracy 从分子分母算准确率。wrong > samples（标记比可并对象还多）
// 时 Rate 夹到 0 —— 这说明数据本身有问题（单被删了、标记没撤），
// 调用方应同时看 Samples/Wrong 两个原值，别只看百分比。
func NewMergeAccuracy(samples, wrong int) MergeAccuracy {
	a := MergeAccuracy{Samples: samples, Wrong: wrong}
	if samples <= 0 {
		return a
	}
	// 先夹 wrong：Wrong 超出 Samples 时 1-wrong/samples 会变负数
	if wrong > samples {
		wrong = samples
	}
	r := 1 - float64(wrong)/float64(samples)
	if r < 0 {
		r = 0
	}
	if r > 1 {
		r = 1
	}
	a.Rate = &r
	return a
}

// SilenceAccuracy 是静默正确性的一次计算。
//
// 口径（粒度是**静默条目**，不是被压住的事件数）：
//
//	分母 Effective = 窗口内确实压住过事件的静默条数
//	分子 Flagged   = 其中被标了「不该抑制」的静默条数
//	Rate           = Flagged/Effective（误抑制率，越低越好）
//
// 为什么不用"被压事件数"做分母：一条错静默可能压住 800 条事件，另一条
// 误标只压了 2 条。按事件数算，错得最狠的那条会被稀释成 0.2%，
// 页面看起来"没问题"—— 而它恰恰是最该被修的那条。
// 按条目算，"5 条静默里错了 1 条 = 20%"是运维第二天就能去处理的信息。
// 事件维度的量（窗口内被抑制总数）已经在漏斗里可见，不需要在这里重复。
//
// Orphaned 是"有标记、但对应静默已经不在了"的条数：这些进不了分母
// （静默被清理了，无法判断当时生效与否），**必须显式讲出来**，
// 否则删掉一条错静默就能让误抑制率变好。
type SilenceAccuracy struct {
	Effective int      `json:"effective"`
	Flagged   int      `json:"flagged"`
	Orphaned  int      `json:"orphaned"`
	Rate      *float64 `json:"rate"`
}

// NewSilenceAccuracy 从分子分母算误抑制率。
func NewSilenceAccuracy(effective, flagged, orphaned int) SilenceAccuracy {
	return SilenceAccuracy{
		Effective: effective,
		Flagged:   flagged,
		Orphaned:  orphaned,
		Rate:      rateOrNil(flagged, effective),
	}
}

// SplitPlan 描述"把一张单从它的实例里拆出来"要做哪些事。
//
// 纯函数化的意义：这里面有一个**必须做对、做错了会静默复发**的判断 ——
// 拆完实例空了要不要收口。见下面 ShouldCloseIncident 的注释。
type SplitPlan struct {
	TicketID   string
	IncidentID string
	// Remaining 是拆掉这张单之后，原实例下还剩几张活单（口径由调用方传入，
	// 只统计 open/in_progress）。
	Remaining int
	// CloseIncident 拆完该实例已无单 → 必须收掉。
	CloseIncident bool
	// DropAlerts 这张单带走的告警指纹数（用于回退实例的 alert_count）。
	DropAlerts int
}

// ShouldCloseIncident 拆走最后一张单之后，原实例是否必须收口。
//
// **必须收**，理由不是"省一行数据"，而是否则会静默复发：
// incident.Store.live() 把 status='open' 的实例全都当成归并候选，
// 一个空的 open 实例对下一条同类别告警来说正是"最合适的宿主"——
// 于是人刚拆走，下一条告警又把它并回去，而且这次连"并错了"都标记不了
// （拆出来的单已经不在实例下了）。页面上的表现是"拆分按钮点了没用"。
//
// 收口用 status='closed' 而不是 'resolved'：'resolved' 仍会参与
// live() 的候选（那是"已恢复但可能复发"的正常态，被复发的告警并进去是对的）；
// 而空实例是"这个实例不该存在"，必须退场为 closed，live() 才不会把它
// 当成候选宿主（ADR 0002 Q5 已去掉 core_incidents_live_key 唯一索引，
// 这里靠的是 live() 的 status='open' 谓词，不是索引）。
func ShouldCloseIncident(remaining int) bool {
	return remaining <= 0
}

// SplitPlanFor 组装拆分计划（把判定收在一处，便于测试穷尽边界）。
func SplitPlanFor(ticketID, incidentID string, remaining, dropAlerts int) SplitPlan {
	if remaining < 0 {
		remaining = 0
	}
	if dropAlerts < 0 {
		dropAlerts = 0
	}
	return SplitPlan{
		TicketID:      ticketID,
		IncidentID:    incidentID,
		Remaining:     remaining,
		CloseIncident: ShouldCloseIncident(remaining),
		DropAlerts:    dropAlerts,
	}
}

// ---- 重新并回（US-105 后半的反向入口）----

// MergeBackPlan 描述"把一张拆出去的单重新并回实例"要做哪些事。
//
// 为什么要有反向入口：拆分做成了**单向门**，人就只敢保守地不用它 ——
// "拆错了怎么办"没有答案的按钮，等于逼人在点之前先想十秒。
// 而这个功能的价值恰恰在于"人敢随手纠正引擎"，用不起就等于没有。
//
// 但反向入口比正向更容易静默失效，因为**排斥门还在**：拆分时写了
// split_off 记录，只把 incident_id 设回去而**不撤销那条记录**，下一次
// 同指纹告警会被排斥门挡住（判定发生在建单之前，读的是排斥表）——
// 单看着并回去了，实际上这个实例再也不会吸这条告警。页面毫无痕迹。
// 所以"并回"的定义就是**两件事一起做**：设归属 + 撤销排斥。
type MergeBackPlan struct {
	TicketID string
	// OrigIncidentID 是拆分时记下的原实例（从 split_off 记录里读）。
	OrigIncidentID string
	// TargetIncidentID 是实际并进去的实例。与原实例**不一定是同一个**：
	// 原实例拆空后已收口（closed），此时同 merge_key 可能已经另建了一个
	// 新实例（同键未关闭实例不再唯一，ADR 0002 Q5），并到那个新实例
	// 才是正确的宿主。见 PlanMergeBack 的注释。
	TargetIncidentID string
	// TargetIsOrig 目标就是原实例（true）还是同键的新实例（false）。
	// 页面要照实显示"并回了哪个实例"，否则人以为复原了、其实进了别的实例。
	TargetIsOrig bool
	// ReopenOrig 需要把原实例从 resolved/closed 重开为 open（只有
	// "目标是原实例且它不是 open"这一种情况才会是 true）。
	ReopenOrig bool
	// ExplicitTarget 目标由请求体显式指定（不是平台自动选的）。页面与时间线
	// 要区分「自动并回同键实例」与「人工指定目标」—— 后者是人的决定，
	// 不写出来的话复盘时无从解释"为什么单挂到了这个实例"。
	ExplicitTarget bool
	// ReopenTarget 显式目标（且不是原实例）需要从 resolved/closed 重开为 open。
	// 不重开的话单会挂在一个「已恢复/已收口」的实例下，页面自相矛盾。
	ReopenTarget bool
	// OK=false 时 Refuse 说明为什么不能并回（直接回给用户的中文）。
	OK     bool
	Refuse string
}

// 拒绝并回的理由（都写成常量，避免文案与测试各写一份）。
const (
	// 单已经在某个实例里 —— 并回是"把拆出去的单收回来"，
	// 已经在实例里说明这个动作的前提不存在（可能另一个人刚并过）。
	MergeBackRefuseHasIncident = "这张单已经在某个故障实例里，无需并回"
	// 找不到未撤销的 split_off 记录：没有"当初拆过"的凭据，
	// 也就不知道并回**哪个**实例 —— 猜一个实例比不并更糟。
	MergeBackRefuseNoSplit = "这张单没有可撤销的拆分记录（可能已被并回，或它本就不属于任何实例）"
	// 原实例已被删除（ON DELETE SET NULL 把 incident_id 置空了）。
	MergeBackRefuseOrigGone = "拆分时的原实例已不存在，无法并回（请手工指定目标实例）"
	// 同键已有未关闭实例、但目标无法唯一确定（数据异常，宁可拒绝也不乱并）。
	MergeBackRefuseAmbiguous = "存在多个同合并键的未关闭实例，无法唯一确定并回目标"
	// 显式指定的目标实例不存在（或刚被删）。
	MergeBackRefuseTargetGone = "指定的目标故障实例不存在"
	// 显式指定了目标，但它与这张单不是同一个合并键。
	// 并错实例不会报错、只会让单挂在一个不相干的故障下 —— 宁可拒绝。
	MergeBackRefuseTargetKeyMismatch = "指定的目标实例与这张单不是同一个合并键，不能并回（只能并入同合并键的实例）"
	// 这张单没有告警标签 / 规则名，算不出合并键 → 无法校验目标是否同键。
	// 不能因为算不出来就放行（等于校验没做）。
	MergeBackRefuseNoTicketKey = "无法从告警标签确定这张单的合并键，不能校验指定的目标实例；可留空让平台自动选目标"
)

// PlanMergeBack 决定"重新并回"的目标实例。
//
// 传参都是**库里读出来的事实**，不在这个函数里查库：
//
//	ticketID        被并回的单
//	curIncidentID   单**当前**的 incident_id（非空即拒绝，见上）
//	origIncidentID  拆分时记下的原实例 id（split_off 记录的 incident_id）
//	origStatus      原实例当前状态（""=不存在；open/resolved/closed）
//	sameKeyLiveID   同 merge_key 且**未关闭**（status<>'closed'）的实例 id
//
// 目标选择规则（用户 2026-12-10 拍板"自动选目标"）：
//
//	同键有另一个未关闭实例            → 并进那个实例（不重开原实例）
//	原实例本身仍未关闭（open/resolved）→ 并回原实例；resolved 时重开为 open
//	原实例已 closed（不占唯一槽位）    → 重开原实例
//	原实例不存在                       → 拒绝（见 MergeBackRefuseOrigGone）
//
// **为什么要区分 resolved 与 closed**：resolved 是"已恢复但可能复发"的正常态
// （见 ShouldCloseIncident 的注释）；closed 是人收口。resolved 的旧实例仍占着
// 「同键最新记录」的位置（合并侧 live() 只看 open，读侧按未关闭查），
// 需要被重开才能接收新告警。
//
// **为什么不一律重开原实例**：原实例被 closed 收口后，同键的下一条告警会
// **正常地建出一个新实例**（这是设计一部分，不是异常）。此时硬去重开原实例
// 会让同键出现两个都在跑的组，也会把"人并回"变成"人顺手删掉了一个正常实例"
// —— 而那个新实例下的单不会跟着走，它们会凭空失去所属实例。
// 并进已存在的新实例才是语义正确的那件事：它们本就是同一个故障。
//
// （ADR 0002 Q5 已去掉 0036 的 core_incidents_live_key 唯一索引，所以「重开原实例」
// 不再撞唯一索引；上面的取舍依据是语义而不是约束，方案仍未改。）
//
// 显式指定目标不走这里，走同文件的 PlanMergeBackTo —— 自动选择与
// "人工点名"是两条分支：显式分支**不做**同键自动挑选，只校验目标
// 同键 / 存在；把两者混在一个签名里，参数会变成"有值就跳过选择"
// 的隐式约定，下一个调用方很容易传错。
func PlanMergeBack(ticketID, curIncidentID, origIncidentID, origStatus, sameKeyLiveID string) MergeBackPlan {
	p := MergeBackPlan{TicketID: ticketID, OrigIncidentID: strings.TrimSpace(origIncidentID)}
	if strings.TrimSpace(curIncidentID) != "" {
		p.Refuse = MergeBackRefuseHasIncident
		return p
	}
	orig := p.OrigIncidentID
	if orig == "" {
		p.Refuse = MergeBackRefuseNoSplit
		return p
	}
	// origStatus == "" 表示记录里的 incident_id 指向的实例已经不在了。
	// core_merge_feedback.incident_id 带 FK 且是 ON DELETE SET NULL，
	// 故正常不会悬空 —— 这里是防御性判断，宁可拒绝也不乱并。
	st := strings.TrimSpace(origStatus)
	if st == "" {
		p.Refuse = MergeBackRefuseOrigGone
		return p
	}

	live := strings.TrimSpace(sameKeyLiveID)
	switch {
	case live != "" && live != orig:
		// 同键已有另一个未关闭实例 → 并进它，不动原实例。
		p.TargetIncidentID = live
		p.TargetIsOrig = false
		p.OK = true
	case live == orig:
		// 原实例本身还没关闭（open 或 resolved）→ 并回原实例。
		// resolved 需要重开：不重开的话，新告警进来会被"非 closed 占用槽位"
		// 卡住（它在 resolved 态下既不能被 live() 当候选，也不允许同键新建）。
		p.TargetIncidentID = orig
		p.TargetIsOrig = true
		p.ReopenOrig = st != "open"
		p.OK = true
	case st == "open" || st == "resolved" || st == "closed":
		// 同键没有别的未关闭实例，且原实例状态已知 → 并回并（必要时）重开它。
		// open/resolved 落在这里说明库里查不到"同键未关闭实例"，与状态
		// 自相矛盾（理论上不该发生）：宁可重开一次（幂等写）也不拒绝 ——
		// 拒绝会让用户卡在一张救不回来的单上。
		p.TargetIncidentID = orig
		p.TargetIsOrig = true
		p.ReopenOrig = st != "open"
		p.OK = true
	default:
		// 状态取值不在预期集合内 —— 数据异常。宁可拒绝，也不猜一个目标并进去。
		p.Refuse = MergeBackRefuseAmbiguous
	}
	return p
}

// PlanMergeBackTo 是「人工显式指定目标实例」的并回计划（ADR 0002 Q5 遗留项）。
//
// 与 PlanMergeBack 的关系：那条是**平台自动选目标**（同键未关闭实例 → 原实例）；
// 这条是人在请求体里点名 `target_incident_id`。两条分支的判定完全不同，
// 所以拆成两个函数而不是在一个签名里塞可选参数 —— 可选参数会让"没传"
// 与"传了空串"在调用处长得一样，下一处调用很难写对。
//
// 传参都是库里读出来的事实，函数里不查库：
//
//	ticketID         被并回的单
//	curIncidentID    单当前的 incident_id（非空即拒绝，与自动分支同一条前提）
//	origIncidentID   拆分记录里的原实例 id（"" = 无记录，或原实例被删后置空）
//	origKey          原实例当前的 merge_key（"" = 原实例不存在）
//	ticketKey        从这张单的告警标签按**建单口径**重算的 merge_key
//	targetIncidentID 人工指定的目标实例 id
//	targetKey        目标实例的 merge_key（"" = 目标不存在）
//	targetStatus     目标实例的状态（"" = 目标不存在）
//
// 显式分支不要求必须有 split_off 记录：自动分支拒绝 NoSplit 是因为
// "猜一个目标比不并更糟"；人点名了目标，就不存在猜的问题。仍然照常
// 撤销该单的 split_off 排斥记录（并回的定义：归属 + 撤销排斥一起做）。
//
// **同 merge_key 的参照键**：原实例还在时取原实例的 merge_key（不是重算
// 出来的 ticketKey）—— 实例的 merge_key 会随**锚点升级**变成更靠根因的
// 那条告警的类别（见 incident.Store.touch），与这张单自己告警的键可能
// 已经不同；拿 ticketKey 比会把"同一实例升过锚点"误判成不同键。原实例
// 不在了（OrigGone 场景、或本来就没记录）才退到 ticketKey；连它都算不
// 出来就拒绝 —— 算不出键等于校验做不了，不能放行。
func PlanMergeBackTo(ticketID, curIncidentID, origIncidentID, origKey, ticketKey,
	targetIncidentID, targetKey, targetStatus string) MergeBackPlan {
	p := MergeBackPlan{
		TicketID:       ticketID,
		OrigIncidentID: strings.TrimSpace(origIncidentID),
		ExplicitTarget: true,
	}
	if strings.TrimSpace(curIncidentID) != "" {
		p.Refuse = MergeBackRefuseHasIncident
		return p
	}
	target := strings.TrimSpace(targetIncidentID)
	st := strings.TrimSpace(targetStatus)
	if target == "" || st == "" {
		p.Refuse = MergeBackRefuseTargetGone
		return p
	}
	ref := strings.TrimSpace(origKey)
	if ref == "" {
		ref = strings.TrimSpace(ticketKey)
	}
	if ref == "" {
		p.Refuse = MergeBackRefuseNoTicketKey
		return p
	}
	if strings.TrimSpace(targetKey) != ref {
		p.Refuse = MergeBackRefuseTargetKeyMismatch
		return p
	}
	switch st {
	case "open", "resolved", "closed":
		// 状态已知才允许改。
	default:
		// 状态取值不在预期集合内 —— 数据异常。宁可拒绝，也不猜一个目标并进去。
		p.Refuse = MergeBackRefuseAmbiguous
		return p
	}
	p.TargetIncidentID = target
	p.TargetIsOrig = target == p.OrigIncidentID
	p.OK = true
	// 目标不是 open 就必须重开：挂在 resolved/closed 实例下的单在页面上
	// 是"已恢复的故障还在处理"，而且 notify sweep 只扫 status='open'
	// （结束判据看的是实例状态），不重开会把这张单的活动漏在扫描之外。
	p.ReopenOrig = p.TargetIsOrig && st != "open"
	p.ReopenTarget = !p.TargetIsOrig && st != "open"
	return p
}

// MergeBackReason 是并回时自动记的理由（同时进工单时间线与审计）。
//
// 与 SplitReason 同样写成函数：这句话会被反复读到，且它要稳过
// ValidateFeedback 的 4 字下限（如果以后也走标记表的话）。
func MergeBackReason(note string) string {
	if n := strings.TrimSpace(note); n != "" {
		return "并回：人工判定本单仍属于该故障实例（" + n + "）"
	}
	return "并回：人工撤销拆分，本单重新并入故障实例，后续同指纹可正常归并"
}

// SplitReason 是拆分时自动记的那条理由（会同时进 feedback 与工单时间线）。
//
// 写成函数而不是就地拼字符串：这句话以后会被反复读到（复盘时全靠它
// 说明"当初为什么拆"），而且它是 split_off 那条记录的 reason，
// 要稳过 ValidateFeedback 的 4 字下限。
func SplitReason(note string) string {
	if n := strings.TrimSpace(note); n != "" {
		return "拆分：人工判定本单不属于该故障实例（" + n + "）"
	}
	return "拆分：人工判定本单不属于该故障实例，拆出并记排斥，后续同指纹不再并入"
}

// FeedbackWindow 是统计窗口。抽成类型是为了让"窗口"在所有 statistic
// 里只有一个定义 —— 上一次同类功能里，两个查询各自写 now()-interval，
// 结果一个是 UTC 一个是本地时间，页面对不上。
type FeedbackWindow struct {
	Since time.Time
	Until time.Time
}
