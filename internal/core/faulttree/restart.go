package faulttree

// 重启类告警的分档（PRD 02 · E5 / US-501）。
//
// 为什么不在规则里配：漏配就只能靠默认值，又回到"每个 Pod 重启都建单"。
// 所以平台按「同一实例 5 分钟内的重启次数」自动分档。
//
// 阈值（2026-12-09 拍板）：
//
//	1~3 次        evidence  并入宿主，不建单
//	4~10 次       ticket    建单
//	>10 次 或     ticket    建单，且**严重度 S1**
//	连续 3 次 OOMKilled
//
// 注意最后一档：它不再叫 page，而是"建 S1 单"。因为 page 已从字典里删掉
// （谁能被叫由升级策略决定）—— 需要"立刻叫人"的表达方式是 severity=S1，
// S1 的升级时长默认 5 分钟，等价于立刻叫人，但只有一套机制。

import (
	"sort"
	"time"
)

// RestartWindow 是分档与计数**共用的唯一窗口**（US-204 / US-501）。
//
// 为什么必须共用一个常量：分档说"5 分钟内重启 >10 次 → S1"，
// 而页面上写"最近 5 分钟重启 7 次"。两处各写一个 5 分钟，
// 迟早出现"页面显示 7 次（按 10 分钟数的），却判了 S1"——
// 而两处代码单看都对。窗口只能有一处定义（PRD 05 §六.3 的阈值也是按它写的）。
//
// 它同时是"重启时间分布"的默认展示窗口：超过这个窗口的"分布"对分档没有意义。
const RestartWindow = 5 * time.Minute

// RestartDecision 是重启类的分诊结论。
type RestartDecision struct {
	Notify   Notify
	Severity string // "" = 用规则的严重度；有值 = 平台建议覆盖
	Reason   string
}

// RestartNotify 按重启次数与 OOM 连续次数给出分诊级别。
func RestartNotify(restarts5m int, oomStreak int) RestartDecision {
	switch {
	case oomStreak >= 3:
		return RestartDecision{
			Notify:   NotifyTicket,
			Severity: "S1",
			Reason:   "连续 3 次 OOMKilled：多半是内存上限配错或泄漏，立刻叫人",
		}
	case restarts5m > 10:
		return RestartDecision{
			Notify:   NotifyTicket,
			Severity: "S1",
			Reason:   "5 分钟内重启超过 10 次：不是抖动，立刻叫人",
		}
	case restarts5m >= 4:
		return RestartDecision{
			Notify: NotifyTicket,
			Reason: "反复重启：建单，按规则严重度叫不叫人",
		}
	case restarts5m >= 1:
		return RestartDecision{
			Notify: NotifyEvidence,
			Reason: "偶发重启：并入宿主做证据，不建单",
		}
	default:
		// 0 次本不该告警；真到了这里说明规则写错了，走中间档，别直接叫人
		return RestartDecision{
			Notify: NotifyTicket,
			Reason: "重启次数为 0 但仍触发告警：规则条件可能写错",
		}
	}
}

// IsRestartRule 判断一条规则名是不是重启类。仅按名字粗判：
// 规则作者的命名习惯是唯一可用信号，误判的代价只是分档不生效。
func IsRestartRule(rule string) bool {
	switch {
	case containsAny(rule, "重启", "Restart", "restart", "OOM", "oom"):
		return true
	}
	return false
}

// IsOOMRule 判断一条规则名是不是 OOM 类。分档里"连续 3 次 OOMKilled"要单独认，
// 只判 OOM 而不是"重启"，否则普通重启也会被算成 OOM。
func IsOOMRule(rule string) bool {
	return containsAny(rule, "OOM", "oom", "OOMKilled", "内存溢出")
}

// RestartEvent 是统计/分档需要的一条触发事件（由调用方从 core_alert_events 读出）。
//
// 只有三个字段是刻意的：事件表里**没有**容器终止原因，也没有规则的表达式，
// 所以"这次到底是 OOMKilled 还是探针重启""value 是增量还是计数器"
// 在分诊这一层无法判断 —— 统计口径必须建立在拿得到的事实上（见下面 SummarizeRestarts）。
type RestartEvent struct {
	Rule  string
	At    time.Time
	Value float64
}

// RestartStats 是一次「重启类事件统计」的结果（US-204）。
//
// Count 与 MaxValue 必须**分开呈现**，不能合成一个"重启次数"：
//
//	Count     引擎边沿触发，每条 firing 对应一次"从来没响到响"—— 稳定的次数口径
//	MaxValue  窗口内报出的最大触发值。`increase(restarts_total[5m])` 类规则里它
//	          就是重启次数；但 `restarts_total > 0` 这类规则的 value 是**累计计数器**
//	          （可能是 37），直接当次数用会把"从没重启过但计数器非零"判成 S1
//
// 所以分档用 Count（口径稳定、不会因规则写法不同而爆炸），MaxValue 只展示给
// 人看量级。把两者混成一个数，就是在指标上撒谎。
type RestartStats struct {
	Count    int
	OOMCount int
	MaxValue float64
	FirstAt  time.Time
	LastAt   time.Time
	// MaxGap 是相邻两次触发的最长间隔：一眼看出是"密集爆发"还是"零星复发"。
	MaxGap time.Duration
	// Events 是窗口内的触发时刻（升序，最多 maxEvents 条）。
	Events []time.Time
	// Truncated 表示 Events 被截断过。截断必须显式标出来：
	// 否则页面上"画了 50 个刻度"会被读成"只重启了 50 次"，而实际可能是 500 次。
	Truncated bool
}

// OOMStreak 是喂给 RestartNotify 的 OOM 输入。
//
// ⚠️ **这是近似**：PRD 的原文是"连续 3 次 OOMKilled"，而事件流里没有容器终止原因，
// 只能数"窗口内 OOM 类规则的触发次数"。重启类几乎都是连续发生的，
// 所以"窗口内 ≥3 次"与"连续 3 次"在大多数情况下等价；
// 真正要精确判断必须查监控里的 terminated_reason（那是 RCA 的活，
// 见 rca/preflight.go 的同名查询），不在分诊路径上做第二次。
func (s RestartStats) OOMStreak() int { return s.OOMCount }

// SummarizeRestarts 汇总 [from, to) 内的重启类触发事件。
//
// 窗口过滤放在这个纯函数里而不是 SQL：分档（RestartWindow）与页面展示
// （整次故障的生命周期）用的是**两个不同的窗口**，而"怎么算一个窗口"
// 只应该有一处实现 —— 各写一遍必然出现"页面显示 7 次、却按别的窗口判了 S1"。
//
// maxEvents<=0 表示不过滤 Events 条数（只在调用方已 LIMIT 时使用）。
func SummarizeRestarts(events []RestartEvent, from, to time.Time, maxEvents int) RestartStats {
	var st RestartStats
	var prev time.Time
	for _, e := range events {
		// 边界取 [from, to)：to 是"现在"，用闭区间会把未来时间戳（时钟漂移）
		// 也算进来；from 取闭区间是为了不丢正好落在窗口起点那一条。
		if e.At.Before(from) || !e.At.Before(to) {
			continue
		}
		st.Count++
		if IsOOMRule(e.Rule) {
			st.OOMCount++
		}
		if e.Value > st.MaxValue {
			st.MaxValue = e.Value
		}
		if st.FirstAt.IsZero() || e.At.Before(st.FirstAt) {
			st.FirstAt = e.At
		}
		if e.At.After(st.LastAt) {
			st.LastAt = e.At
		}
		if !prev.IsZero() {
			if gap := e.At.Sub(prev); gap > st.MaxGap {
				st.MaxGap = gap
			}
		}
		prev = e.At
		if maxEvents > 0 && len(st.Events) >= maxEvents {
			st.Truncated = true
			continue
		}
		st.Events = append(st.Events, e.At)
	}
	// Events 按输入顺序追加即可保证升序 —— 但只在我们**没有**跳过早于 prev 的元素时
	// 才成立（上面的 continue 不改变相对顺序），所以这里显式排一次以防调用方
	// 传进来的切片本身是乱序的。次数少（一条告警一屏），开销可忽略。
	sort.Slice(st.Events, func(i, j int) bool { return st.Events[i].Before(st.Events[j]) })
	return st
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) == 0 {
			continue
		}
		if len(sub) <= len(s) && indexOf(s, sub) >= 0 {
			return true
		}
	}
	return false
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
