package rca

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// topoEdge 服务之间的一条调用边。
//
// 一条边带三层信息，对应三个不同的排查问题：
//   - RPS：这条链路现在有没有量（没量 → 上游压根没打到，问题在更前面）
//   - ErrRate/ClientErrRate：错在哪一侧（5xx 怪被调方，4xx 怪调用方/鉴权/限流）
//   - Flags：Envoy 给出的失败归类（为什么错），这一层才是根因候选的直接来源
type topoEdge struct {
	Source        string
	DestNS        string
	Dest          string
	RPS           float64
	ErrRate       float64            // 5xx 占该边的比例，0~1
	ClientErrRate float64            // 4xx 占该边的比例，0~1
	P99Ms         float64            // p99 延迟（毫秒），0 = 没查到
	Flags         map[string]float64 // response_flags → rps
}

// topoQueryTpl 一次拿回所有边（带状态码与失败归类），本地聚合。
// 只取 reporter="destination"：source 侧会重复计一遍，用一侧就够。
// %s 的位置放集群过滤——不带过滤会拿到所有集群的边拼在一起。
//
// 把 response_flags 放进同一条查询而不是再发一次，是为了让"错误比例"和
// "错误原因"永远来自同一个聚合窗口：分两次查，两次之间流量变了，模型会拿
// A 窗口的比例配 B 窗口的 flags，得出不存在的因果。
// 用 max 而不是 sum 聚合流量：同一对 workload 在 source/destination 两侧都有样本，
// sum 会把流量算成两倍。取 max 既避免翻倍，又能让只有一侧的跨集群边出现
// （serving 的 gateway 跑在 k8s-test，local 只有 source 侧）。
const topoQueryTpl = `max by (source_workload, destination_workload, destination_workload_namespace, response_code, response_flags) (rate(istio_requests_total{reporter=~"source|destination"%s}[15m]))`

// topoLatencyTpl p99 延迟必须单独查：histogram_quantile 的 group by 维度
// 与上面那条不同（要 le），塞不进一条 PromQL。
//
// 用 istio_request_duration_milliseconds（Istio 1.12+ 的默认指标），单位就是
// 毫秒。老版本只有 istio_request_duration_seconds，查不到就是空——不影响其他证据。
// 延迟这里继续用 sum by (le)：两侧重复计数会把每个桶等比例放大，
// histogram_quantile 只看累积分布的比例，不受影响。
const topoLatencyTpl = `histogram_quantile(0.99, sum by (le, source_workload, destination_workload, destination_workload_namespace) (rate(istio_request_duration_milliseconds_bucket{reporter=~"source|destination"%s}[15m])))`

// 下面是 OTel 口径（集群没有 Istio 时用）：source 是埋了 client 侧指标的服务，
// destination 是它调用的下游（net_peer_name）。
//
// 覆盖范围比 Istio 版窄：实测只有 gateway（11 series）和 order（17）埋了
// http_client_*，其余服务只有 server 侧。好处是每台集群都能用，不依赖 sidecar。
const topoClientQueryTpl = `sum by (job, net_peer_name, http_status_code, namespace) (rate(http_client_duration_milliseconds_count{%s}[15m]))`

const topoClientLatencyTpl = `histogram_quantile(0.99, sum by (le, job, net_peer_name) (rate(http_client_duration_milliseconds_bucket{%s}[15m])))`

// topoMaxEdges 证据包里最多放多少条边。实测这个集群只有 4 条，
// 设上限是为了将来接了很多服务时不至于把 prompt 撑爆。
const topoMaxEdges = 30

// topoMaxFlags 每条边最多列几种失败归类。正常边一个 flag 都没有，
// 出问题的边通常也就一两种；列多了是噪音。
const topoMaxFlags = 3

// topology 取指定集群的服务调用拓扑（Istio 遥测）。
//
// 三个刻意的选择：
//  1. 取全量而不是只取告警对象的相关边——「告警对象属于哪个服务」需要
//     pod→service 映射，那得读 k8s，跨集群就不成立了；而边本身很少，全给不贵。
//  2. 走 HTTP 查 VictoriaMetrics，不用 k8s API——跨集群成立，且门户不需要
//     任何集群读权限（也就不可能看到别人的 env）。
//  3. 失败只记日志不返回错误——拓扑是锦上添花，拿不到不该让调查失败。
//
// 必须按 cluster 过滤：VM 里多个集群的边是混在一起的，不过滤会把
// k8s-test 的 order→payment 和 local 的 svc-a→svc-b 拼成一张不存在的拓扑。
//
// 边界：Istio 口径只有注入 sidecar 的服务有数据；没有 Istio 的集群退回
// OTel http_client_* 口径（见 topologyFromClient），此时返回的 source 是 "otel"。
//
// 第二个返回值是数据来源，调用方据此选文案——把 OTel 边标成"Istio 遥测"，
// 模型会去找 istio_requests_total，然后得出"网格异常"的错误结论。
func (s *Service) topology(ctx context.Context, cluster string) ([]topoEdge, string) {
	if s.cfg.MetricsURL == "" {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	filter := ""
	if cluster != "" {
		filter = fmt.Sprintf(`, cluster=%q`, cluster)
	}

	type agg struct {
		total, failed, clientErr float64
		flags                    map[string]float64
	}
	edges := map[string]*agg{}
	for _, r := range s.queryMetrics(ctx, fmt.Sprintf(topoQueryTpl, filter)) {
		src := r.Metric["source_workload"]
		dst := r.Metric["destination_workload"]
		ns := r.Metric["destination_workload_namespace"]
		if src == "" || dst == "" || len(r.Value) < 2 {
			continue
		}
		v, err := strconv.ParseFloat(fmt.Sprint(r.Value[1]), 64)
		if err != nil || v <= 0 {
			continue
		}
		k := src + "\x00" + ns + "\x00" + dst
		a := edges[k]
		if a == nil {
			a = &agg{flags: map[string]float64{}}
			edges[k] = a
		}
		a.total += v
		switch code := r.Metric["response_code"]; {
		case strings.HasPrefix(code, "5"):
			a.failed += v
		case strings.HasPrefix(code, "4"):
			a.clientErr += v
		}
		// "-" 是 Envoy 对"无特殊标记"的写法，等同空值。
		if f := r.Metric["response_flags"]; f != "" && f != "-" {
			a.flags[f] += v
		}
	}
	if len(edges) == 0 {
		// 集群没有 Istio（k8s-test 用的是 Cilium）时，退回 OTel 客户端指标建边。
		// 这条路径覆盖窄（只有埋了 client 的服务能当 source），但比"拓扑恒空"有用。
		if alt := s.topologyFromClient(ctx, cluster); len(alt) > 0 {
			return alt, "otel"
		}
		return nil, ""
	}

	// key 与上面一致（不含 code/flags），这样延迟能挂回同一条边。
	p99 := map[string]float64{}
	for _, r := range s.queryMetrics(ctx, fmt.Sprintf(topoLatencyTpl, filter)) {
		src := r.Metric["source_workload"]
		dst := r.Metric["destination_workload"]
		ns := r.Metric["destination_workload_namespace"]
		if src == "" || dst == "" || len(r.Value) < 2 {
			continue
		}
		v, err := strconv.ParseFloat(fmt.Sprint(r.Value[1]), 64)
		// 分位数为 NaN 表示该窗口没有足够样本，当成"没查到"而不是 0 延迟。
		if err != nil || math.IsNaN(v) || v <= 0 {
			continue
		}
		p99[src+"\x00"+ns+"\x00"+dst] = v
	}

	out := make([]topoEdge, 0, len(edges))
	for k, a := range edges {
		parts := strings.Split(k, "\x00")
		e := topoEdge{Source: parts[0], DestNS: parts[1], Dest: parts[2], RPS: a.total, P99Ms: p99[k]}
		if a.total > 0 {
			e.ErrRate = a.failed / a.total
			e.ClientErrRate = a.clientErr / a.total
		}
		if len(a.flags) > 0 {
			e.Flags = a.flags
		}
		out = append(out, e)
	}
	// 有错的边排前面，再按流量：只截 30 条时，一条 0.01 rps 但 100% 5xx
	// 的边比一条 0.5 rps 完全正常的边更值得看。
	sort.Slice(out, func(i, j int) bool {
		ei, ej := out[i], out[j]
		if badI, badJ := ei.ErrRate+ei.ClientErrRate > 0, ej.ErrRate+ej.ClientErrRate > 0; badI != badJ {
			return badI
		}
		if ei.RPS != ej.RPS {
			return ei.RPS > ej.RPS
		}
		return ei.Dest < ej.Dest
	})
	if len(out) > topoMaxEdges {
		out = out[:topoMaxEdges]
	}
	return out, "istio"
}

// topologyFromClient 用 OTel 的 http_client_* 指标构造调用边。
//
// 只覆盖"埋了 client 侧埋点的服务 → 它的下游"这一层。没有 Envoy 的
// response_flags，所以 Flags 恒为空——5xx/4xx 的归类退回 http_status_code。
func (s *Service) topologyFromClient(ctx context.Context, cluster string) []topoEdge {
	sel := `job!=""`
	if cluster != "" {
		sel = fmt.Sprintf(`cluster=%q`, cluster)
	}

	type agg struct{ total, failed, clientErr float64 }
	edges := map[string]*agg{}
	for _, r := range s.queryMetrics(ctx, fmt.Sprintf(topoClientQueryTpl, sel)) {
		src := r.Metric["job"]
		dst := r.Metric["net_peer_name"]
		ns := r.Metric["namespace"]
		if src == "" || dst == "" || len(r.Value) < 2 {
			continue
		}
		v, err := strconv.ParseFloat(fmt.Sprint(r.Value[1]), 64)
		if err != nil || v <= 0 {
			continue
		}
		k := src + "\x00" + ns + "\x00" + dst
		a := edges[k]
		if a == nil {
			a = &agg{}
			edges[k] = a
		}
		a.total += v
		switch code := r.Metric["http_status_code"]; {
		case strings.HasPrefix(code, "5"):
			a.failed += v
		case strings.HasPrefix(code, "4"):
			a.clientErr += v
		}
	}
	if len(edges) == 0 {
		return nil
	}

	// 延迟查询没有 namespace 维度，按 (source, dest) 回填到所有同名的边上
	// （同一对服务跨 namespace 的场景在这个环境里不存在）。
	p99 := map[string]float64{}
	for _, r := range s.queryMetrics(ctx, fmt.Sprintf(topoClientLatencyTpl, sel)) {
		src := r.Metric["job"]
		dst := r.Metric["net_peer_name"]
		if src == "" || dst == "" || len(r.Value) < 2 {
			continue
		}
		v, err := strconv.ParseFloat(fmt.Sprint(r.Value[1]), 64)
		if err != nil || math.IsNaN(v) || v <= 0 {
			continue
		}
		for k := range edges {
			parts := strings.Split(k, "\x00")
			if parts[0] == src && parts[2] == dst {
				p99[k] = v
			}
		}
	}

	out := make([]topoEdge, 0, len(edges))
	for k, a := range edges {
		parts := strings.Split(k, "\x00")
		e := topoEdge{Source: parts[0], DestNS: parts[1], Dest: parts[2], RPS: a.total, P99Ms: p99[k]}
		if a.total > 0 {
			e.ErrRate = a.failed / a.total
			e.ClientErrRate = a.clientErr / a.total
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		ei, ej := out[i], out[j]
		if badI, badJ := ei.ErrRate+ei.ClientErrRate > 0, ej.ErrRate+ej.ClientErrRate > 0; badI != badJ {
			return badI
		}
		if ei.RPS != ej.RPS {
			return ei.RPS > ej.RPS
		}
		return ei.Dest < ej.Dest
	})
	if len(out) > topoMaxEdges {
		out = out[:topoMaxEdges]
	}
	return out
}

// queryMetrics 执行一次 instant query，返回有值的样本。
// 失败返回 nil：调用方都是"拿不到就算了"的语义，不该把错误往上冒。
func (s *Service) queryMetrics(ctx context.Context, query string) []vmSample {
	q := s.cfg.MetricsURL + "/api/v1/query?" + url.Values{"query": {query}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, q, nil)
	if err != nil {
		return nil
	}
	resp, err := s.client.Do(req)
	if err != nil {
		logx.Error("取服务拓扑失败", "err", err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		logx.Infof("取服务拓扑失败: HTTP %d", resp.StatusCode)
		return nil
	}

	var out struct {
		Data struct {
			Result []vmSample `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		logx.Error("解析服务拓扑失败", "err", err)
		return nil
	}
	return out.Data.Result
}

type vmSample struct {
	Metric map[string]string `json:"metric"`
	Value  []any             `json:"value"`
}

// topoLines 把拓扑渲染成证据包里的几行文字。
func topoLines(edges []topoEdge) string {
	var b strings.Builder
	for _, e := range edges {
		fmt.Fprintf(&b, "- %s → %s/%s  %.2f rps", e.Source, e.DestNS, e.Dest, e.RPS)
		var bits []string
		if e.ErrRate > 0 {
			bits = append(bits, fmt.Sprintf("5xx %.1f%%", e.ErrRate*100))
		}
		if e.ClientErrRate > 0 {
			bits = append(bits, fmt.Sprintf("4xx %.1f%%", e.ClientErrRate*100))
		}
		if e.P99Ms > 0 {
			bits = append(bits, "p99 "+msStr(e.P99Ms))
		}
		if len(bits) > 0 {
			b.WriteString("，" + strings.Join(bits, "，"))
		}
		if f := flagLine(e.Flags); f != "" {
			b.WriteString("；flags " + f)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func msStr(ms float64) string {
	if ms >= 1000 {
		return fmt.Sprintf("%.1fs", ms/1000)
	}
	return fmt.Sprintf("%.0fms", ms)
}

// flagLine 取流量最高的几种失败归类，形如 "UF=0.30 UO=0.02"（单位 rps）。
func flagLine(flags map[string]float64) string {
	if len(flags) == 0 {
		return ""
	}
	type kv struct {
		k string
		v float64
	}
	all := make([]kv, 0, len(flags))
	for k, v := range flags {
		all = append(all, kv{k, v})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].v != all[j].v {
			return all[i].v > all[j].v
		}
		return all[i].k < all[j].k
	})
	if len(all) > topoMaxFlags {
		all = all[:topoMaxFlags]
	}
	parts := make([]string, 0, len(all))
	for _, x := range all {
		parts = append(parts, fmt.Sprintf("%s=%.2f", x.k, x.v))
	}
	return strings.Join(parts, " ")
}
