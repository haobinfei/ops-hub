package ticket

// 重启类告警的只读汇总（PRD 02 · US-204）。
//
// 为什么读侧也走"从事件表派生"而不是读一个计数列：分档（`applyRestartTier`）
// 和页面展示必须**数同一批行**。如果写入侧累加了一个 `restart_count` 列、
// 读侧却查事件表，两边的窗口定义迟早分叉 —— 页面会显示"7 次"而分档按另一个
// 数判了 S1，且两处代码单看都对。事件表是这件事唯一的事实来源（引擎边沿触发，
// 每条 firing 对应一次真实的"起来了"）。
//
// ⚠️ 依赖前提：core_alert_events **没有保留期**（全库无任何清理该表的代码）。
// 若将来加了保留期，[from, to) 之外的窗口查不到是对的，但"整次故障的重启次数"
// 会随清理静默缩水 —— 那时必须让页面显式标注"仅统计近 N 天"，而不是让它
// 悄悄变小。在 `restartEventsSince` 的注释里也留了同样的提醒。

import (
	"context"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/faulttree"
)

// RestartView 是下发给页面的重启汇总（JSON 直接可用）。
//
// Count 与 MaxValue 分开：[Count] 是触发条数（稳定口径，分档用它），
// [MaxValue] 是窗口内最大的触发值（`increase([5m])` 类规则里它就是次数，
// 而 `restarts_total > 0` 类规则里它是**累计计数器**）。合成一个数会撒谎。
type RestartView struct {
	Count int `json:"count"`
	// OOMCount 是窗口内 OOM 类规则的触发次数（OOMStreak 的近似，见 faulttree）。
	OOMCount int `json:"oom_count,omitempty"`
	// WindowSeconds 是统计窗口。必须下发：页面要写明"最近 N 分钟"，
	// 不写的话"7 次"会被读成"整个故障期间 7 次"。
	WindowSeconds int `json:"window_seconds"`
	// Scope 说明这批事件是"这张单的"还是"这个实例下所有单的"。
	//
	// 为什么显式下发而不是让前端知道自己在哪个页面：同一份 RestartView 被
	// 工单详情与实例详情共用，前端自己推断"我这是实例页所以是全量"，
	// 一旦接口复用场景变了就会静默说错。由产生数据的这一侧标明，只能对一次。
	Scope string `json:"scope"` // ticket | incident
	// MaxValue 窗口内最大触发值，仅作量级展示。
	MaxValue float64 `json:"max_value,omitempty"`
	// IntervalSeconds 是相邻两次触发间隔（升序，长度 = Count-1，截断到
	// MaxEvents 条明细）。前端画刻度直接用，不要在页面上重算一遍
	// —— 差一逻辑埋在渲染里就没测试能钉住。
	IntervalSeconds []int `json:"interval_seconds,omitempty"`
	// Tier / Severity / Reason 是"按**当前**窗口重算，平台会怎么分档"。
	//
	// ⚠️ 这是读时重算，不是建单那一刻的判定（那时的次数已经过去了）。
	// 页面上必须写成"按当前窗口"，写成"当时的判定"就是撒谎。
	// 重算走的是同一个纯函数 faulttree.RestartNotify，没有第二套阈值。
	Tier     string `json:"tier"`
	Severity string `json:"severity,omitempty"`
	Reason   string `json:"reason"`
	// LastAt 是窗口内最近一次触发的时刻。页面用它说明"最后一次多久前"。
	LastAt *time.Time `json:"last_at,omitempty"`
	// Truncated 表示明细被截断（Count 仍是准的）。
	Truncated bool `json:"truncated,omitempty"`
}

// RestartSummary 汇总该 fingerprint 在分档窗口内的重启触发。
//
// 第二条返回值为 false 表示"这条告警不是重启类"或"窗口内没有触发" ——
// 两种都不该在页面上渲染那块内容（渲染一个"0 次"会让人以为查过了、确实没重启，
// 而真相可能是这条规则根本不是重启类）。
func (s *Store) RestartSummary(ctx context.Context, fingerprint, ruleName string) (RestartView, bool, error) {
	if !faulttree.IsRestartRule(ruleName) {
		return RestartView{}, false, nil
	}
	st, err := s.restartEventsSince(ctx, fingerprint)
	if err != nil {
		return RestartView{}, false, err
	}
	if st.Count == 0 {
		return RestartView{}, false, nil
	}
	v := restartView(st, "ticket")
	return v, true, nil
}

// IncidentRestartSummary 汇总**该实例下所有工单**牵涉到的重启触发。
//
// 为什么要实例级：US-204 的验收就是"incident 上有重启次数与时间分布" ——
// 一次故障可能带多张单（不同 pod / 不同规则），次数分散在每张单上时，
// 单看任何一张都看不出"这个实例一共重启了多少次"。
//
// 判据仍是 faulttree.IsRestartRule（在 Go 里过滤规则名），**不写进 SQL**：
// "哪些算重启类"只应该有一处实现，写一份 SQL LIKE 就会与 Go 那份漂移，
// 于是分档认、页面不认（或反过来）。
func (s *Store) IncidentRestartSummary(ctx context.Context, incidentID string) (RestartView, bool, error) {
	if incidentID == "" {
		return RestartView{}, false, nil
	}
	since := time.Now().Add(-faulttree.EventWindow)
	// DISTINCT e.id：同一 fingerprint 可能同时挂在多张单上（历史单 + 当前单），
	// 不去重会把同一次重启数成两次 —— 次数直接翻倍，而页面看不出哪里错了。
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT e.id, e.rule_name, e.at, COALESCE(e.value, 0)
		FROM core_alert_events e
		JOIN core_ticket_alerts a ON a.fingerprint = e.fingerprint
		JOIN core_tickets t ON t.id = a.ticket_id
		WHERE t.incident_id = $1::uuid AND e.status = 'firing' AND e.at >= $2
		ORDER BY e.id`, incidentID, since)
	if err != nil {
		return RestartView{}, false, err
	}
	defer rows.Close()
	events := make([]faulttree.RestartEvent, 0, 16)
	for rows.Next() {
		var id int64
		var e faulttree.RestartEvent
		if err := rows.Scan(&id, &e.Rule, &e.At, &e.Value); err != nil {
			return RestartView{}, false, err
		}
		if !faulttree.IsRestartRule(e.Rule) {
			continue
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return RestartView{}, false, err
	}
	// count 另查一次（不带 DISTINCT 的明细可能被规则名过滤掉一部分，
	// 所以直接对过滤后的切片取长度即可 —— 这里没有再打一次库）。
	st := faulttree.SummarizeRestarts(events, since, time.Now(), 0)
	if st.Count == 0 {
		return RestartView{}, false, nil
	}
	return restartView(st, "incident"), true, nil
}

// restartEventsSince 读单个 fingerprint 在分档窗口内的触发事件。
//
// 两次查询是刻意的（count 拿准数、LIMIT 拿明细）：
// 一条疯狂抖动的告警一小时能有上万条，全量拉回来只为了数个数不值得；
// 但 Count 又必须准（它决定分档），所以不能用明细的长度代替。
//
// ⚠️ 这里 `at >= now() - EventWindow` 与分档用的是**同一个常量**。
// 两处各写一个窗口（比如 5 分钟 / 20 分钟），就会出现"页面 7 次、分档按 10 次判"。
func (s *Store) restartEventsSince(ctx context.Context, fingerprint string) (faulttree.RestartStats, error) {
	since := time.Now().Add(-faulttree.EventWindow)
	var n int
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*)::int FROM core_alert_events
		WHERE fingerprint = $1 AND status = 'firing' AND at >= $2`,
		fingerprint, since).Scan(&n); err != nil {
		return faulttree.RestartStats{}, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT rule_name, at, COALESCE(value, 0) FROM core_alert_events
		WHERE fingerprint = $1 AND status = 'firing' AND at >= $2
		ORDER BY at LIMIT $3`, fingerprint, since, restartDetailLimit)
	if err != nil {
		return faulttree.RestartStats{}, err
	}
	defer rows.Close()
	events := make([]faulttree.RestartEvent, 0, n)
	for rows.Next() {
		var e faulttree.RestartEvent
		if err := rows.Scan(&e.Rule, &e.At, &e.Value); err != nil {
			return faulttree.RestartStats{}, err
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return faulttree.RestartStats{}, err
	}
	st := faulttree.SummarizeRestarts(events, since, time.Now(), restartDetailLimit)
	st.Truncated = n > len(events)
	st.Count = n // 明细可能被截断，次数以 count(*) 为准
	return st, nil
}

// restartDetailLimit 是下发到页面的明细条数上限。
//
// 与分档窗口一样，这个数只该有一处定义：页面画刻度、后端截断明细、
// "是否已截断"的标记三者必须一致，否则会出现"页面画了 200 个刻度却说没截断"。
const restartDetailLimit = 200

// restartView 把纯函数结果摊平成 JSON 视图。
//
// 间隔在这里算（而不是让前端算）：前端的 `i - i-1` 没有测试能钉住，
// 差一或倒序都会静默画错。
func restartView(st faulttree.RestartStats, scope string) RestartView {
	v := RestartView{
		Count:         st.Count,
		OOMCount:      st.OOMCount,
		WindowSeconds: int(faulttree.EventWindow.Seconds()),
		Scope:         scope,
		MaxValue:      st.MaxValue,
		Truncated:     st.Truncated,
	}
	if !st.LastAt.IsZero() {
		last := st.LastAt
		v.LastAt = &last
	}
	if len(st.Events) > 1 {
		v.IntervalSeconds = make([]int, 0, len(st.Events)-1)
		for i := 1; i < len(st.Events); i++ {
			v.IntervalSeconds = append(v.IntervalSeconds, int(st.Events[i].Sub(st.Events[i-1]).Seconds()))
		}
	}
	d := faulttree.RestartNotify(st.Count, st.OOMStreak())
	v.Tier = string(d.Notify)
	v.Severity = d.Severity
	v.Reason = d.Reason
	return v
}
