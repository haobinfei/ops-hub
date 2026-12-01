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
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
)

// 中间件实例的识别以 exporter 指标（pg_up / redis_up）为权威来源，
// 不再按 namespace 扫 pod —— postgres ns 里还有 nats、pg-exporter 等，
// 按 ns 扫会把它们误认成 PG（实测踩过）。ns 只用来补团队归属。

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

// Node 一台服务器。Managed=true 表示它在 k8s 里（自动发现），
// 否则只有台账登记的信息（将来不在 k8s 里的物理机/VM）。
type Node struct {
	// 实时状态（仅 Managed 的有值）
	Name       string   `json:"name"`
	Managed    bool     `json:"managed"`
	Ready      bool     `json:"ready"`
	CPUCores   float64  `json:"cpu_cores"`
	MemBytes   float64  `json:"mem_bytes"`
	MemUsed    float64  `json:"mem_used"`
	Pods       float64  `json:"pods"`
	Conditions []string `json:"conditions"`
	// agent 上报（机器自报的事实）
	Agent         bool       `json:"agent"`
	AgentOnline   bool       `json:"agent_online"`
	OS            string     `json:"os"`
	Kernel        string     `json:"kernel"`
	Arch          string     `json:"arch"`
	AgentVersion  string     `json:"agent_version"`
	AgentLastSeen *time.Time `json:"agent_last_seen,omitempty"`
	// 台账（人工登记）
	Registered bool   `json:"registered"`
	IP         string `json:"ip"`
	Role       string `json:"role"`
	Team       string `json:"team"`
	Owner      string `json:"owner"`
	IDC        string `json:"idc"`
	Note       string `json:"note"`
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
	// pod 名 → namespace，用来给 exporter 的实例补归属。
	// 不按 namespace 扫 pod 当实例清单 —— postgres ns 里还有 nats、exporter 等，
	// 那样会把它们误当成 PG（实测踩过：nats-0 被识别成 postgresql）。
	podNS := map[string]string{}
	if pods, err := s.vm.query(ctx, `count by (namespace, pod) (kube_pod_info)`); err == nil {
		for _, x := range pods {
			if pod := x.Metric["pod"]; pod != "" {
				podNS[pod] = x.Metric["namespace"]
			}
		}
	}

	// 实例清单以 exporter 指标为权威：pg_up / redis_up 报的才是真的中间件实例。
	byKey := map[string]*Middleware{}
	collect := func(metric, kind string) error {
		samples, err := s.vm.query(ctx, metric)
		if err != nil {
			return err
		}
		for _, x := range samples {
			inst := strings.TrimSpace(x.Metric["instance"])
			if inst == "" {
				inst = strings.TrimSpace(x.Metric["pod"])
			}
			if inst == "" {
				continue
			}
			key := kind + "/" + inst
			if _, ok := byKey[key]; ok {
				continue
			}
			m := &Middleware{Kind: kind, Name: inst, Up: x.Value >= 1}
			// 用 instance 里的 pod 名反查 namespace → team
			for pod, ns := range podNS {
				if strings.Contains(inst, pod) {
					m.Namespace = ns
					m.Team = nsTeam[ns]
					m.Name = pod // 显示 pod 名比 ip:port 好认
					break
				}
			}
			byKey[key] = m
		}
		return nil
	}
	if err := collect("pg_up", "postgresql"); err != nil {
		log.Printf("查询 pg_up 失败: %v", err)
	}
	if err := collect("redis_up", "redis"); err != nil {
		log.Printf("查询 redis_up 失败: %v", err)
	}

	if len(byKey) == 0 {
		return []Middleware{}, nil
	}

	// 关键指标（PG 按 instance 回填，Redis 同）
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
			x = &Node{Name: n, Managed: true}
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

	// 合并 agent 上报：机器自报 OS/CPU/内存；只在 agent 里有的也是一台真实机器
	if agents, err := s.listAgents(ctx); err != nil {
		log.Printf("查询 agent 上报失败: %v", err)
	} else {
		for i := range agents {
			a := &agents[i]
			nd, ok := byName[a.Hostname]
			if !ok {
				nd = &Node{Name: a.Hostname} // 不在 k8s 里，靠 agent 上报
				byName[a.Hostname] = nd
			}
			nd.Agent = true
			nd.AgentOnline = a.Online
			nd.OS, nd.Kernel, nd.Arch, nd.AgentVersion = a.OS, a.Kernel, a.Arch, a.AgentVersion
			seen := a.LastSeen
			nd.AgentLastSeen = &seen
			// k8s 的容量更权威，没有时才用 agent 报的
			if nd.CPUCores == 0 && a.CPUCores > 0 {
				nd.CPUCores = float64(a.CPUCores)
			}
			if nd.MemBytes == 0 && a.MemBytes > 0 {
				nd.MemBytes = float64(a.MemBytes)
			}
			if nd.IP == "" {
				nd.IP = a.IP
			}
		}
	}

	// 合并台账：k8s 节点补上登记信息；台账里有但集群里没有的，也列出来
	// （那是一台不在 k8s 里的机器，不能因为它没进集群就从台账上消失）。
	if shelters, err := s.listServerRegistry(ctx); err != nil {
		log.Printf("查询服务器台账失败: %v", err)
	} else {
		for _, reg := range shelters {
			nd, ok := byName[reg.Name]
			if !ok {
				nd = &Node{Name: reg.Name} // 不在 k8s 里，只有台账
				byName[reg.Name] = nd
			}
			nd.Registered = true
			nd.IP, nd.Role, nd.Team, nd.Owner, nd.IDC, nd.Note =
				reg.IP, reg.Role, reg.Team, reg.Owner, reg.IDC, reg.Note
		}
	}

	out := make([]Node, 0, len(byName))
	for _, nd := range byName {
		out = append(out, *nd)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// listServerRegistry 读台账。Name 就是 core_servers.hostname。
func (s *Server) listServerRegistry(ctx context.Context) ([]Node, error) {
	rows, err := s.db.Query(ctx, `
		SELECT hostname, ip, role, team, owner, idc, note
		FROM core_servers ORDER BY hostname`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		var n Node
		if err := rows.Scan(&n.Name, &n.IP, &n.Role, &n.Team, &n.Owner, &n.IDC, &n.Note); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// handleUpsertServer PUT /api/v1/assets/servers/{hostname} —— 登记/编辑
func (s *Server) handleUpsertServer(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetWrite) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetWrite)
			return
		}
		host := strings.TrimSpace(r.PathValue("hostname"))
		if host == "" {
			writeErr(w, http.StatusBadRequest, "hostname 必填")
			return
		}
		var body struct {
			IP    string `json:"ip"`
			Role  string `json:"role"`
			Team  string `json:"team"`
			Owner string `json:"owner"`
			IDC   string `json:"idc"`
			Note  string `json:"note"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		_, err := s.db.Exec(r.Context(), `
			INSERT INTO core_servers (hostname, ip, role, team, owner, idc, note, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (hostname) DO UPDATE
			SET ip=$2, role=$3, team=$4, owner=$5, idc=$6, note=$7, updated_at=now()`,
			host, body.IP, body.Role, body.Team, body.Owner, body.IDC, body.Note, id.Email)
		if err != nil {
			log.Printf("登记服务器失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "server.upsert", "server", host,
			map[string]any{"team": body.Team, "owner": body.Owner, "idc": body.IDC})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}

// handleDeleteServer DELETE /api/v1/assets/servers/{hostname} —— 只删台账，不动集群
func (s *Server) handleDeleteServer(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetWrite) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetWrite)
			return
		}
		host := r.PathValue("hostname")
		if _, err := s.db.Exec(r.Context(), `DELETE FROM core_servers WHERE hostname=$1`, host); err != nil {
			writeErr(w, http.StatusInternalServerError, "删除失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "server.delete", "server", host, nil)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}
