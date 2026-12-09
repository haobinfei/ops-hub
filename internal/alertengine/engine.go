package alertengine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// Shard 分片：多副本时每个副本只评估自己那份规则。
//
// 用 StatefulSet 的稳定序号（hostname 末尾的 -0/-1）取模，不用 Redis 锁：
//   - 锁方案要处理"锁过期但评估未完"的重复评估，且每条规则每轮一次 Redis 往返
//   - hash 取模是确定性的，给定副本数就知道谁负责哪条规则，便于排查
//
// 扩缩容时规则会重新分配，但 for 状态在 Redis 里按 rule+fingerprint 存，
// 不绑副本，所以计时不丢。
type Shard struct {
	Index int // 从 0 开始
	Total int // <=1 表示不分片，全部规则都评估
}

// Owner 该规则归属的副本序号。Total<=1 时恒为 0。
func (s Shard) Owner(ruleID string) int {
	if s.Total <= 1 {
		return 0
	}
	var h uint32 = 2166136261
	for i := 0; i < len(ruleID); i++ {
		h ^= uint32(ruleID[i])
		h *= 16777619
	}
	return int(h % uint32(s.Total))
}

// Owns 该规则是否归本副本。
func (s Shard) Owns(ruleID string) bool { return s.Owner(ruleID) == s.Index }

// Event 一条待投递的告警事件。
type Event struct {
	Rule        Rule
	Fingerprint string
	Labels      map[string]string
	Target      string // pod / instance / service，给工单展示用
	// Value 触发时刻的取值（prom_ql 里比较运算的左值）。
	// 进快照的 trigger_value，建单邮件和 RCA 都靠它判断严重程度。
	Value float64
	At    time.Time
}

// Sink 事件出口。实现见 TicketSink（直接写 portal 库）。
type Sink interface {
	Fire(ctx context.Context, ev Event) error
	Resolve(ctx context.Context, ev Event) error
}

// Engine 评估引擎。
type Engine struct {
	VM    *VMClient
	Loki  *LokiClient // 没有 loki 规则时可为 nil
	State *StateStore
	Sink  Sink
	Shard Shard
	// Interval 评估间隔。规则表里的 for 是按这个粒度判定的。
	Interval time.Duration
	// Metrics 可选：nil 表示不采集（测试里就不传）
	Metrics *Metrics

	mu sync.RWMutex
	// rules 是**已经分片过滤**的规则（本副本要评估的那部分）。
	// 热加载时整批替换，用读写锁保护——tick 每 30 秒读一次，
	// 加载每 60 秒写一次，RWMutex 足够。
	rules []Rule
	// all 是**全量**规则（不分片），只给 /rules 端点展示用。
	//
	// 单独存一份而不是让 handler 自己再读一次文件：原来是 handler 闭包捕获
	// 启动时的局部变量 rules，热加载只更新 e.rules，于是 /rules 永远返回
	// **进程启动那一刻**的规则——改了规则、也重载了，页面还是旧的，排障时
	// 极具误导性（实测被它带偏过一轮）。
	all []Rule
}

// Reload 用新规则替换当前规则集（热加载）。
//
// 只替换内存里的规则，不动 Redis 状态：状态按 rule+fingerprint 存，
// 规则内容变了（阈值调整）时旧的 active_at 会继续生效——这正是我们要的，
// 改阈值不该让正在计时的告警重新等一遍 for。
// 规则被删除时状态会在 TTL（for*3+60s）后自然过期。
func (e *Engine) Reload(all []Rule) {
	sharded := make([]Rule, 0, len(all))
	for _, r := range all {
		if r.Enabled && e.Shard.Owns(r.ID) {
			sharded = append(sharded, r)
		}
	}
	e.mu.Lock()
	prevRules := e.rules
	prev := len(e.rules)
	e.rules = sharded
	e.all = all
	e.mu.Unlock()
	if prev != len(sharded) {
		logx.Infof("规则已重载：%d → %d 条（本副本分片 %d/%d）",
			prev, len(sharded), e.Shard.Index, e.Shard.Total)
	}
	// 下线规则要收尾：清状态 + 补 resolved。
	// 只替换内存不动 Redis 的话，被删/改名的规则留下的 firing 永远没人来收，
	// 页面上就是一条永久挂着的告警（实测复现过）。
	e.retireGone(context.Background(), prevRules, sharded)
}

// retireGone 处理「上一次在评估、这次不在了」的规则。
//
// 必须补一条 resolved 再删状态：库里那条 firing 是靠 resolved 覆盖的，
// 直接删状态等于把它坐实成永久告警。反过来先发后删也安全 —— 发送失败时
// 状态还在，下次重载或启动对账还能捞回来。
func (e *Engine) retireGone(ctx context.Context, old, cur []Rule) {
	alive := make(map[string]bool, len(cur))
	for _, r := range cur {
		alive[r.ID] = true
	}
	for _, r := range old {
		if alive[r.ID] {
			continue
		}
		series, err := e.State.SeriesOf(ctx, r.ID)
		if err != nil {
			logx.Errorf("规则下线：读状态失败 %s: %v", r.ID, err)
			continue
		}
		if len(series) == 0 {
			continue
		}
		for _, fp := range series {
			ev := Event{Rule: r, Fingerprint: fp, At: time.Now()}
			if err := e.Sink.Resolve(ctx, ev); err != nil {
				// 留在 Redis 里，下一轮启动对账还能再试一次
				logx.Errorf("规则下线：补发 resolved 失败 %s/%s: %v", r.ID, fp, err)
				continue
			}
			_ = e.State.Reset(ctx, r.ID, fp)
		}
		logx.Infof("规则下线：%s（%s），清理 %d 个 series 并补发 resolved", r.Name, r.ID, len(series))
	}
}

// AllRules 返回全量规则（不分片），供 /rules 端点展示。
func (e *Engine) AllRules() []Rule {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.all
}

func (e *Engine) snapshot() []Rule {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.rules
}

// Run 常驻评估循环。
func (e *Engine) Run(ctx context.Context) {
	if e.Interval <= 0 {
		e.Interval = 30 * time.Second
	}
	e.mu.Lock()
	initial := e.rules
	e.mu.Unlock()
	logx.Infof("评估器启动：%d 条规则（分片 %d/%d），间隔 %s",
		len(initial), e.Shard.Index, e.Shard.Total, e.Interval)
	if len(initial) == 0 {
		logx.Warnf("警告：本副本没有需要评估的规则（分片配置可能有问题）")
	}

	t := time.NewTicker(e.Interval)
	defer t.Stop()
	e.tick(ctx) // 立即跑一轮，不用等第一个 tick
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.tick(ctx)
		}
	}
}

// tick 一轮评估。
func (e *Engine) tick(ctx context.Context) {
	var firingTotal int64
	for _, rule := range e.snapshot() {
		start := time.Now()
		n, err := e.evalRule(ctx, rule)
		e.Metrics.ObserveEval(rule.ID, time.Since(start), err)
		e.Metrics.SetRuleSeries(rule.ID, n)
		firingTotal += int64(n)
		if err != nil {
			// 单条规则失败不能影响其它规则：一个写错的 PromQL 不该让全站告警停摆
			logx.Errorf("规则评估失败 %s(%s): %v", rule.Name, rule.ID, err)
		}
	}
	e.Metrics.SetFiringSeries(firingTotal)
	e.Metrics.MarkTick()
}

// evalRule 评估一条规则，返回当前仍在 firing/pending 的 series 数（供指标统计）。
func (e *Engine) evalRule(ctx context.Context, rule Rule) (int, error) {
	series, err := e.query(ctx, rule)
	if err != nil {
		// **查询失败时直接返回，不能继续比对集合**：否则会把"数据源抖动"
		// 当成"所有告警都恢复了"，一次网络抖动关掉几十张单
		return 0, err
	}

	prev, err := e.State.ActiveSeries(ctx, rule.ID)
	if err != nil {
		return 0, err
	}

	cur := make(map[string]bool, len(series))
	// fp → 对象标识。合进 cur 会要求改一堆签名，单独一份更省事；
	// 它只用于 /firing 的展示，不参与状态判定。
	targets := make(map[string]string, len(series))
	now := time.Now()

	for _, s := range series {
		fp := Fingerprint(s.Metric)
		cur[fp] = true
		if t := targetOf(s.Metric); t != "" {
			targets[fp] = t
		}

		st, err := e.State.Update(ctx, rule.ID, fp, true, rule.For, rule.Recover)
		if err != nil {
			return 0, err
		}
		if st == StatusFired {
			ev := Event{Rule: rule, Fingerprint: fp, Labels: s.Metric, Target: targetOf(s.Metric), Value: s.Value, At: now}
			if err := e.Sink.Fire(ctx, ev); err != nil {
				logx.Errorf("投递 firing 失败 %s/%s: %v", rule.ID, fp, err)
				e.Metrics.ObserveDeliveryFailed("firing")
				// 状态已是 firing，下一轮只会返回 firing、不再发事件 —— 这条告警
				// 就成了「在响但页面看不到」（漏报）。退回去重新走 for 计时。
				if rerr := e.State.Reset(ctx, rule.ID, fp); rerr != nil {
					logx.Errorf("回退 firing 状态失败 %s/%s: %v", rule.ID, fp, rerr)
				}
			}
			e.Metrics.ObserveEvent("firing")
		}
	}

	// 上一轮活跃、本轮消失的 series → 条件不再满足
	for fp := range prev {
		if cur[fp] {
			continue
		}
		st, err := e.State.Update(ctx, rule.ID, fp, false, rule.For, rule.Recover)
		if err != nil {
			return 0, err
		}
		if st == StatusRecovering {
			// 还在 recover 窗口里：**必须留在活跃集合**，否则下一轮 prev 里没有它，
			// 就再也不会被判定 → 永远等不到 resolved
			cur[fp] = true
		}
		if st == StatusResolved {
			ev := Event{Rule: rule, Fingerprint: fp, At: now}
			if err := e.Sink.Resolve(ctx, ev); err != nil {
				logx.Errorf("投递 resolved 失败 %s/%s: %v", rule.ID, fp, err)
				e.Metrics.ObserveDeliveryFailed("resolved")
				// Lua 在返回 resolved 之前已经把状态删了。事件没发出去的话下一轮
				// 只会返回 inactive，resolved 永久丢失，库里那条 firing 变成幽灵。
				// 种回 firing，下一轮重新走 recovering → resolved。
				if serr := e.State.SeedFiring(ctx, rule.ID, fp, rule.Recover); serr != nil {
					logx.Errorf("重建 firing 状态失败 %s/%s: %v", rule.ID, fp, serr)
				}
			}
			e.Metrics.ObserveEvent("resolved")
		}
	}

	// recovering 的 series 本轮不在 series 里，所以 targets 里没有它们——但上轮
	// 写进 Redis hash 的 target 还在（hash 随状态续期），页面照样能显示。
	if err := e.State.SetActiveSeries(ctx, rule.ID, cur, targets, rule.For); err != nil {
		return 0, err
	}
	return len(cur), nil
}

// query 按数据源分派。
//
// 两条路径的返回值语义已经统一：只返回"当前满足条件"的 series。
// VM 靠 PromQL 自带的比较，Loki 靠这里的阈值过滤。
func (e *Engine) query(ctx context.Context, rule Rule) ([]Sample, error) {
	if rule.Datasource != "loki" {
		return e.VM.Query(ctx, rule.Expr)
	}
	if e.Loki == nil {
		return nil, fmt.Errorf("规则声明了 datasource=loki，但没有配置 LOKI_URL")
	}
	cond, ok := parseCondition(rule.Expr)
	if !ok {
		// 加载时已校验过，这里只是兜底（热加载路径也走 LoadRules，正常不会到这）
		return nil, fmt.Errorf("loki 规则缺少比较条件")
	}
	return e.Loki.Query(ctx, cond)
}

// targetOf 从标签里取一个能定位对象的标识。
//
// 顺序有讲究：pod 最具体，其次是 instance，最后 service。
// 都没有就留空——总比塞一个 "unknown" 强，空值在工单页显示为「—」，
// 而 "unknown" 会被误读成一个真实对象。
func targetOf(m map[string]string) string {
	for _, k := range []string{"pod", "instance", "node", "service"} {
		if v := strings.TrimSpace(m[k]); v != "" {
			return v
		}
	}
	return ""
}

// VMClient VictoriaMetrics / Prometheus 兼容的查询客户端。
type VMClient struct {
	Base string // 含 /select/N/prometheus 前缀
	http *http.Client
}

func NewVMClient(base string) *VMClient {
	return &VMClient{
		Base: strings.TrimRight(base, "/"),
		http: &http.Client{Timeout: 30 * time.Second},
	}
}

// Sample 一条 series 的查询结果。
type Sample struct {
	Metric map[string]string
	Value  float64
}

// Query 执行一次 instant query。
//
// 规则表达式本身带比较条件（`up < 1`），所以**结果非空即满足**——
// 引擎不需要自己比对阈值。
func (c *VMClient) Query(ctx context.Context, expr string) ([]Sample, error) {
	u := c.Base + "/api/v1/query?" + url.Values{"query": {expr}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("查询 VM 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("VM 返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
			} `json:"result"`
		} `json:"data"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("解析 VM 响应失败: %w", err)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("VM 查询失败: %s", out.Error)
	}
	res := make([]Sample, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		var v float64
		if len(r.Value) == 2 {
			if s, ok := r.Value[1].(string); ok {
				fmt.Sscanf(s, "%f", &v)
			}
		}
		res = append(res, Sample{Metric: r.Metric, Value: v})
	}
	// 顺序稳定：便于日志对比和测试
	sort.SliceStable(res, func(i, j int) bool {
		return Fingerprint(res[i].Metric) < Fingerprint(res[j].Metric)
	})
	return res, nil
}

// Scalar 取表达式的最新标量值，给故障树的分支判定用。
//
// 返回多条 series 时报错而不是取第一条：那说明表达式没聚合，取第一条等于
// 拿某一个实例的值代表整体——判定会随实例顺序漂移，而且完全看不出来。
func (c *VMClient) Scalar(ctx context.Context, expr string) (float64, error) {
	samples, err := c.Query(ctx, expr)
	if err != nil {
		return 0, err
	}
	switch len(samples) {
	case 0:
		return 0, fmt.Errorf("查询无数据（表达式可能写错或指标已下线）")
	case 1:
		return samples[0].Value, nil
	default:
		return 0, fmt.Errorf("返回 %d 条 series，表达式需要先聚合（如 sum/avg by）", len(samples))
	}
}
