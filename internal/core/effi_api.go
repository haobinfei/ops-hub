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
	"log"
	"net/http"
	"sort"

	"github.com/haobinfei/ops-hub/internal/core/authz"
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
	// MemShare / CPUShare 是这个应用在全部应用里的占比，前端画条形图用
	MemShare float64 `json:"mem_share"`
	CPUShare float64 `json:"cpu_share"`
}

func (s *Server) handleEffiApps(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		// 效能是按应用看的全局视图，没有「按业务组切」的语义（app 与 group 不是一层）
		if !id.Can(authz.ReleaseRead) {
			writeErr(w, http.StatusForbidden, "需要 release:read")
			return
		}
		apps, err := s.collectEffi(r.Context())
		if err != nil {
			log.Printf("查询效能指标失败: %v", err)
			writeErr(w, http.StatusBadGateway, "指标后端不可用: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"apps": apps})
	})(w, r)
}

func (s *Server) collectEffi(ctx context.Context) ([]AppEffi, error) {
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
	mem, err := s.vm.query(ctx, `sum by (label_platform_io_app_id, label_platform_io_owner, label_platform_io_tier) (app:container_memory_working_set_bytes:sum)`)
	if err != nil {
		return nil, err
	}
	var totalMem float64
	for _, x := range mem {
		app := x.Metric["label_platform_io_app_id"]
		if app == "" {
			continue
		}
		a := ensure(app)
		a.MemBytes = x.Value
		a.Owner = x.Metric["label_platform_io_owner"]
		if t := x.Metric["label_platform_io_tier"]; t != "" {
			a.Tier = t
		}
		totalMem += x.Value
	}

	// tier 只在 deployment 的标签上（pods 的白名单没配它），
	// 物化指标里也没有 —— 单独查一次补齐。
	tiers, err := s.vm.query(ctx, `count by (label_platform_io_app_id, label_platform_io_tier) (kube_deployment_labels{label_platform_io_tier!=""})`)
	if err != nil {
		return nil, err
	}
	for _, x := range tiers {
		if app := x.Metric["label_platform_io_app_id"]; app != "" {
			if a := byID[app]; a != nil && a.Tier == "" {
				a.Tier = x.Metric["label_platform_io_tier"]
			}
		}
	}

	cpu, err := s.vm.query(ctx, `sum by (label_platform_io_app_id) (app:container_cpu_usage:rate5m)`)
	if err != nil {
		return nil, err
	}
	var totalCPU float64
	for _, x := range cpu {
		if app := x.Metric["label_platform_io_app_id"]; app != "" {
			ensure(app).CPUCores = x.Value
			totalCPU += x.Value
		}
	}

	pods, err := s.vm.query(ctx, `sum by (label_platform_io_app_id) (app:kube_pod_info:count)`)
	if err != nil {
		return nil, err
	}
	for _, x := range pods {
		if app := x.Metric["label_platform_io_app_id"]; app != "" {
			ensure(app).Pods = x.Value
		}
	}

	// 重启是「近 5 分钟的增量」——recording rule 本身已经算好了 increase
	rest, err := s.vm.query(ctx, `sum by (label_platform_io_app_id) (app:kube_pod_container_status_restarts:increase5m)`)
	if err != nil {
		return nil, err
	}
	for _, x := range rest {
		if app := x.Metric["label_platform_io_app_id"]; app != "" {
			ensure(app).Restarts = x.Value
		}
	}

	out := make([]AppEffi, 0, len(byID))
	for _, a := range byID {
		if totalMem > 0 {
			a.MemShare = a.MemBytes / totalMem
		}
		if totalCPU > 0 {
			a.CPUShare = a.CPUCores / totalCPU
		}
		out = append(out, *a)
	}
	// 内存占用大的排前面：效能页第一眼要看「谁吃资源」
	sort.Slice(out, func(i, j int) bool { return out[i].MemBytes > out[j].MemBytes })
	return out, nil
}
