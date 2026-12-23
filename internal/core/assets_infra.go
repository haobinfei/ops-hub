package core

// 基础设施台账：中间件 + 节点。
//
// 为什么单独做：platform 团队管着 postgres/redis/节点，但服务台账只认 catalog
// 应用（platform.io/app-id 标签），这些对象在那儿完全不可见。台账要看全。
//
// 中间件的识别按 exporter 指标（pg_up / mysql_up / redis_up）——按 namespace 扫 pod
// 会把 ns 里的 nats、exporter 等误认成中间件（实测踩过）。namespace / team 只用来补归属。

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// 中间件实例的识别以 exporter 指标（pg_up / mysql_up / redis_up）为权威来源，
// 不再按 namespace 扫 pod —— postgres ns 里还有 nats、pg-exporter 等，
// 按 ns 扫会把它们误认成 PG（实测踩过）。ns 只用来补团队归属。

// Middleware 一个中间件实例。
type Middleware struct {
	Kind      string `json:"kind"` // postgresql / mysql / redis
	Name      string `json:"name"` // 显示名（对应到 Pod 用 pod 名，否则用抓取地址）
	Instance  string `json:"-"`    // exporter 抓取地址（instance 标签），指标回填按它匹配
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Team      string `json:"team"`
	Up        bool   `json:"up"`
	// 通用健康指标（按 kind 取值，缺的留 0）
	SizeBytes  float64 `json:"size_bytes,omitempty"`  // PG / MySQL 数据量
	Conns      float64 `json:"conns,omitempty"`       // PG / MySQL 连接数
	MaxConns   float64 `json:"max_conns,omitempty"`   // PG / MySQL 上限
	MemBytes   float64 `json:"mem_bytes,omitempty"`   // Redis 内存
	Keys       float64 `json:"keys,omitempty"`        // Redis 键数
	ReplicaLag float64 `json:"replica_lag,omitempty"` // PG 复制延迟（秒）
}

// Node 一台服务器。
//
// 数据只有两个来源：agent 上报（机器自报）和人工台账（归属）。
// **不再从 k8s 自动发现** —— 心跳在线即视为存活（agent 能报上来就说明机器活着），
// 而 Pod 数 / 压力条件属于 k8s 资源管理域，等那个域做的时候再接。
//
// 这样服务器管理只有一套机制：所有机器（含集群内节点）都装 agent。
type Node struct {
	Name     string  `json:"name"`
	CPUCores float64 `json:"cpu_cores"`
	MemBytes float64 `json:"mem_bytes"`
	MemUsed  float64 `json:"mem_used"`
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
		scope, err := s.assetScopeOf(r, id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		if !scope.global && len(scope.teams) == 0 {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetRead)
			return
		}
		items, err := s.collectMiddleware(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("查询中间件失败", "err", err)
			writeErr(w, http.StatusBadGateway, "指标后端不可用: "+err.Error())
			return
		}
		visible := make([]Middleware, 0, len(items))
		for _, m := range items {
			if scope.scoped([]string{m.Team}) {
				visible = append(visible, m)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"middleware": visible})
	})(w, r)
}

func (s *Server) collectMiddleware(ctx context.Context) ([]Middleware, error) {
	scopes, _ := s.loadTeamScopes(ctx)
	// pod 名 → (cluster, namespace)，用来给不带 pod 标签的 exporter 实例补归属。
	// 不按 namespace 扫 pod 当实例清单 —— postgres ns 里还有 nats、exporter 等，
	// 那样会把它们误当成 PG（实测踩过：nats-0 被识别成 postgresql）。
	// 注意不能靠 kube_pod_info 的 pod_ip 反查：同一 Pod 在指标里会带多条互相冲突的
	// pod_ip（实测 10.90.0.126 和 10.90.0.45 都指向 kube-state-metrics）。
	// 同名 pod 可能在不同集群各有一个，所以每个 pod 名挂一组 (cluster, namespace)。
	type podPlace struct{ pod, cluster, namespace string }
	podNS := map[string][]podPlace{}
	if pods, err := s.vm.query(ctx, `count by (cluster, namespace, pod) (kube_pod_info)`); err == nil {
		for _, x := range pods {
			if pod := x.Metric["pod"]; pod != "" {
				podNS[pod] = append(podNS[pod], podPlace{
					pod: pod, cluster: x.Metric["cluster"], namespace: x.Metric["namespace"],
				})
			}
		}
	}

	// 实例清单以 exporter 指标为权威：pg_up / mysql_up / redis_up 报的才是真的中间件实例。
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
			// 不同集群可能撞出相同的实例地址，key 必须带 cluster，否则会被当成同一个实例去重
			instCluster := strings.TrimSpace(x.Metric["cluster"])
			key := kind + "/" + instCluster + "/" + inst
			if _, ok := byKey[key]; ok {
				continue
			}
			m := &Middleware{Kind: kind, Name: inst, Instance: inst, Cluster: instCluster, Up: x.Value >= 1}
			// 抓取目标自带的 namespace / pod 标签最可靠（VMServiceScrape/VMPodScrape
			// 把 Pod 上的标签带到指标里）；没有 pod 标签时才退回按 instance 里的
			// pod 名反查 kube_pod_info。
			if pod := strings.TrimSpace(x.Metric["pod"]); pod != "" {
				ns := strings.TrimSpace(x.Metric["namespace"])
				m.Name = pod
				m.Namespace = ns
				m.Team = scopes.TeamOf(m.Cluster, ns)
			} else {
				// 优先选同集群的 pod（跨集群同名 pod 很常见）；找不到同集群的再退到任意集群
				var picked podPlace
				found := false
				for pod, places := range podNS {
					if !strings.Contains(inst, pod) {
						continue
					}
					for _, pl := range places {
						if pl.cluster == instCluster {
							picked, found = pl, true
							break
						}
						if !found {
							picked, found = pl, true
						}
					}
				}
				if found {
					m.Name = picked.pod
					m.Cluster = picked.cluster
					m.Namespace = picked.namespace
					m.Team = scopes.TeamOf(picked.cluster, picked.namespace)
				}
			}
			byKey[key] = m
		}
		return nil
	}
	if err := collect("pg_up", "postgresql"); err != nil {
		logx.Error("查询 pg_up 失败", "err", err)
	}
	if err := collect("mysql_up", "mysql"); err != nil {
		logx.Error("查询 mysql_up 失败", "err", err)
	}
	if err := collect("redis_up", "redis"); err != nil {
		logx.Error("查询 redis_up 失败", "err", err)
	}

	if len(byKey) == 0 {
		return []Middleware{}, nil
	}

	// 关键指标（按 instance 回填）
	s.fillPGMetrics(ctx, byKey)
	s.fillMySQLMetrics(ctx, byKey)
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

// instanceHost 已删除：不靠 kube_pod_info 的 pod_ip 反查（多 Pod 共享同一 pod_ip
// 时会认错），归属优先用指标自带的 namespace / pod 标签。

func (s *Server) fillPGMetrics(ctx context.Context, byKey map[string]*Middleware) {
	if v, err := s.vm.query(ctx, `sum by (instance) (pg_database_size_bytes)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "postgresql" && strings.Contains(x.Metric["instance"], m.Instance) {
					m.SizeBytes = x.Value
				}
			}
		}
	}
	if v, err := s.vm.query(ctx, `sum by (instance) (pg_stat_activity_count)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "postgresql" && strings.Contains(x.Metric["instance"], m.Instance) {
					m.Conns = x.Value
				}
			}
		}
	}
	if v, err := s.vm.query(ctx, `max by (instance) (pg_settings_max_connections)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "postgresql" && strings.Contains(x.Metric["instance"], m.Instance) {
					m.MaxConns = x.Value
				}
			}
		}
	}
}

// fillMySQLMetrics 回填 mysqld_exporter 的关键指标。
// 数据量取 data_length + index_length（表级指标默认关闭，exporter 需带
// --collect.info_schema.tables；没开时 SizeBytes 留 0，不影响在线状态）。
func (s *Server) fillMySQLMetrics(ctx context.Context, byKey map[string]*Middleware) {
	if v, err := s.vm.query(ctx, `sum by (instance) (mysql_info_schema_table_size{component=~"data_length|index_length"})`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "mysql" && strings.Contains(x.Metric["instance"], m.Instance) {
					m.SizeBytes = x.Value
				}
			}
		}
	}
	if v, err := s.vm.query(ctx, `sum by (instance) (mysql_global_status_threads_connected)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "mysql" && strings.Contains(x.Metric["instance"], m.Instance) {
					m.Conns = x.Value
				}
			}
		}
	}
	if v, err := s.vm.query(ctx, `max by (instance) (mysql_global_variables_max_connections)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "mysql" && strings.Contains(x.Metric["instance"], m.Instance) {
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
				if m.Kind == "redis" && strings.Contains(x.Metric["instance"], m.Instance) {
					m.MemBytes = x.Value
				}
			}
		}
	}
	if v, err := s.vm.query(ctx, `sum by (instance) (redis_db_keys)`); err == nil {
		for _, x := range v {
			for _, m := range byKey {
				if m.Kind == "redis" && strings.Contains(x.Metric["instance"], m.Instance) {
					m.Keys = x.Value
				}
			}
		}
	}
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		scope, err := s.assetScopeOf(r, id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		if !scope.global && len(scope.teams) == 0 {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetRead)
			return
		}
		nodes, err := s.collectNodes(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("查询节点失败", "err", err)
			writeErr(w, http.StatusBadGateway, "指标后端不可用: "+err.Error())
			return
		}
		visible := make([]Node, 0, len(nodes))
		for _, n := range nodes {
			if scope.scoped([]string{n.Team}) {
				visible = append(visible, n)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"nodes": visible})
	})(w, r)
}

func (s *Server) collectNodes(ctx context.Context) ([]Node, error) {
	byName := map[string]*Node{}
	ensure := func(name string) *Node {
		key := normHost(name)
		nd, ok := byName[key]
		if !ok {
			nd = &Node{Name: name}
			byName[key] = nd
		}
		return nd
	}

	// 1) agent 上报：机器自报的事实
	if agents, err := s.listAgents(ctx); err != nil {
		logx.Error("查询 agent 上报失败", "err", err)
	} else {
		for i := range agents {
			a := &agents[i]
			nd := ensure(a.Hostname)
			nd.Agent = true
			nd.AgentOnline = a.Online
			nd.OS, nd.Kernel, nd.Arch, nd.AgentVersion = a.OS, a.Kernel, a.Arch, a.AgentVersion
			seen := a.LastSeen
			nd.AgentLastSeen = &seen
			nd.IP = a.IP
			nd.CPUCores = float64(a.CPUCores)
			nd.MemBytes = float64(a.MemBytes)
			nd.MemUsed = float64(a.MemUsed)
			// 机房在安装 agent 时就带上（--idc），随 labels 一起上报，
			// 免得装完还要逐台手工补。人工登记的值在后面覆盖它。
			if v := strings.TrimSpace(a.Labels["idc"]); v != "" {
				nd.IDC = v
			}
		}
	}

	// 2) 人工台账：归属信息。没装 agent 的机器也会出现在这里（Registered 标记）。
	if regs, err := s.listServerRegistry(ctx); err != nil {
		logx.Error("查询服务器台账失败", "err", err)
	} else {
		for _, reg := range regs {
			nd := ensure(reg.Name)
			nd.Registered = true
			// 台账里的 IP 只在 agent 没报时兜底（agent 报的是机器实时 IP）
			if nd.IP == "" {
				nd.IP = reg.IP
			}
			nd.Role, nd.Team, nd.Owner, nd.Note = reg.Role, reg.Team, reg.Owner, reg.Note
			// 机房：以人工登记为准（agent 带来的只是安装时的初始值）
			if reg.IDC != "" {
				nd.IDC = reg.IDC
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

// normHost 归一化主机名，作为合并的唯一键。
//
// agent 报的是 /proc/sys/kernel/hostname（通常是短名），而人工登记时可能写成
// FQDN（k8s-pr-01.example.com）；不归一化会让同一台机器变成两行。
func normHost(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.Index(s, "."); i > 0 {
		s = s[:i]
	}
	return s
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

// handleListOwners GET /api/v1/assets/owners
//
// 给「负责人」下拉用。只返回 id/name/email 三个字段 —— 不是完整的用户管理接口，
// 所以不要求 iam:manage（资产管理员也得能选人），也不暴露角色/状态/团队。
func (s *Server) handleListOwners(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetWrite) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetWrite)
			return
		}
		rows, err := s.db.Query(r.Context(), `
			SELECT id::text, name, email FROM users
			WHERE status = 'active' ORDER BY name, email`)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询用户列表失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		defer rows.Close()
		out := make([]map[string]string, 0, 32)
		for rows.Next() {
			var uid, name, email string
			if err := rows.Scan(&uid, &name, &email); err != nil {
				writeErr(w, http.StatusInternalServerError, "查询失败")
				return
			}
			out = append(out, map[string]string{"id": uid, "name": name, "email": email})
		}
		writeJSON(w, http.StatusOK, map[string]any{"users": out})
	})(w, r)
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
			logx.Ctx(r.Context()).Error("登记服务器失败", "err", err)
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
