package core

// 数据质量阈值告警的测试（US-205）。
//
// 这组测试的重点不是"函数返回了什么"，而是**四种真实故障**：
//
//	样本门失效     → 3 条事件缺 1 条就报红，三天内被全员静音
//	冷却期失效     → 每 30 秒扫一次就发一次，告警轰炸
//	冷却期没生效   → 冷却到点后的再提醒被去重表永久挡掉，再也不会响
//	恢复判定失效   → 超阈值 → 样本不足 被当成"已恢复"，同一天收到两种相反通知
//
// 每一条都在下面的用例里有名字。改了实现之后，只要这四条还在，
// 就不会出现"看着一切正常、其实从来不响"的情况。

import (
	"strings"
	"testing"
	"time"
)

func okPolicy() QualityPolicy {
	return QualityPolicy{
		Metric: MetricMissingDimRate, Enabled: true,
		Threshold: 0.20, MinEvents: 20, WindowDays: 7, Cooldown: 6 * time.Hour,
	}
}

// ---------- Classify：这一刻的事实 ----------

func TestClassifyDisabledDoesNotJudge(t *testing.T) {
	p := okPolicy()
	p.Enabled = false
	v := Classify(p, 0.95, 1000)
	if v.Decided {
		t.Fatalf("规则关闭时必须记为「未判定」，否则调用方会拿它去改状态")
	}
	if v.Breaching {
		t.Fatalf("规则关闭不该给出越界结论，实际 Breaching=%v", v.Breaching)
	}
	if v.State != QualityDisabled {
		t.Fatalf("state = %q，期望 %q", v.State, QualityDisabled)
	}
	if !strings.Contains(v.Reason, "关闭") {
		t.Fatalf("原因要说清是「关闭」导致的未判定，实际 %q", v.Reason)
	}
}

func TestClassifyNoSamples(t *testing.T) {
	v := Classify(okPolicy(), 0, 0)
	if v.Decided || v.Breaching {
		t.Fatalf("零样本时必须判定为未判定，实际 %+v", v)
	}
	if v.State != QualityNoSamples {
		t.Fatalf("state = %q，期望 %q", v.State, QualityNoSamples)
	}
	// 零样本时 value 是 0，**不能**因此得出"正常"的结论：
	// 0 样本下的 0% 是"不知道"，不是"很好"。
	if v.State == QualityOK {
		t.Fatalf("零样本绝不能报成 ok")
	}
}

// TestClassifySampleGateIsThePoint 是四条故障里的第一条。
// 样本门被去掉（或写成 `events == 0`）时，这个用例必须变红。
func TestClassifySampleGateIsThePoint(t *testing.T) {
	v := Classify(okPolicy(), 1.0/3.0, 3) // 3 条事件缺 1 条 = 33%
	if v.Decided {
		t.Fatalf("样本不足（3 < 20）时不该做出判定，否则必然误报。实际 %+v", v)
	}
	if v.State != QualityTooFewData {
		t.Fatalf("state = %q，期望 %q", v.State, QualityTooFewData)
	}
	// 原因里必须带上实际样本数和门槛，否则运维看到"数据不足"也不知道差多少
	if !strings.Contains(v.Reason, "3") || !strings.Contains(v.Reason, "20") {
		t.Fatalf("原因要说明实际样本数与门槛，实际 %q", v.Reason)
	}
}

func TestClassifyExactlyAtMinEventsJudges(t *testing.T) {
	// 边界：样本数正好等于门槛，应当判定（门槛是"≥"不是">"）
	v := Classify(okPolicy(), 0.5, 20)
	if !v.Decided {
		t.Fatalf("样本数等于门槛时应判定，实际 %+v", v)
	}
	if !v.Breaching {
		t.Fatalf("50%% > 20%% 应判为越界")
	}
}

func TestClassifyThresholdIsExclusive(t *testing.T) {
	p := okPolicy()
	p.MinEvents = 1
	// 正好等于阈值：不算超。「超阈值」比「达到阈值」严格，
	// 否则阈值 0 就会把一切都判成越界。
	if v := Classify(p, 0.20, 100); v.Breaching {
		t.Fatalf("值正好等于阈值时不该算超阈值，实际 %+v", v)
	}
	if v := Classify(p, 0.2001, 100); !v.Breaching {
		t.Fatalf("值超过阈值一点点就该算超阈值，实际 %+v", v)
	}
}

func TestClassifyBreachingIsTheSingleSourceOfTruth(t *testing.T) {
	// Breaching 必须与 State 一致 —— 前端只读 Breaching，
	// 若两者能不一致，页面就会显示"正常"而通知说超了。
	cases := []struct {
		value  float64
		events int
		breach bool
		state  QualityState
	}{
		{0.05, 100, false, QualityOK},
		{0.60, 100, true, QualityAlerting},
		{0.90, 5, false, QualityTooFewData},
		{0, 0, false, QualityNoSamples},
	}
	for _, c := range cases {
		v := Classify(okPolicy(), c.value, c.events)
		if v.Breaching != c.breach {
			t.Errorf("value=%.2f events=%d: Breaching=%v，期望 %v", c.value, c.events, v.Breaching, c.breach)
		}
		if v.State != c.state {
			t.Errorf("value=%.2f events=%d: state=%q，期望 %q", c.value, c.events, v.State, c.state)
		}
	}
}

func TestClassifyCarriesThresholdForDisplay(t *testing.T) {
	// 阈值必须随结论一起下发：页面要显示"超过阈值 20%"，
	// 这个 20 只能来自后端配置，前端不能自己写一个。
	v := Classify(okPolicy(), 0.3, 100)
	if v.Threshold != 0.20 {
		t.Fatalf("Threshold = %v，期望 0.2", v.Threshold)
	}
	if v.MinEvents != 20 {
		t.Fatalf("MinEvents = %v，期望 20", v.MinEvents)
	}
	if v.Events != 100 {
		t.Fatalf("Events = %v，期望 100", v.Events)
	}
}

// ---------- Decide：该不该发通知 ----------

func TestDecideFirstBreachNotifies(t *testing.T) {
	p := okPolicy()
	v := Classify(p, 0.5, 100)
	prev := QualityStateRow{State: QualityOK, Round: 3}
	d := Decide(p, v, prev, time.Now())
	if d.Action != QualityActionNotify {
		t.Fatalf("首次越界必须告警，实际 %q（%s）", d.Action, d.Reason)
	}
	if d.Round != 4 {
		t.Fatalf("轮次应递增为 4，实际 %d —— 轮次不变会让去重表把这次告警当成上一轮的重复", d.Round)
	}
}

// TestDecideNoReAlertWhileCoolingDown 是四条故障里的第二条。
func TestDecideNoReAlertWhileCoolingDown(t *testing.T) {
	p := okPolicy() // 冷却 6 小时
	v := Classify(p, 0.5, 100)
	notified := time.Now().Add(-1 * time.Hour)
	prev := QualityStateRow{State: QualityAlerting, Round: 1, NotifiedAt: &notified}

	d := Decide(p, v, prev, time.Now())
	if d.Action != QualityActionNone {
		t.Fatalf("冷却期内（1h < 6h）不该重复告警，实际 %q", d.Action)
	}
	if d.Round != 1 {
		t.Fatalf("不发通知时轮次不该变，实际 %d", d.Round)
	}
	if !strings.Contains(d.Reason, "下次提醒") {
		t.Fatalf("原因要告诉人下一次什么时候会响，实际 %q", d.Reason)
	}
}

// TestDecideReAlertsAfterCooldownWithNewRound 是四条故障里的第三条。
//
// 这条最容易写错：冷却到点后发通知时若沿用旧轮次，去重键不变，
// core_notify_log 会把这次当成"已经发过"而**静默丢弃** ——
// 从日志上看是 skipped，从通知上看是"再也没响过"。
func TestDecideReAlertsAfterCooldownWithNewRound(t *testing.T) {
	p := okPolicy()
	v := Classify(p, 0.5, 100)
	notified := time.Now().Add(-7 * time.Hour)
	prev := QualityStateRow{State: QualityAlerting, Round: 1, NotifiedAt: &notified}

	d := Decide(p, v, prev, time.Now())
	if d.Action != QualityActionNotify {
		t.Fatalf("冷却期已过（7h > 6h）应再提醒，实际 %q", d.Action)
	}
	if d.Round != 2 {
		t.Fatalf("再提醒必须用**新**轮次 2（否则被去重表永久挡掉），实际 %d", d.Round)
	}
}

func TestDecideCooldownZeroOnlyNotifiesOnce(t *testing.T) {
	p := okPolicy()
	p.Cooldown = 0
	v := Classify(p, 0.5, 100)
	notified := time.Now().Add(-1000 * time.Hour)
	prev := QualityStateRow{State: QualityAlerting, Round: 1, NotifiedAt: &notified}

	d := Decide(p, v, prev, time.Now())
	if d.Action != QualityActionNone {
		t.Fatalf("cooldown=0 表示只在首次越界时告警，实际 %q", d.Action)
	}
	if !strings.Contains(d.Reason, "只在首次越界") {
		t.Fatalf("原因要说清这是配置如此，不是漏发，实际 %q", d.Reason)
	}
}

func TestDecideNotifiesWhenAlertingButNeverNotified(t *testing.T) {
	// 状态是 alerting 但 NotifiedAt 为空（人工改库 / 升级前遗留）：
	// 必须补发。一直超阈值却从没叫过人 = 页面红着、通知里一个字都没有。
	p := okPolicy()
	v := Classify(p, 0.5, 100)
	prev := QualityStateRow{State: QualityAlerting, Round: 0, NotifiedAt: nil}

	d := Decide(p, v, prev, time.Now())
	if d.Action != QualityActionNotify {
		t.Fatalf("alerting 且从未通知过时应补发，实际 %q（%s）", d.Action, d.Reason)
	}
	if d.Round != 1 {
		t.Fatalf("轮次应变为 1，实际 %d", d.Round)
	}
}

// TestDecideRecoversWhenBackToNormal 是四条故障里的第四条的一半。
func TestDecideRecoversWhenBackToNormal(t *testing.T) {
	p := okPolicy()
	v := Classify(p, 0.05, 100)
	prev := QualityStateRow{State: QualityAlerting, Round: 2}
	d := Decide(p, v, prev, time.Now())
	if d.Action != QualityActionRecover {
		t.Fatalf("从超阈值回到正常应发恢复，实际 %q（%s）", d.Action, d.Reason)
	}
	// 恢复不该改动轮次：轮次是"告警轮次"，恢复不属于其中一轮。
	if d.Round != 2 {
		t.Fatalf("恢复不该改轮次，实际 %d", d.Round)
	}
}

// TestDecideRecoverWhenBreachBelowSampleGate 是第四条故障的另一半，也是最阴的一处。
//
// 场景：上一轮超阈值（alerting），这一轮样本掉到门槛以下。
// **不能**因为"这一轮没判定"就发恢复 —— 那是拿"不知道"当"好了"。
func TestDecideKeepsAlertingWhenSamplesDrop(t *testing.T) {
	p := okPolicy()
	v := Classify(p, 0.0, 3) // 样本不足
	if v.Decided {
		t.Fatalf("前置：样本不足应未判定")
	}
	prev := QualityStateRow{State: QualityAlerting, Round: 2, NotifiedAt: ptrTime(time.Now().Add(-time.Hour))}
	d := Decide(p, v, prev, time.Now())
	if d.Action != QualityActionNone {
		t.Fatalf("样本不足时不该发任何通知（尤其不能发恢复），实际 %q", d.Action)
	}
	if !strings.Contains(d.Reason, "不改变告警状态") {
		t.Fatalf("原因要说明本轮不改变状态，实际 %q", d.Reason)
	}
}

func TestDecideDisabledRuleDoesNotRecover(t *testing.T) {
	// 关掉规则时不该发"已恢复"：运维会以为自己关错了东西。
	p := okPolicy()
	p.Enabled = false
	v := Classify(p, 0, 0)
	prev := QualityStateRow{State: QualityAlerting, Round: 1, NotifiedAt: ptrTime(time.Now())}
	d := Decide(p, v, prev, time.Now())
	if d.Action != QualityActionNone {
		t.Fatalf("规则关闭时不该发通知，实际 %q", d.Action)
	}
}

func TestDecideStaysQuietWhenAllGood(t *testing.T) {
	p := okPolicy()
	v := Classify(p, 0.01, 500)
	d := Decide(p, v, QualityStateRow{State: QualityOK, Round: 0}, time.Now())
	if d.Action != QualityActionNone {
		t.Fatalf("一直正常时不该发通知，实际 %q", d.Action)
	}
	if d.Round != 0 {
		t.Fatalf("一直正常时轮次应保持 0，实际 %d", d.Round)
	}
}

// ---------- 辅助函数 ----------

func TestHumanizeUntil(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, "不到 1 分钟"},
		{30 * time.Second, "不到 1 分钟"},
		{5 * time.Minute, "5 分钟"},
		{time.Hour, "1 小时"},
		{3*time.Hour + 20*time.Minute, "3 小时 20 分钟"},
	}
	for _, c := range cases {
		if got := humanizeUntil(c.d); got != c.want {
			t.Errorf("humanizeUntil(%v) = %q，期望 %q", c.d, got, c.want)
		}
	}
}

func TestDefaultQualityPolicyMatchesSeed(t *testing.T) {
	// 兜底值必须与迁移 0049 的种子一致：否则"配置读不到"会表现成
	// "告警行为忽然变了"，而这两件事必须能被区分开。
	p := DefaultQualityPolicy(MetricMissingDimRate)
	if !p.Enabled || p.Threshold != 0.20 || p.MinEvents != 20 ||
		p.WindowDays != 7 || p.Cooldown != 6*time.Hour {
		t.Fatalf("兜底策略与迁移种子不一致：%+v", p)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
