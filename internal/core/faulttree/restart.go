package faulttree

// 重启类告警的分档（PRD 02 · E5 / US-501），以及事件型告警的规则判据（US-503）。
//
// 为什么不在规则里配：漏配就只能靠默认值，又回到"每个 Pod 重启都建单"。
// 所以平台按「同一实例在事件窗内的重启次数」自动分档。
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

// EventWindow 是**事件型告警唯一的窗口**（US-204 / US-501 / US-503）。
//
// 一个常量承担两件事，是因为它们本来就是同一件事：
//
//	① 重启分档的计数窗：窗口内触发 N 次 → 判 evidence / ticket / ticket+S1
//	② 事件型告警的实例聚合窗：点事件没有持续状态，"这条重启与那条重启算不算
//	   同一次故障"只能靠一个时间窗回答（US-503）
//
// 2026-12-10 用户拍板「合并为一个窗口」：分档与聚合**不各给一个值**。
// 分开写必然出现"实例把两次重启聚成一件事，分档只数到其中一次"（或反过来），
// 而两处代码单看都对 —— 这正是本项目反复踩的那类缺陷。
//
// 取值 20 分钟（PRD 05 §六.4 建议区间 15~30 的中位）。两端都会出问题：
//
//	5 分钟   一次滚动发布引起的连续重启被拆成几十个实例
//	60 分钟  上午的抖动和下午的真故障混成一个实例（US-503 要解决的就是它）
//
// ⚠️ 它同时是"重启时间分布"的默认展示窗口：超过这个窗口的"分布"对分档没有
// 意义。所以 RestartView.WindowSeconds 与只读说明页也引用它 —— 页面上的数字
// 与判定用的数字必须由同一个常量派生，否则会出现"页面写 5 分钟、实际按 20 分钟判"。
//
// 2026-12-10 之前它叫 RestartWindow（5 分钟），只用于重启分档；改名与改值
// 是因为它同时管上了事件型实例聚合（US-503）。
const EventWindow = 20 * time.Minute

// RestartDecision 是重启类的分诊结论。
type RestartDecision struct {
	Notify   Notify
	Severity string // "" = 用规则的严重度；有值 = 平台建议覆盖
	Reason   string
}

// RestartNotify 按事件窗内的重启次数与 OOM 连续次数给出分诊级别。
//
// ⚠️ 这里**不写窗口时长**（不说"5 分钟内"而说"事件窗内"）：窗口是
// EventWindow 一个常量的事，把它的值抄进文案就是第二处定义 ——
// 改窗口时漏改文案，页面会写"5 分钟内超过 10 次被判 S1"而实际按 20 分钟数。
// 调用方（ticket.applyRestartTier）负责把真实窗口拼进理由。
func RestartNotify(restarts int, oomStreak int) RestartDecision {
	switch {
	case oomStreak >= 3:
		return RestartDecision{
			Notify:   NotifyTicket,
			Severity: "S1",
			Reason:   "连续 3 次 OOMKilled：多半是内存上限配错或泄漏，立刻叫人",
		}
	case restarts > 10:
		return RestartDecision{
			Notify:   NotifyTicket,
			Severity: "S1",
			Reason:   "事件窗内重启超过 10 次：不是抖动，立刻叫人",
		}
	case restarts >= 4:
		return RestartDecision{
			Notify: NotifyTicket,
			Reason: "反复重启：建单，按规则严重度叫不叫人",
		}
	case restarts >= 1:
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
//
// ⚠️ 这个判据**只用于分档**（"1~3 次算偶发重启"）。它不用于实例聚合 ——
// 聚合用的是 IsEventRule（见下），两者是包含关系而不是同一件事。
func IsRestartRule(rule string) bool {
	switch {
	case containsAny(rule, "重启", "Restart", "restart", "OOM", "oom"):
		return true
	}
	return false
}

// IsEventRule 判断一条规则名是不是**事件型**（点事件，没有持续状态）。
//
// US-503 的落点：事件型告警在实例聚合时要用 EventWindow（20 分钟），
// 而不是状态型那套 2 小时的 DefaultWindow。后者对点事件太宽 ——
// 上午一次抖动与下午一次真故障会被聚成同一个实例（US-503 的原话）。
//
// 判据仍然只能按规则名，因为 **AlertEvent 里没有规则表达式**
// （只有 Fingerprint/RuleName/RuleID/... 见 ticket.AlertEvent），
// 分诊路径拿不到 `increase(...)` 这类表达式，无从按表达式判。
//
// ⚠️ **必须包含 IsRestartRule 的整个集合**，再加点事件的其他形态。
// 分开维护两份名单会出现"这条算重启类（要分档）但不算事件型（按 2 小时聚合）"，
// 于是同一批重启告警在分档与聚合上用了两个窗口 —— 而 EventWindow 存在的
// 全部意义就是它们必须一致。下面的实现**直接复用 IsRestartRule**，
// 而不是把关键词再抄一遍：抄一遍就等于留了一处会漂移的第二实现。
func IsEventRule(rule string) bool {
	if IsRestartRule(rule) {
		return true
	}
	// 其余点事件：容器反复退出、探针失败、节点 NotReady 这类"一下就过去"的形态。
	// 它们同样没有持续状态，用 2 小时窗聚合会把不相干的多次事件串成一件。
	return containsAny(rule,
		"CrashLoop", "crashloop", "CrashLoopBackOff",
		"探针", "Probe", "probe",
		"OOMKilled", "Evicted", "evicted",
	)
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
// 窗口端点由调用方给（分档与展示都传 EventWindow 派生的区间），但
// **"怎么算落在窗口内"只在这里实现一次** —— 各写一遍必然出现
// "页面显示 7 次、却按别的口径判了 S1"，而两处代码单看都对。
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
