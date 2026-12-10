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
// 而空实例是"这个实例不该存在"，必须退场，closed 的谓词
// （唯一索引 WHERE status <> 'closed'）才允许同键重建新实例。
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
