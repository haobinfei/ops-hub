package alertengine

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Metrics 评估器的运行时指标。
//
// 手写 Prometheus 文本格式，不引 prometheus/client_golang：
// 只有 6 个指标，为它拉一棵依赖树不值得。格式就三行（HELP/TYPE/样本），
// 抓取端（vmagent）不关心是谁生成的。
//
// 没有这些指标时的实际后果（部署后第一小时就踩到）：
//   - 看不出"引擎是活着还是卡住了"（进程在、CPU 为 0、日志无输出）
//   - 看不出哪条规则慢（评估耗时只能一条条试）
//   - 看不到失败率（只有零星日志，容易漏）
type Metrics struct {
	evalTotal      atomic.Int64 // 累计执行的规则评估次数
	evalErrors     atomic.Int64 // 累计失败次数
	lastEvalUnix   atomic.Int64 // 最后一次 tick 的 unix 秒（假死检测）
	eventsFiring   atomic.Int64 // 累计发出的 firing 事件
	eventsResolved atomic.Int64 // 累计发出的 resolved 事件
	// 投递失败次数（写库失败）。firing 失败 = 漏报，resolved 失败 = 幽灵告警，
	// 两种都只能靠这个指标发现 —— 日志里那行没人看。
	deliverFailFiring   atomic.Int64
	deliverFailResolved atomic.Int64
	firingSeries        atomic.Int64 // 当前处于 firing 的 series 数（每轮覆盖）
	activeVersion       atomic.Int64 // 当前生效规则版本号（可从副本间比对落后）

	mu         sync.RWMutex
	ruleDur    map[string]float64 // ruleID → 最近一次耗时（秒）
	ruleErr    map[string]int64   // ruleID → 累计失败次数
	ruleSeries map[string]int     // ruleID → 当前活跃 series 数
}

func NewMetrics() *Metrics {
	return &Metrics{
		ruleDur:    map[string]float64{},
		ruleErr:    map[string]int64{},
		ruleSeries: map[string]int{},
	}
}

// ObserveEval 记录一次规则评估。
func (m *Metrics) ObserveEval(ruleID string, d time.Duration, err error) {
	if m == nil {
		return
	}
	m.evalTotal.Add(1)
	if err != nil {
		m.evalErrors.Add(1)
		m.mu.Lock()
		m.ruleErr[ruleID]++
		m.mu.Unlock()
		return
	}
	m.mu.Lock()
	m.ruleDur[ruleID] = d.Seconds()
	m.mu.Unlock()
}

// ObserveEvent 记录一次事件投递。
// ObserveDeliveryFailed 记一次投递失败。
func (m *Metrics) ObserveDeliveryFailed(kind string) {
	if m == nil {
		return
	}
	switch kind {
	case "firing":
		m.deliverFailFiring.Add(1)
	case "resolved":
		m.deliverFailResolved.Add(1)
	}
}

func (m *Metrics) ObserveEvent(status string) {
	if m == nil {
		return
	}
	switch status {
	case "firing":
		m.eventsFiring.Add(1)
	case "resolved":
		m.eventsResolved.Add(1)
	}
}

// SetFiringSeries 每轮覆盖当前 firing 的 series 总数。
func (m *Metrics) SetFiringSeries(n int64) {
	if m == nil {
		return
	}
	m.firingSeries.Store(n)
}

// SetActiveVersion 记录当前加载的规则生效版本号。
func (m *Metrics) SetActiveVersion(v int) {
	if m == nil {
		return
	}
	m.activeVersion.Store(int64(v))
}

// MarkTick 记录一轮评估完成（供 healthz 判断假死）。
func (m *Metrics) MarkTick() {
	if m == nil {
		return
	}
	m.lastEvalUnix.Store(time.Now().Unix())
}

// SetRuleSeries 记录每条规则当前的活跃 series 数。
//
// 这个指标能看出"指纹在抖动"：某条规则的 series 数长期只增不减、
// 或者短时间内大量出现又消失，就是 label 里有随对象重建变化的值
// （静态检查只覆盖了显式 `by (pod)` 的情况）。
func (m *Metrics) SetRuleSeries(ruleID string, n int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.ruleSeries[ruleID] = n
	m.mu.Unlock()
}

// Handler /metrics。
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		var b strings.Builder

		writeMetric(&b, "alertengine_eval_total", "counter", "累计执行的规则评估次数", m.evalTotal.Load())
		writeMetric(&b, "alertengine_eval_errors_total", "counter", "累计评估失败次数", m.evalErrors.Load())
		writeMetric(&b, "alertengine_events_firing_total", "counter", "累计发出的 firing 事件", m.eventsFiring.Load())
		writeMetric(&b, "alertengine_events_resolved_total", "counter", "累计发出的 resolved 事件", m.eventsResolved.Load())
		// 这两个非 0 就是出事了：firing 丢 = 告警漏报，resolved 丢 = 幽灵告警。
		writeMetric(&b, "alertengine_delivery_failed_total", "counter", "投递 firing 失败次数（=漏报）", m.deliverFailFiring.Load())
		writeMetric(&b, "alertengine_delivery_failed_resolved_total", "counter", "投递 resolved 失败次数（=幽灵告警）", m.deliverFailResolved.Load())
		writeMetric(&b, "alertengine_firing_series", "gauge", "当前 firing 的 series 数", m.firingSeries.Load())
		writeMetric(&b, "alertengine_last_eval_timestamp", "gauge", "最后一次评估的 unix 时间戳",
			m.lastEvalUnix.Load())
		writeMetric(&b, "alert_rules_active_version", "gauge", "当前生效的规则版本号（副本落后可见）",
			m.activeVersion.Load())

		m.mu.RLock()
		ids := make([]string, 0, len(m.ruleDur))
		for id := range m.ruleDur {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		durs := make(map[string]float64, len(m.ruleDur))
		errs := make(map[string]int64, len(m.ruleErr))
		for _, id := range ids {
			durs[id] = m.ruleDur[id]
		}
		for id, n := range m.ruleErr {
			errs[id] = n
		}
		m.mu.RUnlock()

		m.mu.RLock()
		series := make(map[string]int, len(m.ruleSeries))
		for id, n := range m.ruleSeries {
			series[id] = n
		}
		m.mu.RUnlock()
		if len(series) > 0 {
			b.WriteString("# HELP alertengine_rule_series 每条规则当前的活跃 series 数\n")
			b.WriteString("# TYPE alertengine_rule_series gauge\n")
			for id, n := range series {
				fmt.Fprintf(&b, "alertengine_rule_series{rule=%q} %d\n", id, n)
			}
		}

		b.WriteString("# HELP alertengine_rule_eval_duration_seconds 每条规则最近一次评估耗时（秒）\n")
		b.WriteString("# TYPE alertengine_rule_eval_duration_seconds gauge\n")
		for _, id := range ids {
			fmt.Fprintf(&b, "alertengine_rule_eval_duration_seconds{rule=%q} %g\n", id, durs[id])
		}
		if len(errs) > 0 {
			b.WriteString("# HELP alertengine_rule_errors_total 每条规则的累计失败次数\n")
			b.WriteString("# TYPE alertengine_rule_errors_total counter\n")
			for id, n := range errs {
				fmt.Fprintf(&b, "alertengine_rule_errors_total{rule=%q} %d\n", id, n)
			}
		}
		_, _ = w.Write([]byte(b.String()))
	})
}

// HealthHandler /healthz：假死检测。
//
// 只看"进程在不在"是不够的——评估卡住的典型表现是进程活着、CPU 为 0、
// 日志没有任何输出。判据：超过 3 个评估周期没有 MarkTick 就判不健康。
func (m *Metrics) HealthHandler(interval time.Duration) http.Handler {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	budget := int64(interval.Seconds() * 3)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		last := m.lastEvalUnix.Load()
		if last == 0 {
			// 还没跑过第一轮（刚启动），当作健康，否则探针会在启动期一直失败
			_, _ = w.Write([]byte("starting"))
			return
		}
		if age := time.Now().Unix() - last; age > budget {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, "stalled: 最后一次评估在 %d 秒前（阈值 %d 秒）", age, budget)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
}

func writeMetric(b *strings.Builder, name, typ, help string, v int64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n%s %d\n", name, help, name, typ, name, v)
}
