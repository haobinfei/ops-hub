package core

// 数据质量阈值告警的调度与落库（US-205 的「触发」那一半）。
//
// 判定逻辑在 quality_alert.go（纯函数），这个文件只做三件事：
//   ① 每轮扫描：读配置、量当前值、判定、发通知
//   ② 读写状态表（core_quality_alert_state）
//   ③ 组装通知内容
//
// 量值这一步**刻意复用 computeAlertMetrics**，不另写一副 SQL：
// 页面上的 missing_dim_rate 和触发告警的那个数必须是同一个数。
// 若各写一份，某天有人改了聚合口径（比如分母从"触发事件"改成"全部事件"），
// 就会出现"页面 25%、阈值 20%、但不告警"—— 这种不一致最难查，
// 因为两边的代码单看都是对的。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/notify"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
	"github.com/jackc/pgx/v5"
)

// qualityAlertTick 扫描间隔。
//
// 比升级扫描（30s）粗得多，因为这条告警的粒度是「7 天窗口的比例」——
// 那个数字每分钟最多动一点点，扫得勤只是白查库（computeAlertMetrics
// 要扫整个窗口的告警事件与工单，不是一次索引查询）。
// 10 分钟意味着：越界后最迟 10 分钟内被告警，对"标签缺失"这种天级的
// 问题完全够用；而冷却期是小时级的，不会因为扫描变勤就多发。
const qualityAlertTick = 10 * time.Minute

func (s *Server) startQualityAlertSweep(ctx context.Context) {
	if s.notifier == nil {
		// 没有通知渠道（本地开发）时仍然扫 —— 但只写状态、不发。
		// 直接 return 的话，本地跑起来永远看不到状态变化，
		// "阈值告警"这个功能在本地就等于不存在。
		go s.qualityAlertLoop(ctx, false)
		return
	}
	go s.qualityAlertLoop(ctx, true)
}

func (s *Server) qualityAlertLoop(ctx context.Context, dispatch bool) {
	t := time.NewTicker(qualityAlertTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.sweepQualityAlerts(ctx, dispatch)
	}
}

// sweepQualityAlerts 扫一轮。
//
// dispatch=false 时只更新状态与页面结论、不发通知（本地开发）。
func (s *Server) sweepQualityAlerts(ctx context.Context, dispatch bool) {
	if s.db == nil {
		return
	}
	policies, err := s.qualityPolicies(ctx)
	if err != nil {
		// 配置读不到**不能**静默跳过：那会让"阈值告警停了"看起来像
		// "一切正常"。记 error 级别，下一轮接着试。
		logx.Ctx(ctx).Error("读取数据质量告警配置失败，本轮跳过", "err", err)
		return
	}
	if len(policies) == 0 {
		return
	}

	now := time.Now()
	for _, p := range policies {
		value, events, err := s.qualityMeasure(ctx, p)
		if err != nil {
			logx.Ctx(ctx).Error("测量数据质量指标失败", "err", err, "metric", p.Metric)
			continue
		}
		v := Classify(p, value, events)
		prev, err := s.qualityState(ctx, p.Metric)
		if err != nil {
			logx.Ctx(ctx).Error("读取数据质量告警状态失败", "err", err, "metric", p.Metric)
			continue
		}
		d := Decide(p, v, prev, now)

		if d.Action == QualityActionNotify && dispatch {
			// 先发后落库：发失败就不落库，下一轮会重试。
			// 反过来（先落库再发）一旦发送失败，这一轮就永远丢了 ——
			// 状态已经推进到"通知过了"，冷却期会把它挡住。
			ok := s.notifyQuality(ctx, p, d, false)
			if !ok {
				logx.Ctx(ctx).Error("数据质量告警发送失败，本轮不推进状态", "metric", p.Metric)
				continue
			}
		}
		if d.Action == QualityActionRecover && dispatch {
			ok := s.notifyQuality(ctx, p, d, true)
			if !ok {
				logx.Ctx(ctx).Error("数据质量恢复通知发送失败，本轮不推进状态", "metric", p.Metric)
				continue
			}
		}

		next := prev
		switch d.Action {
		case QualityActionNotify:
			next = QualityStateRow{State: QualityAlerting, Since: now, Round: d.Round, NotifiedAt: &now}
			// 已经在 alerting 的再提醒：**不重置 state_since** ——
			// 那个时间是"这个问题从什么时候开始超阈值的"，
			// 每次提醒都重置的话，"超了 6 小时了"会永远显示成"刚超"。
			if prev.State == QualityAlerting {
				next.Since = prev.Since
			}
		case QualityActionRecover:
			next = QualityStateRow{State: QualityOK, Since: now, Round: prev.Round}
		case QualityActionNone:
			// 未判定时保持状态（只更新观测值）；判定为正常且本来也正常时
			// 状态不变。两种情况都不改 state / round / notified_at。
			next = prev
			if prev.State != QualityAlerting && v.Decided {
				next.State = QualityOK
			}
		}
		if err := s.saveQualityState(ctx, p.Metric, next, v, now); err != nil {
			logx.Ctx(ctx).Error("保存数据质量告警状态失败", "err", err, "metric", p.Metric)
			continue
		}
		if d.Action != QualityActionNone {
			logx.Ctx(ctx).Info("数据质量告警状态变化", "metric", p.Metric,
				"action", string(d.Action), "state", string(next.State),
				"value", value, "events", events, "round", next.Round, "why", d.Reason)
		}
	}
}

// qualityMeasure 量一个指标当前的值与样本数。
//
// 走 computeAlertMetrics（不是缓存版 alertMetrics）：sweep 的判定不能被
// 2 分钟的缓存滞后影响 —— 缓存是给页面省查询的，判定要的是当前值。
func (s *Server) qualityMeasure(ctx context.Context, p QualityPolicy) (float64, int, error) {
	switch p.Metric {
	case MetricMissingDimRate:
		m, err := s.computeAlertMetrics(ctx, p.WindowDays)
		if err != nil {
			return 0, 0, err
		}
		return m.Health.MissingDimRate, m.Funnel.AlertEvents, nil
	default:
		// 未知指标：**报错而不是当 0** —— 当 0 会让它永远"正常"，
		// 而配置表里多了一行却什么都没发生，是最难发现的一种失效。
		return 0, 0, fmt.Errorf("未知的数据质量指标 %q", p.Metric)
	}
}

// qualityPolicies 读配置；表为空或读不到时用代码兜底。
//
// 兜底而不是报错的理由：配置表被清空（误操作、迁移失败）时，
// 剩下一个"永远不告警"的状态 —— 那正是 US-205 要消除的东西。
// 用兜底值继续跑，至少行为是可预期的。
func (s *Server) qualityPolicies(ctx context.Context) ([]QualityPolicy, error) {
	if s.db == nil {
		return []QualityPolicy{DefaultQualityPolicy(MetricMissingDimRate)}, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT metric, enabled, threshold, min_events, window_days, cooldown_seconds,
		       note, to_char(updated_at, 'YYYY-MM-DD HH24:MI'), updated_by
		FROM core_quality_alert_policy ORDER BY metric`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QualityPolicy
	for rows.Next() {
		var p QualityPolicy
		var metric string
		var cooldownSecs int
		var threshold float64
		if err := rows.Scan(&metric, &p.Enabled, &threshold, &p.MinEvents,
			&p.WindowDays, &cooldownSecs, &p.Note, &p.UpdatedAt, &p.UpdatedBy); err != nil {
			return nil, err
		}
		p.Metric = QualityMetric(metric)
		p.Threshold = threshold
		p.Cooldown = time.Duration(cooldownSecs) * time.Second
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return []QualityPolicy{DefaultQualityPolicy(MetricMissingDimRate)}, nil
	}
	return out, nil
}

// qualityState 读某个指标的上轮状态；没有记录时返回"全新、正常"。
func (s *Server) qualityState(ctx context.Context, metric QualityMetric) (QualityStateRow, error) {
	var r QualityStateRow
	var state string
	err := s.db.QueryRow(ctx, `
		SELECT state, state_since, round, notified_at
		FROM core_quality_alert_state WHERE metric = $1`, string(metric)).
		Scan(&state, &r.Since, &r.Round, &r.NotifiedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// 没有记录 = 第一次跑：状态取 ok、round 取 0。
			// round 从 0 开始（而不是 1）是有意的：0 表示"还没带过轮次"，
			// 而 dedupKey 只在 Round>0 时把轮次拼进去 —— 这样首次越界
			// （round=1）与历史键不会冲突，也不会让空轮次的键出现。
			return QualityStateRow{State: QualityOK, Round: 0}, nil
		}
		return r, err
	}
	r.State = QualityState(state)
	return r, nil
}

// saveQualityState 落库。**只由 sweep 写** —— 与配置分表就是为了不让
// 这里每 10 分钟一次的 UPDATE 覆盖掉运维填的 updated_by。
func (s *Server) saveQualityState(ctx context.Context, metric QualityMetric, r QualityStateRow, v QualityVerdict, now time.Time) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO core_quality_alert_state
		    (metric, state, state_since, last_value, last_events, round, notified_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (metric) DO UPDATE SET
		    state = EXCLUDED.state,
		    state_since = EXCLUDED.state_since,
		    last_value = EXCLUDED.last_value,
		    last_events = EXCLUDED.last_events,
		    round = EXCLUDED.round,
		    notified_at = EXCLUDED.notified_at,
		    updated_at = EXCLUDED.updated_at`,
		string(metric), string(r.State), r.Since, v.Value, v.Events, r.Round, r.NotifiedAt, now)
	return err
}

// notifyQuality 发一条数据质量告警 / 恢复。返回是否成功送达。
//
// 接收面是**一线值班**（RoleOncall）：标签规范是运维的事，
// 研发收到也无从下手。Dispatch 里 allowPhone=false —— 这不是火警。
func (s *Server) notifyQuality(ctx context.Context, p QualityPolicy, d QualityDecision, recover bool) bool {
	kind := notify.KindQualityAlert
	if recover {
		kind = notify.KindQualityRecover
	}
	ev := notify.Event{
		RootID:   string(p.Metric),
		RootName: d.Verdict.Reason,
		Kind:     kind,
		// Severity 刻意留空：这不是一次"故障"，给 S1/S2 会让卡片变红，
		// 而红卡片在这套系统里意味着"有实例在烧"。给一个假的严重度
		// 会让电话/升级策略也把它算进去 —— 那是更坏的连锁。
		At:    time.Now(),
		URL:   s.qualityAlertURL(),
		Round: d.Round,
	}
	if s.notifier == nil {
		return false
	}
	recips := s.notifyRecipients(ctx)
	res, err := s.notifier.Dispatch(ctx, ev, recips)
	if err != nil {
		logx.Ctx(ctx).Error("发送数据质量通知失败", "err", err, "metric", p.Metric)
		return false
	}
	// Sent=0 且 Skipped=0 说明没有匹配的接收者（渠道没配）——
	// 也算失败，否则状态会推进到"通知过了"，而实际上没人收到。
	if res.Sent == 0 && res.Skipped == 0 {
		logx.Ctx(ctx).Warn("数据质量通知没有任何接收者（渠道可能未配置）", "metric", p.Metric)
		return false
	}
	// Sent=0 但 Skipped>0：本轮的去重键已存在（重试或并发），
	// 视为已送达 —— 这是幂等，不是失败。
	return true
}

// qualityAlertURL 拼数据质量告警的落点：告警页的「降噪漏斗」卡片，
// 维度缺失率就在那里。
//
// 为什么不指向某个实例：这条告警没有实例（见 notify.KindQualityAlert 的注释）。
// 给一个"查看故障实例"的按钮会让人在实例列表里白找一圈 ——
// 而找不到之后，下一次通知就不会有人点了。
//
// 段名是 `/alert/active`（告警页默认子页）：缺失率在首屏的漏斗卡里，
// 不用再点一层。用 `/alert` 也行（会落到默认子页），但显式写出来
// 是为了让读代码的人知道这个链接指向哪个子页。
func (s *Server) qualityAlertURL() string {
	base := trimRightSlash(s.cfg.NotifyBaseURL)
	if base == "" {
		return ""
	}
	return base + "/#/alert/active"
}

// trimRightSlash 去掉末尾斜杠；与 notify_send.go 里的拼接口径一致。
func trimRightSlash(s string) string {
	return strings.TrimRight(strings.TrimSpace(s), "/")
}

// QualityStatus 是下发给页面的派生结论（PRD 02 §0 #11：后端算出结论、前端只显示）。
//
// 页面**不得**自己拿 last_value 与 threshold 比：那样就有两份判据，
// 而它们迟早会不一致（>= 与 >、比值的分子分母不同），
// 结果就是"页面显示正常、通知却说超了"。
type QualityStatus struct {
	Metric  string  `json:"metric"`
	Label   string  `json:"label"`
	State   string  `json:"state"`
	Reason  string  `json:"reason"`
	Decided bool    `json:"decided"`
	Value   float64 `json:"value"`
	Events  int     `json:"last_events"`
	// 下面这些是配置与状态，页面用来显示"阈值是多少、从什么时候开始的"。
	Breaching   bool     `json:"breaching"`
	Threshold   float64  `json:"threshold"`
	MinEvents   int      `json:"min_events"`
	WindowDays  int      `json:"window_days"`
	CooldownSec int      `json:"cooldown_seconds"`
	Enabled     bool     `json:"enabled"`
	StateSince  string   `json:"state_since,omitempty"`
	Round       int      `json:"round"`
	NotifiedAt  string   `json:"notified_at,omitempty"`
	AlertedEver bool     `json:"alerted_ever"`
	Notes       []string `json:"notes,omitempty"`
}

// qualityStatus 组装页面要的结论。与 sweep 用**同一个** Classify。
//
// 这里量的是 alertMetrics 的缓存值，sweep 量的是实时值：两者最多差 2 分钟，
// 而窗口是 7 天 —— 对展示没有影响。真正重要的「是否已告警」来自状态表，
// 那张表只有 sweep 写，不会被这里污染。
func (s *Server) qualityStatus(ctx context.Context, m *AlertMetrics) []QualityStatus {
	if s.db == nil {
		return nil
	}
	policies, err := s.qualityPolicies(ctx)
	if err != nil {
		logx.Ctx(ctx).Warn("读取数据质量告警配置失败，页面不显示结论", "err", err)
		return nil
	}
	out := make([]QualityStatus, 0, len(policies))
	for _, p := range policies {
		value, events := qualityValueFromMetrics(p.Metric, m)
		v := Classify(p, value, events)
		st, _ := s.qualityState(ctx, p.Metric)

		// 页面上的 state 用**状态表**的值（那是"平台是否在告警"），
		// 而不是 Classify 的瞬时结论。两者会不同的场景很具体：
		// 值已降到阈值内，但 sweep 还没跑到（最多 10 分钟），
		// 此时"页面显示已恢复、但告警确实还在生效中" —— 这么说才是事实。
		state := string(st.State)
		reason := v.Reason
		if v.State == QualityDisabled {
			state = string(QualityDisabled)
		}
		if !v.Decided && state == string(QualityAlerting) {
			reason = v.Reason + "（上一次判定是超阈值，尚未恢复）"
		}
		qs := QualityStatus{
			Metric: string(p.Metric), Label: qualityMetricLabel(p.Metric),
			State: state, Reason: reason, Decided: v.Decided,
			Value: v.Value, Events: v.Events,
			Breaching: v.Breaching, Threshold: p.Threshold, MinEvents: p.MinEvents,
			WindowDays: p.WindowDays, CooldownSec: int(p.Cooldown.Seconds()),
			Enabled: p.Enabled, Round: st.Round, AlertedEver: st.Round > 0 || st.NotifiedAt != nil,
		}
		if !st.Since.IsZero() {
			qs.StateSince = st.Since.Format("2006-01-02 15:04:05")
		}
		if st.NotifiedAt != nil {
			qs.NotifiedAt = st.NotifiedAt.Format("2006-01-02 15:04:05")
		}
		out = append(out, qs)
	}
	return out
}

// qualityValueFromMetrics 从度量结果里取某个指标的值与样本数（口径唯一）。
func qualityValueFromMetrics(metric QualityMetric, m *AlertMetrics) (float64, int) {
	if m == nil {
		return 0, 0
	}
	switch metric {
	case MetricMissingDimRate:
		return m.Health.MissingDimRate, m.Funnel.AlertEvents
	default:
		return 0, 0
	}
}

// qualityMetricLabel 是给页面看的中文名。
func qualityMetricLabel(metric QualityMetric) string {
	switch metric {
	case MetricMissingDimRate:
		return "维度缺失率（缺 cluster）"
	default:
		return string(metric)
	}
}
