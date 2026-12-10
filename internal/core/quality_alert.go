package core

// 数据质量阈值告警的判定（PRD 02 · E2 / US-205）。
//
// 这个文件里**没有数据库、没有时钟、没有网络**，全部是纯函数。理由：
// 「什么情况算超阈值、什么时候该再叫一次、什么时候算恢复」是这套机制唯一
// 会被反复怀疑的地方（运维调完阈值第一件事就是问"它到底什么时候会响"），
// 而它埋在 ticker + SQL 里就没法回答 —— 只能靠线上观察。
//
// 判定分两层，刻意分开：
//
//	Classify  这一刻的事实：值是多少、够不够样本、超没超阈值  → 四态 + 中文原因
//	Decide    该不该发通知：叠加上一轮状态与冷却期            → none / notify / recover
//
// 分层的原因是两者会独立出错，而且症状不同：
//   - Classify 错 → 页面上的结论和实际不符（显示"正常"但确实超了）
//   - Decide 错   → 通知行为错（一直叫 / 从不叫 / 恢复了不说）
// 合成一个函数的话，测试只能断言最终布尔值，分不清是哪一层坏了。

import (
	"fmt"
	"time"
)

// QualityMetric 是参与阈值告警的指标名。
//
// 只登记已经在用的这一个 —— 泛化到"任意指标可配"是过度设计：
// 加一个指标要配套它的 SQL 统计、量大级判断、页面文案，
// 不是把名字塞进一张表就完了。要加的时候按 missing_app_rate 那条路走。
type QualityMetric string

const (
	// MetricMissingDimRate 是「维度取不到」的比例（US-205）。
	//
	// 口径严格等于 alert_metrics.go 里的 MissingDimRate：
	// 窗口内 status=firing 的事件里 cluster 标签为空的占比。
	// ⚠️ 两处必须是同一个数 —— 页面显示的百分比和触发告警的百分比
	// 若不同源，就会出现"页面 25% 但没告警（阈值 20%）"这种事。
	// 所以 sweep 直接调用 computeAlertMetrics，不另写一份 SQL。
	MetricMissingDimRate QualityMetric = "missing_dim_rate"
)

// QualityState 是判定结果的状态。**只有两态**。
//
// insufficient 不是状态，它是「不判定」：
// 样本不足时值本身没有统计意义（3 条事件缺 1 条 = 33%），
// 据此翻转状态会造成"样本刚够就报红、下轮又恢复"的抖动。
type QualityState string

const (
	QualityOK         QualityState = "ok"
	QualityAlerting   QualityState = "alerting"
	QualityDisabled   QualityState = "disabled"   // 这条规则被关掉了
	QualityNoSamples  QualityState = "no_samples" // 窗口内一条触发事件都没有
	QualityTooFewData QualityState = "too_few"    // 有事件但不够样本门
)

// QualityPolicy 是一条阈值规则的配置（core_quality_alert_policy 的一行）。
type QualityPolicy struct {
	Metric QualityMetric
	// Enabled 为 false 时**不判定也不恢复** —— 关掉规则不该顺手发一条
	// "已恢复"，那会让运维以为自己关错了东西。
	Enabled    bool
	Threshold  float64
	MinEvents  int
	WindowDays int
	Cooldown   time.Duration
	Note       string
	UpdatedAt  string
	UpdatedBy  string
}

// DefaultQualityPolicy 是查不到配置时的兜底。
//
// 兜底值刻意与迁移 0049 的种子一致（20% / 20 条 / 7 天 / 6 小时）：
// 配置表坏了的时候，行为不该和正常时不一样 —— 否则"配置读不到"
// 会表现成"告警忽然不响了"，而这两件事必须能被区分开。
func DefaultQualityPolicy(m QualityMetric) QualityPolicy {
	return QualityPolicy{
		Metric: m, Enabled: true, Threshold: 0.20, MinEvents: 20,
		WindowDays: 7, Cooldown: 6 * time.Hour,
	}
}

// QualityVerdict 是 Classify 的结论。字段名即接口下发给前端的名字。
type QualityVerdict struct {
	State     QualityState `json:"state"`
	Value     float64      `json:"value"`
	Events    int          `json:"events"`
	Threshold float64      `json:"threshold"`
	MinEvents int          `json:"min_events"`
	// Breaching 是**唯一**的"是否超阈值"判据。前端不再自己拿 value 与
	// threshold 比（那样就有两份判据，加个 >= / > 的差异就是两个答案）。
	Breaching bool `json:"breaching"`
	// Reason 是给页面和通知看的中文说法，必须说清"为什么是这个结论"。
	// 一个只说"正常"的结论在样本不足时是误导 —— 那会儿根本没在判定。
	Reason string `json:"reason"`
	// Decided 表示这一轮**是否真的做了判定**。样本不足 / 规则关闭时为 false，
	// 此时调用方必须保持上一轮状态不变，而不是当成 ok。
	Decided bool `json:"decided"`
}

// Classify 判断这一刻的事实。value 是比例（0~1），events 是窗口内样本数。
//
// 参数顺序上 events 紧跟 value：两者永远一起产生（同一个 SQL 的同一行），
// 分开传是为了让"样本数"这件事在签名里就看得见 —— 它是判定的一部分，
// 不是配菜。
func Classify(p QualityPolicy, value float64, events int) QualityVerdict {
	v := QualityVerdict{Value: value, Events: events, Threshold: p.Threshold, MinEvents: p.MinEvents}

	if !p.Enabled {
		v.State = QualityDisabled
		v.Reason = "这条阈值告警已关闭，不做判定"
		return v
	}
	if events <= 0 {
		v.State = QualityNoSamples
		v.Reason = fmt.Sprintf("近 %d 天窗口内没有触发事件，无法判断维度缺失情况", p.WindowDays)
		return v
	}
	if events < p.MinEvents {
		v.State = QualityTooFewData
		v.Reason = fmt.Sprintf("窗口内只有 %d 条触发事件（需 ≥ %d 条）才算数：样本太少时这个比例没有统计意义",
			events, p.MinEvents)
		return v
	}

	v.Decided = true
	v.Breaching = value > p.Threshold
	if v.Breaching {
		v.State = QualityAlerting
		v.Reason = fmt.Sprintf("缺 cluster 的触发事件占 %.1f%%，超过阈值 %.1f%%", value*100, p.Threshold*100)
	} else {
		v.State = QualityOK
		v.Reason = fmt.Sprintf("缺 cluster 的触发事件占 %.1f%%，未超阈值 %.1f%%", value*100, p.Threshold*100)
	}
	return v
}

// QualityStateRow 是 core_quality_alert_state 的一行（上一轮的状态）。
type QualityStateRow struct {
	State      QualityState
	Since      time.Time
	Round      int
	NotifiedAt *time.Time
}

// QualityAction 是一次扫描要做的事。
type QualityAction string

const (
	QualityActionNone    QualityAction = "none"    // 什么都不做（本轮无翻转、冷却未到）
	QualityActionNotify  QualityAction = "notify"  // 发告警（或冷却到点后的再提醒）
	QualityActionRecover QualityAction = "recover" // 发恢复
)

// QualityDecision 是 Decide 的结论。
type QualityDecision struct {
	Action  QualityAction
	Verdict QualityVerdict
	// Round 是要写进去重键的轮次：发通知时用**新**轮次（prev.Round+1），
	// 其余情况沿用旧值。新轮次必须先算出来再发送、发送成功才落库 ——
	// 落在键里的是"第几轮"，同一轮的发送重试因此是幂等的。
	Round int
	// Reason 说明为什么做 / 不做这个动作，进页面的「判定依据」和日志。
	Reason string
}

// Decide 在 Classify 之上叠加"上一轮状态 + 冷却期"，回答该不该发通知。
//
// 三条规则，每条都对应一种真实故障：
//
//  1. 未判定（样本不足 / 规则关闭）→ none，且**不改状态**。
//     当成 ok 处理的话，样本一少就会发一条假的"已恢复"，
//     下一轮样本回来又报红 —— 值班收到的是同一天的两种相反通知。
//
//  2. ok → alerting：立刻发。这是唯一真正紧急的转换。
//
//  3. alerting → alerting：按冷却期决定要不要再提醒。
//     cooldown = 0 表示"只在翻转那一刻说一次"。
//     ⚠️ 再提醒必须带**新轮次**，否则会被去重表当成同样的键永久挡掉
//     （键是 (metric, 接收者, 渠道, kind, round)）。这是本文件里
//     最容易写错、且错了以后**看起来一切正常**的一处。
//
//  4. alerting → ok：发恢复。恢复也需要通知 —— 「修好了」和「平台
//     不再报这个了」是两件事，后者要靠人去猜就说明恢复通知缺失。
//
// now 由调用方传（而不是内部取 time.Now），这样冷却期能被测试钉死。
func Decide(p QualityPolicy, v QualityVerdict, prev QualityStateRow, now time.Time) QualityDecision {
	d := QualityDecision{Verdict: v, Round: prev.Round}

	if !v.Decided {
		// 1) 未判定：保持状态不变。注意这里**不重置 state_since**，
		//    否则一段样本不足的窗口会把"已经超了 3 小时"这个事实抹掉。
		d.Action = QualityActionNone
		d.Reason = v.Reason + "；本轮不改变告警状态"
		return d
	}

	switch {
	case v.Breaching && prev.State != QualityAlerting:
		// 2) 正常 → 超阈值，立刻告警
		d.Action = QualityActionNotify
		d.Round = prev.Round + 1
		d.Reason = v.Reason + "；首次越界，立即告警"

	case v.Breaching && prev.State == QualityAlerting:
		// 3) 持续超阈值：按冷却期决定要不要再提醒
		d.Action = QualityActionNone
		if p.Cooldown <= 0 {
			d.Reason = "仍在超阈值，本规则配置为只在首次越界时告警"
			return d
		}
		if prev.NotifiedAt == nil {
			// 状态是 alerting 但从没通知过（人工改过库、或升级前的遗留状态）。
			// 补发一次，而不是等到下一个冷却周期 —— 一直超阈值却从没叫过人是
			// 最坏的一种：页面红着，通知里一个字都没有。
			d.Action = QualityActionNotify
			d.Round = prev.Round + 1
			d.Reason = "仍在超阈值且此轮从未通知过，补发一次"
			return d
		}
		next := prev.NotifiedAt.Add(p.Cooldown)
		if now.Before(next) {
			d.Reason = fmt.Sprintf("仍在超阈值，距下次提醒 %s", humanizeUntil(next.Sub(now)))
			return d
		}
		d.Action = QualityActionNotify
		d.Round = prev.Round + 1
		d.Reason = "仍在超阈值，冷却期已到，再提醒一次"

	case !v.Breaching && prev.State == QualityAlerting:
		// 4) 超阈值 → 正常，发恢复
		d.Action = QualityActionRecover
		d.Reason = v.Reason + "；已从超阈值恢复"

	default:
		// ok → ok（或首次运行且正常）：不打扰
		d.Action = QualityActionNone
		d.Reason = v.Reason + "；无需通知"
	}
	return d
}

// humanizeUntil 把"还有多久"说成人话。
//
// 直接打印 5h59m22.4s 对运维没有意义 —— 他想知道的是"下一次什么时候会再响"，
// 粒度到分钟就够，再细只会让人误以为冷却期是精确到秒的承诺。
func humanizeUntil(d time.Duration) string {
	if d <= 0 {
		return "不到 1 分钟"
	}
	if d < time.Minute {
		return "不到 1 分钟"
	}
	if d < time.Hour {
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	}
	h := int(d.Hours())
	m := int(d.Minutes()) - h*60
	if m == 0 {
		return fmt.Sprintf("%d 小时", h)
	}
	return fmt.Sprintf("%d 小时 %d 分钟", h, m)
}
