package rca

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// 依赖健康快照（preflight）。
//
// 动机来自 2026-11-18 的 k8s-test 全站 5xx：redis 集群 `cluster_state:fail`，
// 但 RCA 的 40 次工具调用里没有一次落在 datastore —— 告警规则名是 serving 5xx，
// 手册只加载了「应用服务」，拓扑边也只有 service→service，模型没有任何路径
// 走到中间件那一层。它就在「重启计数」这一个指标上反复换 step 重试了 30 次。
//
// 结论：**能让平台自己查死的，不要交给模型**。这里在调查开始前直接把
// 「依赖组件活没活着」查一遍写进 ask，不消耗模型的工具预算，也不依赖它
// 恰好想到去查 datastore。
//
// 设计约束：
//   - 全部用固定查询，不解析模型意图；
//   - 任何一条失败都只记日志，不阻塞调查（探测挂了不该让 RCA 失败）；
//   - 只输出结论性的一句话，不给原始样本，避免 prompt 膨胀。

// preflightTimeout 整个探测的上限。VM 是毫秒级的，5 秒足够；
// 拿不到就当没有，不能用它拖住调查。
const preflightTimeout = 5 * time.Second

// preflightMaxItems 每个类别最多列几个对象。集群全挂时列 50 个 pod 没意义。
const preflightMaxItems = 6

// preflightResult 一次探测的结果。
//
// 分成 Bad / OK 两份而不是拼成一段字符串，是因为调用方还要拿它做决策：
// 只有探测到异常的组件，才值得把它那本排查手册一并带进 prompt。
// 组件一切正常时塞一份 3000 字的 Redis 手册，只是稀释注意力。
type preflightResult struct {
	Bad []string
	OK  []string
	// BadComponents 探测到异常的组件 key（redis / postgres）。
	BadComponents map[string]bool
}

// Abnormal 有没有探测到异常。
func (r *preflightResult) Abnormal() bool { return r != nil && len(r.Bad) > 0 }

// Text 渲染成要拼进 ask 的文本。全部正常时返回一句"都正常"，
// 这同样有价值：能省掉模型自己去确认这些方向。
func (r *preflightResult) Text() string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	if len(r.Bad) == 0 {
		if len(r.OK) == 0 {
			return ""
		}
		b.WriteString("依赖与基础设施健康快照（平台在调查开始前直接探测）：")
		b.WriteString(strings.Join(r.OK, "、"))
		b.WriteString("。这些方向可以先跳过，把工具预算留给应用层。\n")
		return b.String()
	}
	b.WriteString("依赖与基础设施健康快照（平台在调查开始前直接探测的**事实**，不需要你再查一遍；")
	b.WriteString("下面是已确认异常的项，直接纳入因果判断）：\n")
	for _, l := range r.Bad {
		fmt.Fprintf(&b, "  - %s\n", l)
	}
	if len(r.OK) > 0 {
		fmt.Fprintf(&b, "  （已确认正常：%s）\n", strings.Join(r.OK, "、"))
	}
	return b.String()
}

// preflight 查一遍依赖组件的健康状态。返回 nil 表示没配 VM 或集群未知。
func (s *Service) preflight(ctx context.Context, cluster string) *preflightResult {
	if s.cfg.MetricsURL == "" || cluster == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()

	res := &preflightResult{BadComponents: map[string]bool{}}
	bad, ok := &res.Bad, &res.OK

	// 集群标签校验必须放最前：它错了，后面所有探测都查的是空气。
	// 拿到可用的替代值时，后续探测直接按它跑——宁可给出一份"标签错了但
	// 组件状态是准的"快照，也比整份空白强。
	probeCluster := cluster
	if lines, corrected := s.checkClusterLabel(ctx, cluster); len(lines) > 0 {
		*bad = append(*bad, lines...)
		if corrected != "" {
			probeCluster = corrected
		}
	}

	if lines, found := s.checkRedis(ctx, probeCluster); found {
		if len(lines) > 0 {
			*bad = append(*bad, lines...)
			res.BadComponents["redis"] = true
		} else {
			*ok = append(*ok, "Redis 集群 state=ok、槽位 16384 完整")
		}
	}
	if lines, found := s.checkPostgres(ctx, probeCluster); found {
		if len(lines) > 0 {
			*bad = append(*bad, lines...)
			res.BadComponents["postgres"] = true
		} else {
			*ok = append(*ok, "PostgreSQL pg_up=1")
		}
	}
	if lines := s.checkPods(ctx, probeCluster); len(lines) > 0 {
		*bad = append(*bad, lines...)
	} else {
		*ok = append(*ok, "无 Pending/Failed/Unknown 的 Pod")
	}
	if lines := s.checkNodes(ctx, probeCluster); len(lines) > 0 {
		*bad = append(*bad, lines...)
	} else {
		*ok = append(*ok, "节点全部 Ready")
	}
	if lines := s.checkRestarts(ctx, probeCluster); len(lines) > 0 {
		*bad = append(*bad, lines...)
	}
	if lines := s.checkCircuitBreaker(ctx, probeCluster); len(lines) > 0 {
		*bad = append(*bad, lines...)
	}
	return res
}

// checkClusterLabel 校验工单给的 cluster 在指标库里是否真实存在。
// 第二个返回值是**可用的替代值**：只有在实际值唯一时才给，用于让后续探测
// 照常跑完（否则一条错误的 cluster 会让整份快照变成一片空白）。
//
// 为什么值得单独一条：cluster 是每条查询的过滤条件，它错了，Redis/PG/Pod
// 全线探测都返回空，看起来像"这些组件都不存在"，模型只能对着空结果硬猜。
// 2026-11-18 的事故里 21 张工单的 cluster 全是 "VictoriaMetrics"（历史告警报文
// 顶层字段，实为数据源名），真实标签是 k8s-test。
//
// 不只报错，还把实际存在的值列出来——模型据此换一次标签就能查对，
// 比让它自己试错省十几次调用。
func (s *Service) checkClusterLabel(ctx context.Context, cluster string) ([]string, string) {
	samples := s.queryMetrics(ctx, `count by (cluster) (up)`)
	if len(samples) == 0 {
		return nil, "" // 指标库本身不可用，不妄下结论
	}
	var all []string
	for _, sm := range samples {
		c := sm.Metric["cluster"]
		if c == "" {
			continue
		}
		if c == cluster {
			return nil, "" // 存在，正常
		}
		all = append(all, c)
	}
	if len(all) == 0 {
		return nil, ""
	}
	sort.Strings(all)
	line := fmt.Sprintf("**工单里的 cluster=%q 在指标库里不存在**（实际存在的值：%s）",
		cluster, joinLimit(all))
	corrected := ""
	if len(all) == 1 {
		corrected = all[0]
		line += fmt.Sprintf("。本单所有指标都在 %s 下，查指标/日志必须用它——"+
			"照工单里那个值查只会返回空。下面的探测已按 %s 执行", corrected, corrected)
	} else {
		line += "。先确认本单的告警对象属于哪个集群，再按那个值查"
	}
	return []string{line}, corrected
}

// checkRedis 看 redis 集群拓扑。返回 found=false 表示该集群没有 redis。
//
// 三个指标必须在一次选择器里查（`{__name__=~"a|b|c"}`）。
// **不能用 `or` 串联**：PromQL 的 `or` 按标签集（不含 __name__）去重，
// 这三个指标除了 __name__ 之外标签完全一样，用 or 只会剩下第一条。
// 这个坑当场踩过：表面上只看到 redis_cluster_state，slots_pfail 静默消失，
// 异常分支永远走不到。
func (s *Service) checkRedis(ctx context.Context, cluster string) ([]string, bool) {
	q := fmt.Sprintf(`{__name__=~"redis_cluster_state|redis_cluster_slots_pfail|redis_cluster_slots_assigned", cluster=%q}`,
		cluster)
	samples := s.queryMetrics(ctx, q)
	if len(samples) == 0 {
		return nil, false
	}

	type state struct {
		state, pfail, assigned string
	}
	byPod := map[string]*state{}
	for _, sm := range samples {
		pod := sm.Metric["pod"]
		if pod == "" {
			continue
		}
		if len(sm.Value) < 2 {
			continue
		}
		v := fmt.Sprint(sm.Value[1])
		e := byPod[pod]
		if e == nil {
			e = &state{}
			byPod[pod] = e
		}
		switch sm.Metric["__name__"] {
		case "redis_cluster_state":
			e.state = v
		case "redis_cluster_slots_pfail":
			e.pfail = v
		case "redis_cluster_slots_assigned":
			e.assigned = v
		}
	}
	if len(byPod) == 0 {
		return nil, false
	}

	var failed, pfail, slotsBad []string
	for _, pod := range sortedKeys(byPod) {
		e := byPod[pod]
		if e.state == "0" {
			failed = append(failed, pod)
		}
		if n, err := strconv.ParseFloat(e.pfail, 64); err == nil && n > 0 {
			pfail = append(pfail, pod+"="+trimNum(e.pfail))
		}
		if e.assigned != "" && e.assigned != "16384" {
			slotsBad = append(slotsBad, pod+"="+trimNum(e.assigned))
		}
	}
	if len(failed) == 0 && len(pfail) == 0 && len(slotsBad) == 0 {
		return nil, true
	}

	var parts []string
	if len(failed) > 0 {
		parts = append(parts, "redis_cluster_state=0 的节点 "+joinLimit(failed))
	}
	if len(pfail) > 0 {
		parts = append(parts, "slots_pfail>0（"+joinLimit(pfail)+"）")
	}
	if len(slotsBad) > 0 {
		// 这两件事的含义完全不同，必须写清：
		// 槽位丢失 = 数据分片没了；槽位齐全但 pfail = 拓扑还在、节点之间失联。
		parts = append(parts, "slots_assigned≠16384（"+joinLimit(slotsBad)+"，说明槽位本身丢了）")
	} else if len(pfail) > 0 {
		parts = append(parts, "slots_assigned 仍为 16384，即**槽位没丢、是节点之间相互失联**")
	}
	line := "Redis 集群异常：" + strings.Join(parts, "；") +
		"（客户端此时会收到 CLUSTERDOWN，依赖它的服务会成片 5xx；常见成因是 Pod 重建后节点记录的对端地址失效）"
	return []string{line}, true
}

// checkPostgres 看 pg_up。CNPG 的实例各自暴露一条。
func (s *Service) checkPostgres(ctx context.Context, cluster string) ([]string, bool) {
	samples := s.queryMetrics(ctx, fmt.Sprintf(`pg_up{cluster=%q}`, cluster))
	if len(samples) == 0 {
		return nil, false
	}
	var down []string
	for _, sm := range samples {
		if len(sm.Value) < 2 {
			continue
		}
		if fmt.Sprint(sm.Value[1]) != "0" {
			continue
		}
		name := sm.Metric["pod"]
		if name == "" {
			name = sm.Metric["instance"]
		}
		down = append(down, name)
	}
	if len(down) == 0 {
		return nil, true
	}
	sort.Strings(down)
	return []string{"PostgreSQL 不可用：pg_up=0 的实例 " + joinLimit(down)}, true
}

// checkPods 找非 Running 的 Pod。Succeeded 必须排除——Job 跑完是正常状态，
// 算进来会让每次调查都看到一堆"异常"（踩过）。
func (s *Service) checkPods(ctx context.Context, cluster string) []string {
	samples := s.queryMetrics(ctx, fmt.Sprintf(
		`kube_pod_status_phase{cluster=%q,phase=~"Pending|Failed|Unknown"} > 0`, cluster))
	if len(samples) == 0 {
		return nil
	}
	type key struct{ ns, pod, phase string }
	seen := map[key]bool{}
	var items []key
	for _, sm := range samples {
		k := key{sm.Metric["namespace"], sm.Metric["pod"], sm.Metric["phase"]}
		if k.pod == "" || seen[k] {
			continue
		}
		seen[k] = true
		items = append(items, k)
	}
	if len(items) == 0 {
		return nil
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ns != items[j].ns {
			return items[i].ns < items[j].ns
		}
		return items[i].pod < items[j].pod
	})
	var parts []string
	for _, it := range items {
		parts = append(parts, fmt.Sprintf("%s/%s[%s]", it.ns, it.pod, it.phase))
	}
	return []string{"存在非 Running 的 Pod：" + joinLimit(parts)}
}

// checkNodes 找 NotReady 节点。
func (s *Service) checkNodes(ctx context.Context, cluster string) []string {
	samples := s.queryMetrics(ctx, fmt.Sprintf(
		`kube_node_status_condition{cluster=%q,condition="Ready",status="true"} == 0`, cluster))
	var nodes []string
	for _, sm := range samples {
		if n := sm.Metric["node"]; n != "" {
			nodes = append(nodes, n)
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	sort.Strings(nodes)
	return []string{"存在 NotReady 节点：" + joinLimit(nodes)}
}

// checkRestarts 近 1 小时的容器重启增量。
//
// 这一条专门针对"集群/节点级批量重启"这种形态：单个 pod 重启是应用问题，
// 跨 namespace 十几个 pod 同时重启就是基础设施事件，两者排查方向完全相反。
// 模型自己查这个要花十几次调用（2026-11-18 实测 30 次），固化成一条查询。
//
// 输出按 namespace 汇总 + 最多的几个 pod，不逐个列——整个集群 64 个 pod
// 都在重启时，列 64 个名字既撑爆 prompt 又看不出结论。
func (s *Service) checkRestarts(ctx context.Context, cluster string) []string {
	nsSamples := s.queryMetrics(ctx, fmt.Sprintf(
		`sum by (namespace) (increase(kube_pod_container_status_restarts_total{cluster=%q}[1h])) > 0`, cluster))
	if len(nsSamples) == 0 {
		return nil
	}
	type nsStat struct {
		name string
		n    float64
	}
	var nsList []nsStat
	for _, sm := range nsSamples {
		if len(sm.Value) < 2 {
			continue
		}
		n, err := strconv.ParseFloat(fmt.Sprint(sm.Value[1]), 64)
		if err != nil || n <= 0 {
			continue
		}
		nsList = append(nsList, nsStat{sm.Metric["namespace"], n})
	}
	if len(nsList) == 0 {
		return nil
	}
	sort.Slice(nsList, func(i, j int) bool { return nsList[i].n > nsList[j].n })

	var nsParts []string
	for _, x := range nsList {
		nsParts = append(nsParts, fmt.Sprintf("%s 共 %.0f 次", x.name, x.n))
	}
	line := "近 1 小时容器重启：" + strings.Join(nsParts, "、")

	// 最频繁的几个 pod，给模型一个"先看哪个"的抓手
	podSamples := s.queryMetrics(ctx, fmt.Sprintf(
		`topk(5, sum by (namespace, pod) (increase(kube_pod_container_status_restarts_total{cluster=%q}[1h])))`, cluster))
	var podParts []string
	for _, sm := range podSamples {
		if len(sm.Value) < 2 {
			continue
		}
		n, err := strconv.ParseFloat(fmt.Sprint(sm.Value[1]), 64)
		if err != nil || n <= 0 {
			continue
		}
		pod := sm.Metric["pod"]
		if pod == "" {
			continue
		}
		podParts = append(podParts, fmt.Sprintf("%s/%s×%.0f", sm.Metric["namespace"], pod, n))
	}
	if len(podParts) > 0 {
		line += "；最频繁：" + strings.Join(podParts, "、")
	}

	// 跨命名空间同时重启 = 节点/运行时级事件，不是单个应用的 bug。
	// 这句话是关键：不给这个判断，模型会把重启当成"某个服务自己崩了"。
	if len(nsList) > 1 {
		line += fmt.Sprintf("。**这些重启分布在 %d 个命名空间，属于集群/节点级批量事件，"+
			"不是单个服务的代码问题**；顺带查该时段是否有节点重启或容器运行时重载", len(nsList))
	}
	return []string{line}
}

// checkCircuitBreaker 查 gateway 的熔断日志。
//
// 为什么必须单独探：熔断打开后 gateway 直接 fast fail，**不再向下游发请求**，
// 于是下游服务的错误量和 QPS 同时塌到接近 0。按错误率排序做归因，
// 熔断点（gateway）永远排第一，真正挂掉的下游反而看起来"很安静"。
// 2026-11-18 那次 cart 只剩 0.24 rps 的 500，而 gateway 是 55 rps 的 500。
func (s *Service) checkCircuitBreaker(ctx context.Context, cluster string) []string {
	if s.cfg.LokiURL == "" {
		return nil
	}
	end := time.Now()
	start := end.Add(-20 * time.Minute)
	// 两种行都要收：`circuit open, fast fail`（warn，带 target 字段）和
	// `... : circuit breaker open`（error，下游名在 URL 里）。
	q := fmt.Sprintf(`{cluster=%q} |~ "circuit (breaker )?open"`, cluster)
	streams, err := s.queryLoki(ctx, q, start, end, 20)
	if err != nil || len(streams) == 0 {
		if err != nil {
			logx.Error("查熔断日志失败（忽略）", "err", err)
		}
		return nil
	}

	// 按日志里的下游名归类：哪些服务被熔断了。
	targets := map[string]int{}
	total := 0
	for _, st := range streams {
		for _, line := range st {
			total++
			if t := circuitTarget(line); t != "" {
				targets[t]++
			}
		}
	}
	if total == 0 {
		return nil
	}
	var names []string
	for k := range targets {
		names = append(names, k)
	}
	sort.Strings(names)
	line := fmt.Sprintf("检测到 %d 条「circuit breaker open, fast fail」日志", total)
	if len(names) > 0 {
		line += "，被熔断的下游是 " + joinLimit(names)
	}
	line += "。**熔断期间相关下游的 QPS 与错误数都被压低了，不能按错误量大小判断谁是根因**"
	return []string{line}
}

// queryLoki 拉一段日志，返回每个 stream 的行。
func (s *Service) queryLoki(ctx context.Context, q string, start, end time.Time, limit int) ([][]string, error) {
	v := url.Values{}
	v.Set("query", q)
	v.Set("start", strconv.FormatInt(start.UnixNano(), 10))
	v.Set("end", strconv.FormatInt(end.UnixNano(), 10))
	v.Set("limit", strconv.Itoa(limit))
	v.Set("direction", "backward")
	u := strings.TrimRight(s.cfg.LokiURL, "/") + "/loki/api/v1/query_range?" + v.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("loki 返回 %d", resp.StatusCode)
	}
	var out struct {
		Data struct {
			Result []struct {
				Values [][]string `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}
	res := make([][]string, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		lines := make([]string, 0, len(r.Values))
		for _, v := range r.Values {
			if len(v) >= 2 {
				lines = append(lines, v[1])
			}
		}
		res = append(res, lines)
	}
	return res, nil
}

// circuitTarget 从一条熔断日志里取出被熔断的下游名。
//
// 两种日志形态都要认：warn 行有 `"target":"cart"`；error 行把下游写在
// `"error":"call http://cart:8080/... : circuit breaker open"` 里。
// 只认前一种，2026-11-18 那次取到的 target 就是空的（实际日志里 error
// 形态更多），于是"被熔断的是谁"这条最关键的信息丢了。
func circuitTarget(line string) string {
	if t := jsonStringField(line, "target"); t != "" {
		return t
	}
	e := jsonStringField(line, "error")
	if i := strings.Index(e, "://"); i >= 0 {
		rest := e[i+3:]
		if j := strings.IndexAny(rest, ":/"); j > 0 {
			return rest[:j]
		}
	}
	return ""
}

// jsonStringField 从一个 JSON 日志行里抠字段值。解析失败返回空——
// 这些行是应用自己打的，格式不完全可控，不值得为它引入严格解析。
func jsonStringField(line, field string) string {
	var m map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(line)), &m) != nil {
		return ""
	}
	v, _ := m[field].(string)
	return v
}

// sortedKeys 稳定输出，避免 map 遍历顺序导致同一份数据每次渲染不一样。
func sortedKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// joinLimit 列表超长时截断，避免 prompt 被一堆 pod 名撑爆。
func joinLimit(items []string) string {
	if len(items) > preflightMaxItems {
		return strings.Join(items[:preflightMaxItems], "、") +
			fmt.Sprintf(" 等 %d 个", len(items))
	}
	return strings.Join(items, "、")
}

// trimNum 把 10923.000000 这种浮点表示收紧成 10923。
func trimNum(s string) string {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return s
}
