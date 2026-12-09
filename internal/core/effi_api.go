package core

// 效能域：按应用看资源占用与稳定性。
//
// 数据全部来自 recording rules（test-cluster/prometheus-rules.yaml）：
//   app:container_memory_working_set_bytes:sum
//   app:container_cpu_usage:rate5m
//   app:kube_pod_info:count
//   app:kube_pod_container_status_restarts:increase5m
// 这四条已经把 catalog 的 app-id / owner / tier 挂上去了，
// 所以这里不需要再 join kube_pod_labels。

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// AppEffi 是一个应用的资源与稳定性快照。
type AppEffi struct {
	AppID    string  `json:"app_id"`
	Owner    string  `json:"app_owner"`
	Tier     string  `json:"app_tier"`
	Pods     float64 `json:"pods"`
	CPUCores float64 `json:"cpu_cores"`
	MemBytes float64 `json:"mem_bytes"`
	Restarts float64 `json:"restarts_5m"`
	// MemShare / CPUShare 是相对**集群总量**的占比。
	//
	// 之前是相对「所有纳管应用之和」——只有一个应用时永远是 100%，
	// 而集群实际用了 22 GB，看起来就像统计错了。
	MemShare float64 `json:"mem_share"`
	CPUShare float64 `json:"cpu_share"`
	// Namespaces 是这个应用在各命名空间的分布 —— 蓝绿时一个应用会同时在
	// serving 与 serving-next 里跑，只给总数会让人以为「怎么多了十个 Pod」。
	Namespaces []NsUsage `json:"namespaces"`
	// 资源申请与上限。效能域最直接的产出就是「申请了却不用」——
	// 实测 serving 申请 3.76GB、实际 0.42GB，虚高 9 倍。
	ReqMemBytes float64 `json:"req_mem_bytes"`
	LimMemBytes float64 `json:"lim_mem_bytes"`
	ReqCPU      float64 `json:"req_cpu"`
	LimCPU      float64 `json:"lim_cpu"`
	// 利用率 = 实际 / 申请；申请为 0 时留 0，前端显示 —
	MemUtil float64 `json:"mem_util"`
	CPUUtil float64 `json:"cpu_util"`
}

// NsUsage 是一个命名空间的用量。AppID 为空表示这个命名空间里没有纳管的应用。
type NsUsage struct {
	Namespace string  `json:"namespace"`
	AppID     string  `json:"app_id,omitempty"`
	Pods      float64 `json:"pods"`
	CPUCores  float64 `json:"cpu_cores"`
	MemBytes  float64 `json:"mem_bytes"`
}

func (s *Server) handleEffiApps(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		// 效能是按应用看的全局视图，没有「按团队切」的语义（app 与 group 不是一层）
		if !id.Can(authz.ReleaseRead) {
			writeErr(w, http.StatusForbidden, "需要 release:read")
			return
		}
		apps, unmanaged, err := s.collectEffi(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("查询效能指标失败", "err", err)
			writeErr(w, http.StatusBadGateway, "指标后端不可用: "+err.Error())
			return
		}
		// 集群总量 = 纳管 + 未纳管，页面上用来表达「应用占集群多少」
		var cMem, cCPU float64
		for _, a := range apps {
			cMem += a.MemBytes
			cCPU += a.CPUCores
		}
		for _, u := range unmanaged {
			cMem += u.MemBytes
			cCPU += u.CPUCores
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"apps":        apps,
			"unmanaged":   unmanaged,
			"cluster_mem": cMem,
			"cluster_cpu": cCPU,
		})
	})(w, r)
}

// excludedNamespaces 返回 platform.io/monitored="false" 的命名空间。
//
// 只排除**明确标 false** 的：没打标签的仍然显示（需要在「未纳管」里被看见），
// 否则一个新命名空间会因为忘了打标签而从页面上消失 —— 那是最糟的失败模式。
func (s *Server) excludedNamespaces(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	samples, err := s.vm.query(ctx, `kube_namespace_labels{label_platform_io_monitored="false"}`)
	if err != nil {
		// 这条查不到不该让整页挂掉：退化成「不排除任何命名空间」
		return out, nil
	}
	for _, x := range samples {
		if ns := x.Metric["namespace"]; ns != "" {
			out[ns] = true
		}
	}
	return out, nil
}

func (s *Server) collectEffi(ctx context.Context) ([]AppEffi, []NsUsage, error) {
	excluded, _ := s.excludedNamespaces(ctx)
	byID := map[string]*AppEffi{}
	ensure := func(id string) *AppEffi {
		a, ok := byID[id]
		if !ok {
			a = &AppEffi{AppID: id}
			byID[id] = a
		}
		return a
	}

	// 内存（同时带出 owner/tier，这三个都在这条指标上）
	// 同时按 namespace 分组，用来给每个应用列分布
	mem, err := s.vm.query(ctx, `sum by (label_platform_io_app_id, label_platform_io_owner, label_platform_io_tier, namespace) (app:container_memory_working_set_bytes:sum)`)
	if err != nil {
		return nil, nil, err
	}
	var totalMem float64 // 纳管应用的合计（仅用于日志/内部）
	for _, x := range mem {
		app := x.Metric["label_platform_io_app_id"]
		if app == "" {
			continue
		}
		ns := x.Metric["namespace"]
		if excluded[ns] {
			continue
		}
		a := ensure(app)
		a.MemBytes += x.Value
		a.Owner = x.Metric["label_platform_io_owner"]
		if ns != "" {
			u := a.ns(ns)
			u.MemBytes = x.Value
		}
		if t := x.Metric["label_platform_io_tier"]; t != "" {
			a.Tier = t
		}
		totalMem += x.Value
	}

	// tier 只在 deployment 的标签上（pods 的白名单没配它），
	// 物化指标里也没有 —— 单独查一次补齐。
	tiers, err := s.vm.query(ctx, `count by (label_platform_io_app_id, label_platform_io_tier) (kube_deployment_labels{label_platform_io_tier!=""})`)
	if err != nil {
		return nil, nil, err
	}
	for _, x := range tiers {
		if app := x.Metric["label_platform_io_app_id"]; app != "" {
			if a := byID[app]; a != nil && a.Tier == "" {
				a.Tier = x.Metric["label_platform_io_tier"]
			}
		}
	}

	cpu, err := s.vm.query(ctx, `sum by (label_platform_io_app_id, namespace) (app:container_cpu_usage:rate5m)`)
	if err != nil {
		return nil, nil, err
	}
	var totalCPU float64
	for _, x := range cpu {
		ns := x.Metric["namespace"]
		if excluded[ns] {
			continue
		}
		if app := x.Metric["label_platform_io_app_id"]; app != "" {
			a := ensure(app)
			a.CPUCores += x.Value
			totalCPU += x.Value
			if ns != "" {
				a.ns(ns).CPUCores = x.Value
			}
		}
	}

	pods, err := s.vm.query(ctx, `sum by (label_platform_io_app_id, namespace) (app:kube_pod_info:count)`)
	if err != nil {
		return nil, nil, err
	}
	for _, x := range pods {
		ns := x.Metric["namespace"]
		if excluded[ns] {
			continue
		}
		if app := x.Metric["label_platform_io_app_id"]; app != "" {
			a := ensure(app)
			a.Pods += x.Value
			if ns != "" {
				a.ns(ns).Pods = x.Value
			}
		}
	}

	// 未纳管：集群里跑了、但没打 platform.io/app-id 的工作负载。
	// 不显示出来会让人以为「整个集群只用了 0.4G」，实际 datastore 一个命名空间就十几 G。
	// 申请与上限：需要 join pod 标签（这两个指标本身不带 app 维度）
	if err := s.collectRequests(ctx, byID); err != nil {
		logx.Error("查询资源申请失败（不影响用量数据）", "err", err)
	}

	unmanaged, clusterMem, clusterCPU, uerr := s.collectUnmanaged(ctx, byID, excluded)
	if uerr != nil {
		logx.Errorf("统计未纳管命名空间失败（不影响应用数据）: %v", uerr)
	}

	// 重启是「近 5 分钟的增量」——recording rule 本身已经算好了 increase
	rest, err := s.vm.query(ctx, `sum by (label_platform_io_app_id) (app:kube_pod_container_status_restarts:increase5m)`)
	if err != nil {
		return nil, nil, err
	}
	for _, x := range rest {
		if app := x.Metric["label_platform_io_app_id"]; app != "" {
			ensure(app).Restarts = x.Value
		}
	}

	out := make([]AppEffi, 0, len(byID))
	for _, a := range byID {
		if a.ReqMemBytes > 0 {
			a.MemUtil = a.MemBytes / a.ReqMemBytes
		}
		if a.ReqCPU > 0 {
			a.CPUUtil = a.CPUCores / a.ReqCPU
		}
		// 分母是集群总量（含未纳管），这样「纳管应用占集群多少」才说得通
		if clusterMem > 0 {
			a.MemShare = a.MemBytes / clusterMem
		}
		if clusterCPU > 0 {
			a.CPUShare = a.CPUCores / clusterCPU
		}
		out = append(out, *a)
	}
	// 内存占用大的排前面：效能页第一眼要看「谁吃资源」
	sort.Slice(out, func(i, j int) bool { return out[i].MemBytes > out[j].MemBytes })
	return out, unmanaged, nil
}

// ns 取（或创建）应用在某个命名空间下的用量行。
func (a *AppEffi) ns(name string) *NsUsage {
	for i := range a.Namespaces {
		if a.Namespaces[i].Namespace == name {
			return &a.Namespaces[i]
		}
	}
	a.Namespaces = append(a.Namespaces, NsUsage{Namespace: name, AppID: a.AppID})
	return &a.Namespaces[len(a.Namespaces)-1]
}

// collectUnmanaged 算「没有 catalog 身份」的那部分用量：
// 用原始指标按命名空间求总量，再减掉已纳管的部分。
// 返回值里的 clusterMem/clusterCPU 是**集群总量**（含未纳管），
// 用来算「纳管应用占集群多少」。
func (s *Server) collectUnmanaged(ctx context.Context, byID map[string]*AppEffi, excluded map[string]bool) ([]NsUsage, float64, float64, error) {
	rawMem, err := s.vm.query(ctx, `sum by (namespace) (container_memory_working_set_bytes{container!=""})`)
	if err != nil {
		return nil, 0, 0, err
	}
	rawPods, err := s.vm.query(ctx, `count by (namespace) (kube_pod_info)`)
	if err != nil {
		return nil, 0, 0, err
	}
	rawCPU, err := s.vm.query(ctx, `sum by (namespace) (rate(container_cpu_usage_seconds_total{container!=""}[5m]))`)
	if err != nil {
		return nil, 0, 0, err
	}

	// 已纳管：按 namespace 汇总
	managed := map[string]*NsUsage{}
	for _, a := range byID {
		for i := range a.Namespaces {
			n := a.Namespaces[i]
			m, ok := managed[n.Namespace]
			if !ok {
				m = &NsUsage{Namespace: n.Namespace}
				managed[n.Namespace] = m
			}
			m.Pods += n.Pods
			m.CPUCores += n.CPUCores
			m.MemBytes += n.MemBytes
		}
	}

	out := make([]NsUsage, 0, 8)
	add := func(rawSamples []vmSample, field string) {
		for _, x := range rawSamples {
			ns := x.Metric["namespace"]
			if ns == "" {
				continue
			}
			var u *NsUsage
			for i := range out {
				if out[i].Namespace == ns {
					u = &out[i]
					break
				}
			}
			if u == nil {
				out = append(out, NsUsage{Namespace: ns})
				u = &out[len(out)-1]
			}
			switch field {
			case "mem":
				u.MemBytes = x.Value
			case "cpu":
				u.CPUCores = x.Value
			case "pods":
				u.Pods = x.Value
			}
		}
	}
	add(rawMem, "mem")
	add(rawCPU, "cpu")
	add(rawPods, "pods")

	// 减掉已纳管，只留差额；差额太小（<1% 内存 且 无 pod）的丢掉，避免噪声
	var clusterMem, clusterCPU float64
	for _, u := range out {
		clusterMem += u.MemBytes
		clusterCPU += u.CPUCores
	}

	res := make([]NsUsage, 0, len(out))
	for _, u := range out {
		// 平台组件（monitored=false）不进「未纳管」——它们本来就不该被纳管，
		// 列在这里只会把真正待纳管的淹掉。
		if excluded[u.Namespace] {
			continue
		}
		if m, ok := managed[u.Namespace]; ok {
			u.Pods -= m.Pods
			u.CPUCores -= m.CPUCores
			u.MemBytes -= m.MemBytes
		}
		if u.Pods < 0.5 && u.MemBytes < 5e7 {
			continue
		}
		res = append(res, u)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].MemBytes > res[j].MemBytes })
	return res, clusterMem, clusterCPU, nil
}

// collectRequests 把内存/CPU 的 request、limit 按应用汇总。
//
// 这两个指标（kube_pod_container_resource_requests/limits）不带 platform.io 标签，
// 必须 join kube_pod_labels 才有应用维度。
func (s *Server) collectRequests(ctx context.Context, byID map[string]*AppEffi) error {
	type target struct {
		metric string
		field  string
	}
	targets := []target{
		{"kube_pod_container_resource_requests", "req_mem"},
		{"kube_pod_container_resource_limits", "lim_mem"},
		{"kube_pod_container_resource_requests", "req_cpu"},
		{"kube_pod_container_resource_limits", "lim_cpu"},
	}
	for _, t := range targets {
		res := "memory"
		if strings.HasSuffix(t.field, "cpu") {
			res = "cpu"
		}
		expr := fmt.Sprintf(`sum by (label_platform_io_app_id) (
			%s{resource=%q, container!=""}
			* on(namespace, pod) group_left(label_platform_io_app_id)
			max by (namespace, pod, label_platform_io_app_id) (kube_pod_labels{label_platform_io_app_id!=""})
		)`, t.metric, res)

		samples, err := s.vm.query(ctx, expr)
		if err != nil {
			return err
		}
		for _, x := range samples {
			app := x.Metric["label_platform_io_app_id"]
			if app == "" {
				continue
			}
			a, ok := byID[app]
			if !ok {
				continue
			}
			switch t.field {
			case "req_mem":
				a.ReqMemBytes = x.Value
			case "lim_mem":
				a.LimMemBytes = x.Value
			case "req_cpu":
				a.ReqCPU = x.Value
			case "lim_cpu":
				a.LimCPU = x.Value
			}
		}
	}
	return nil
}
