package core

// 基础设施台账：中间件 + 节点。
//
// 为什么单独做：platform 团队管着 postgres/redis/节点，但服务台账只认 catalog
// 应用（platform.io/app-id 标签），这些对象在那儿完全不可见。台账要看全。
//
// 中间件的识别按 namespace（见 middlewareKinds）——比靠 exporter 的 instance
// 标签猜命名空间可靠，而且新增一种中间件只要在这里加一行。

import (
	"context"
	"log"
	"net/http"
	"sort"
	"strings"

	"github.com/haobinfei/ops-hub/internal/core/authz"
)

// middlewareKinds 中间件命名空间 → 种类。集中一处，新增一种加一行即可。
//
// postgres：平台共享 PG（68-postgresql.yaml）
// datastore：serving 的 PG HA（84-test-datastore.yaml）
var middlewareKinds = map[string]string{
	"postgres":  "postgresql",
	"datastore": "postgresql",
	"redis":     "redis",
}

// Middleware 一个中间件实例。
type Middleware struct {
	Kind      string  `json:"kind"` // postgresql / redis
	Name      string  `json:"name"` // pod 名
	Namespace string  `json:"namespace"`
	Team      string  `json:"team"`
	Up        bool    `json:"up"`
	// 通用健康指标（按 kind 取值，缺的留 0）
	SizeBytes  float64 `json:"size_bytes,omitempty"`  // PG 数据量
	Conns      float64 `json:"conns,omitempty"`       // PG 连接数
	MaxConns   float64 `json:"max_conns,omitempty"`   // PG 上限
	MemBytes   float64 `json:"mem_bytes,omitempty"`   // Redis 内存
	Keys       float64 `json:"keys,omitempty"`        // Redis 键数
	ReplicaLag float64 `json:"replica_lag,omitempty"` // PG 复制延迟（秒）
}

// Node 一个节点。
type Node struct {
	Name       string  `json:"name"`
	Ready      bool    `json:"ready"`
	CPUCores   float64 `json:"cpu_cores"`
	MemBytes   float64 `json:"mem_bytes"`
	MemUsed    float64 `json:"mem_used"`
	Pods       float64 `json:"pods"`
	Conditions []string `json:"conditions"` // 非 Ready 的压力条件
}

func (s *Server) handleListMiddleware(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetRead)
			return
		}
		items, err := s.collectMiddleware(r.Context())
		if err != nil {
			log.Printf("查询中间件失败: %v", err)
			writeErr(w, http.StatusBadGateway, "指标后端不可用: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"middleware": items})
	})(w, r)
}

func (s *Server) collectMiddleware(ctx context.Context) ([]Middleware, error) {
	nsTeam, _ := s.namespaceTeams(ctx)

	// 1) 实例清单：按已知的中间件命名空间扫 pod
	byKey := map[string]*Middleware{}
	pods, err := s.vm.query(ctx, `count by (namespace, pod) (kube_pod_info)`)
	if err != nil {
		return nil, err
	}
	for _, x := range pods {
		ns := x.Metric["namespace"]
		kind, ok := middlewareKinds[ns]
		if !ok {
			continue
		}
		pod := x.Metric["pod"]
		byKey[ns+"/"+pod] = &Middleware{
			Kind: kind, Name: pod, Namespace: ns, Team: nsTeam[ns],
		}
	}
	// 2) 在线状态：pg_up / redis_up。同时做兜底 —— exporter 有实例但 pod 没扫到
	//    （中间件跑在 k8s 外、或 pod 名与 instance 对不上）时，按 instance 建一条，
	//    否则这些实例会从台账里彻底消失，比「归属未知」更糟。
	if err := s.fillUp(ctx, byKey); err != nil {
		log.Printf("查询中间件在线状态失败（降级为未知）: %v", err)
	}

	if len(byKey) == 0 {
		return []Middleware{}, nil
	}

	// 3) 各自的关键指标
	s.fillPGMetrics(ctx, byKey)
	s.fillRedisMetrics(ctx, byKey)

	out := make([]Middleware, 0, len(byKey))
	for _, m := range byKey {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// fillUp 把 pg_up / redis_up 的结果按「instance 前缀包含 pod 名」回填到实例上。
// exporter 的 instance 通常是 "<pod-ip>:9187" 或 "<pod>.<svc>:9187"，
// 用 pod 名做包含匹配最稳（比解析 IP 可靠）。
func (s *Server) fillUp(ctx context.Context, byKey map[string]*Middleware) error {
	for _, metric := range []string{"pg_up", "redis_up"} {
		samples, err := s.vm.query(ctx, metric)
		if err != nil {
			continue // 一种查不到不影响另一种
		}
		kind := "postgresql"
		if metric == "redis_up" {
			kind = "redis"
		}
		for _, x := range samples {
			inst := x.Metric["instance"]
			if inst == "" {
				inst = x.Metric["pod"]
			}
			matched := false
			for _, m := range byKey {
				if strings.Contains(inst, m.Name) {
					m.Up = x.Value >= 1
					matched = true
				}
			}
			// 兜底：exporter 报了这个实例但没对应 pod，单独建一条
			if !matched && inst != "" {
				key := "ext/" + inst
				if _, ok := byKey[key]; !ok {
					byKey[key] = &Middleware{Kind: kind, Name: inst, Up: x.Value >= 1}
				}
			}
		}
	}
	return nil
}

func (s *Server) fillPGMetrics(ctx context.Context, byKey map[string]*Middleware) {
	if v, err := s.vm.query(ctx, `sum by (instance) (pg_database_size_bytes)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "postgresql" && strings.Contains(x.Metric["instance"], m.Name) {
					m.SizeBytes = x.Value
				}
			}
		}
	}
	if v, err := s.vm.query(ctx, `sum by (instance) (pg_stat_activity_count)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "postgresql" && strings.Contains(x.Metric["instance"], m.Name) {
					m.Conns = x.Value
				}
			}
		}
	}
	if v, err := s.vm.query(ctx, `max by (instance) (pg_settings_max_connections)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "postgresql" && strings.Contains(x.Metric["instance"], m.Name) {
					m.MaxConns = x.Value
				}
			}
		}
	}
}

func (s *Server) fillRedisMetrics(ctx context.Context, byKey map[string]*Middleware) {
	if v, err := s.vm.query(ctx, `sum by (instance) (redis_memory_used_bytes)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "redis" && strings.Contains(x.Metric["instance"], m.Name) {
					m.MemBytes = x.Value
				}
			}
		}
	}
	if v, err := s.vm.query(ctx, `sum by (instance) (redis_db_keys)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "redis" && strings.Contains(x.Metric["instance"], m.Name) {
					m.Keys = x.Value
				}
			}
		}
	}
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetRead)
			return
		}
		nodes, err := s.collectNodes(r.Context())
		if err != nil {
			log.Printf("查询节点失败: %v", err)
			writeErr(w, http.StatusBadGateway, "指标后端不可用: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"nodes": nodes})
	})(w, r)
}

func (s *Server) collectNodes(ctx context.Context) ([]Node, error) {
	byName := map[string]*Node{}
	ensure := func(n string) *Node {
		x, ok := byName[n]
		if !ok {
			x = &Node{Name: n}
			byName[n] = x
		}
		return x
	}

	if v, err := s.vm.query(ctx, `count by (node) (kube_node_info)`); err == nil {
		for _, x := range v {
			if n := x.Metric["node"]; n != "" {
				ensure(n)
			}
		}
	} else {
		return nil, err
	}

	// Ready 状态 + 压力条件。
	//
	// ⚠️ 必须判 Value：KSM 对每个 condition 导出 status=true/false/unknown 三条序列，
	// 值为 1 表示「当前处于该状态」。只看标签不看值，会把所有压力条件都算成存在
	// （实测 3 个 Ready 节点全显示 Disk/Memory/PID/Network 压力，就是这个错）。
	if v, err := s.vm.query(ctx, `kube_node_status_condition`); err == nil {
		for _, x := range v {
			n := x.Metric["node"]
			if n == "" || x.Value < 1 {
				continue
			}
			nd := ensure(n)
			cond := x.Metric["condition"]
			if cond == "Ready" {
				nd.Ready = true
			} else {
				// 只有 status="true" 且值 1 才是「真存在这个压力」
				if x.Metric["status"] == "true" {
					nd.Conditions = append(nd.Conditions, cond)
				}
			}
		}
	}

	// 容量
	if v, err := s.vm.query(ctx, `sum by (node) (kube_node_status_capacity{resource="cpu"})`); err == nil {
		for _, x := range v {
			if nd := byName[x.Metric["node"]]; nd != nil {
				nd.CPUCores = x.Value
			}
		}
	}
	if v, err := s.vm.query(ctx, `sum by (node) (kube_node_status_capacity{resource="memory"})`); err == nil {
		for _, x := range v {
			if nd := byName[x.Metric["node"]]; nd != nil {
				nd.MemBytes = x.Value
			}
		}
	}
	// 已用内存：节点总量 - 可用量
	if v, err := s.vm.query(ctx, `sum by (node) (node_memory_MemTotal_bytes - node_memory_MemAvailable_bytes)`); err == nil {
		for _, x := range v {
			if nd := byName[x.Metric["node"]]; nd != nil {
				nd.MemUsed = x.Value
			}
		}
	}

	// 每个节点跑了多少 Pod
	if v, err := s.vm.query(ctx, `count by (node) (kube_pod_info)`); err == nil {
		for _, x := range v {
			if nd := byName[x.Metric["node"]]; nd != nil {
				nd.Pods = x.Value
			}
		}
	}

	out := make([]Node, 0, len(byName))
	for _, nd := range byName {
		out = append(out, *nd)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
