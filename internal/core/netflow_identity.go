package core

// 四元组 → 服务身份的拓扑聚合（ADR 0010：数据面的最后一环）。
//
// 链路：agent 采集的边（IP 层）× 本文件维护的「身份快照」→ 业务拓扑边
// （src身份 → dst身份:端口）。身份快照来自 VictoriaMetrics 里的
// kube-state-metrics 指标（平台没有 k8s API 客户端，全平台的集群视图
// 本来就走 VM，见 assets_api.go）。
//
// 四个映射：
//   pod_ip   → (cluster, ns, pod, owner)   kube_pod_info + kube_pod_owner
//   pod(RS)  → Deployment                   kube_replicaset_owner（顶层归属）
//   clusterIP → (cluster, ns, service)      kube_service_info / kube_service_spec_cluster_ip
//   node internal_ip → node 名              kube_node_info（节点自连探针识别用，ADR 0010 追记）
//
// 两个必须守住的坑（都来自 assets_infra.go 踩过的现场）：
//   1. kube_pod_info 的 pod_ip 会带**多条互相冲突的历史 series**（实测两个 IP
//      都指向同一个 pod 名）——用 last_over_time([10m]) 只取最近有样本的 series，
//      pod 重启换 IP 后旧 series 自然落出窗口；
//   2. 多集群的 pod/service/node 同名同 IP 是常态，所有 map 的 key 必须带 cluster；
//      node → cluster 用 kube_node_info 建映射（agent 的 hostname 就是 node 名）。
//
// 快照是周期拉取（5 分钟）+ 内存缓存，不落库：翻译是查询时的 join，
// 丢了下一轮就重建；Pod IP 生命周期与快照窗口对齐（Pod 删除 → IP 落出
// 快照 → 边标「源不存在」，正是断边场景的语义）。

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

const netflowIdentityRefresh = 5 * time.Minute

// podIdentity 一个 Pod 的身份（按 pod_ip 索引）。
type podIdentity struct {
	Cluster   string
	Namespace string
	Pod       string
	OwnerKind string // Deployment / StatefulSet / DaemonSet / ReplicaSet / Job / 空=未知
	OwnerName string
}

// svcIdentity 一个 Service 的身份（按 cluster_ip 索引）。
type svcIdentity struct {
	Cluster   string
	Namespace string
	Service   string
}

type netflowIdentity struct {
	mu          sync.RWMutex
	nodeCluster map[string]string
	nodeByIP    map[string]string      // key: 节点 internal_ip（kube_node_info）；节点自连探针识别用
	pods        map[string]podIdentity // key: pod_ip
	svcs        map[string]svcIdentity // key: cluster_ip
	builtAt     time.Time
}

// identityOf 查一个 IP 的 Pod 身份。找不到返回 nil（调用方落回 host/raw ip）。
func (c *netflowIdentity) podByIP(ip string) *podIdentity {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if p, ok := c.pods[ip]; ok {
		return &p
	}
	return nil
}

func (c *netflowIdentity) svcByIP(ip string) *svcIdentity {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if s, ok := c.svcs[ip]; ok {
		return &s
	}
	return nil
}

// clusterOfNode 节点名 → cluster（agent hostname 即 node 名）。
func (c *netflowIdentity) clusterOfNode(node string) string {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.nodeCluster[node]
}

// nodeOwnIP 判断 ip 是不是 hostname 这台节点自己的 IP。kubelet 探针 / 本机运维
// 进程发起的连接 src_ip 就是节点自身 IP —— 这是「探针边」与业务入向唯一的可靠
// 区分点（探针连接的入向观测 comm 是接收方应用，comm 黑名单认不出它）。
func (c *netflowIdentity) nodeOwnIP(hostname, ip string) bool {
	if c == nil || hostname == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.nodeByIP[ip] == hostname
}

// startNetflowIdentity 周期刷新身份快照。VM 未配置时静默跳过
// （拓扑接口会降级为「raw IP + 主机名」，四元组数据本身不受影响）。
func (s *Server) startNetflowIdentity(ctx context.Context) {
	if !s.vm.ok() {
		logx.Ctx(ctx).Info("未配置 VICTORIAMETRICS_URL，拓扑身份翻译降级为 raw IP")
		return
	}
	if s.nfIdent == nil {
		s.nfIdent = &netflowIdentity{}
	}
	if err := s.refreshNetflowIdentity(ctx); err != nil {
		logx.Ctx(ctx).Errorf("首次构建四元组身份快照失败: %v", err)
	}
	go func() {
		t := time.NewTicker(netflowIdentityRefresh)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := s.refreshNetflowIdentity(ctx); err != nil {
					logx.Ctx(ctx).Errorf("刷新四元组身份快照失败: %v", err)
				}
			}
		}
	}()
}

// refreshNetflowIdentity 拉一轮 kube-state-metrics 指标重建快照。
// 任何一条查询失败都不清空旧快照 —— 旧快照只旧 5 分钟，比空快照好。
func (s *Server) refreshNetflowIdentity(ctx context.Context) error {
	id := s.nfIdent
	if id == nil {
		return nil
	}

	// node → cluster（agent hostname = node 名）
	nodeCluster := map[string]string{}
	if rows, err := s.vm.query(ctx, `count by (cluster, node) (kube_node_info)`); err == nil {
		for _, x := range rows {
			if n := x.Metric["node"]; n != "" {
				nodeCluster[n] = x.Metric["cluster"]
			}
		}
	}

	// 节点 internal_ip → 节点名。kubelet 探针的连接 src_ip 就是节点自身 IP，
	// 没有这张映射就认不出「节点自连」的探针边（ADR 0010 追记）。
	nodeByIP := map[string]string{}
	if rows, err := s.vm.query(ctx, `count by (cluster, node, internal_ip) (kube_node_info)`); err == nil {
		for _, x := range rows {
			ip := strings.TrimSpace(x.Metric["internal_ip"])
			if n := x.Metric["node"]; ip != "" && n != "" {
				nodeByIP[ip] = n
			}
		}
	}

	// pod_ip → pod。last_over_time 限制在最近 10 分钟：pod 重启换 IP 后旧 series
	// 落出窗口，避免 assets_infra.go 踩过的「一个 pod 多个 pod_ip」冲突。
	// 冲突仍可能出现（真同 IP / 窗口内新旧并存）时取 pod 名字典序最小的一条，
	// 保证结果确定，而不是随 map 遍历顺序抖动。
	pods := map[string]podIdentity{}
	if rows, err := s.vm.query(ctx,
		`count by (cluster, namespace, pod, pod_ip, node) (last_over_time(kube_pod_info[10m]))`); err == nil {
		for _, x := range rows {
			ip := strings.TrimSpace(x.Metric["pod_ip"])
			pod := x.Metric["pod"]
			if ip == "" || pod == "" {
				continue
			}
			id := podIdentity{
				Cluster:   x.Metric["cluster"],
				Namespace: x.Metric["namespace"],
				Pod:       pod,
			}
			if old, ok := pods[ip]; !ok || pod < old.Pod {
				pods[ip] = id
			}
		}
	}

	// pod → owner；ReplicaSet 再解析一层到 Deployment。
	// kube_replicaset_owner 在旧版 kube-state-metrics 里可能没有 —— 失败容忍，
	// owner 留在 RS 名（拓扑上可读性差一点，不阻塞）。
	type ownerKey struct{ cluster, ns, pod string }
	owners := map[ownerKey][2]string{}
	if rows, err := s.vm.query(ctx,
		`count by (cluster, namespace, pod, owner_kind, owner_name) (last_over_time(kube_pod_owner[10m]))`); err == nil {
		for _, x := range rows {
			pod := x.Metric["pod"]
			if pod == "" {
				continue
			}
			k := ownerKey{x.Metric["cluster"], x.Metric["namespace"], pod}
			if _, ok := owners[k]; !ok {
				owners[k] = [2]string{x.Metric["owner_kind"], x.Metric["owner_name"]}
			}
		}
	}
	rsOwner := map[string][2]string{} // key: cluster/ns/rsName
	if rows, err := s.vm.query(ctx,
		`count by (cluster, namespace, replicaset, owner_kind, owner_name) (last_over_time(kube_replicaset_owner[10m]))`); err == nil {
		for _, x := range rows {
			rs := x.Metric["replicaset"]
			if rs == "" {
				continue
			}
			key := x.Metric["cluster"] + "/" + x.Metric["namespace"] + "/" + rs
			if _, ok := rsOwner[key]; !ok {
				rsOwner[key] = [2]string{x.Metric["owner_kind"], x.Metric["owner_name"]}
			}
		}
	}
	for ip, id := range pods {
		k := ownerKey{id.Cluster, id.Namespace, id.Pod}
		if o, ok := owners[k]; ok {
			id.OwnerKind, id.OwnerName = o[0], o[1]
			// RS 的顶层 owner 才是用户心智里的「服务」（deploy/app-x）
			if id.OwnerKind == "ReplicaSet" {
				if top, ok := rsOwner[id.Cluster+"/"+id.Namespace+"/"+id.OwnerName]; ok && top[1] != "" {
					id.OwnerKind, id.OwnerName = top[0], top[1]
				}
			}
			pods[ip] = id
		}
	}

	// clusterIP → service。kube-state-metrics 新旧版本指标名不同，两条都试。
	svcs := map[string]svcIdentity{}
	loadSvc := func(expr string) bool {
		rows, err := s.vm.query(ctx, expr)
		if err != nil || len(rows) == 0 {
			return false
		}
		for _, x := range rows {
			ip := strings.TrimSpace(x.Metric["cluster_ip"])
			name := x.Metric["service"]
			if ip == "" || name == "" {
				continue
			}
			id := svcIdentity{Cluster: x.Metric["cluster"], Namespace: x.Metric["namespace"], Service: name}
			if old, ok := svcs[ip]; !ok || name < old.Service {
				svcs[ip] = id
			}
		}
		return true
	}
	if !loadSvc(`count by (cluster, namespace, service, cluster_ip) (last_over_time(kube_service_info[10m]))`) {
		loadSvc(`count by (cluster, namespace, service, cluster_ip) (last_over_time(kube_service_spec_cluster_ip[10m]))`)
	}

	id.mu.Lock()
	id.nodeCluster = nodeCluster
	id.nodeByIP = nodeByIP
	id.pods = pods
	id.svcs = svcs
	id.builtAt = time.Now()
	id.mu.Unlock()

	logx.Ctx(ctx).Infof("四元组身份快照已刷新：pods=%d services=%d nodes=%d node_ips=%d",
		len(pods), len(svcs), len(nodeCluster), len(nodeByIP))
	return nil
}

// ---------- 拓扑聚合接口 ----------

// NetflowTopoEdge 拓扑聚合后的一条业务边：身份 → 身份:端口。
type NetflowTopoEdge struct {
	Src        string    `json:"src"`      // 显示名：ns/owner、ns/service、hostname 或 raw ip
	SrcKind    string    `json:"src_kind"` // pod | host | unknown
	Dst        string    `json:"dst"`
	DstKind    string    `json:"dst_kind"` // service | pod | unknown
	DstPort    int       `json:"dst_port"`
	Direction  string    `json:"direction"`
	Count      int       `json:"count"`  // 各原始边 count 之和
	Edges      int       `json:"edges"`  // 折叠前的原始边数
	Active     bool      `json:"active"` // 任一原始边活跃
	FirstSeen  time.Time `json:"first_seen"`
	LastSeen   time.Time `json:"last_seen"`
	SampleComm string    `json:"sample_comm"`
}

// translateSrc 出向边发起方身份：优先 Pod，落回节点自身（hostNetwork / 节点组件）。
func (s *Server) translateSrc(hostname, ip string) (string, string) {
	if p := s.nfIdent.podByIP(ip); p != nil {
		kind, name := p.OwnerKind, p.OwnerName
		if name == "" {
			name = p.Pod
			if kind == "" {
				kind = "pod"
			}
		}
		return p.Namespace + "/" + name, "pod"
	}
	return hostname, "host"
}

// translateDst 接收方身份：Service ClusterIP 优先（DNAT 不改 socket，这是常态），
// 其次 Pod IP（headless/直连），最后 raw ip。
func (s *Server) translateDst(ip string) (string, string) {
	if v := s.nfIdent.svcByIP(ip); v != nil {
		return v.Namespace + "/" + v.Service, "service"
	}
	if p := s.nfIdent.podByIP(ip); p != nil {
		kind, name := p.OwnerKind, p.OwnerName
		if name == "" {
			name = p.Pod
			if kind == "" {
				kind = "pod"
			}
		}
		return p.Namespace + "/" + name, "pod"
	}
	return ip, "unknown"
}

// traceServiceEdges 从 VM 拉链路追踪的服务调用边（有链路追踪栈时是现成的）：
//
//	Tempo metrics-generator：traces_service_graph_request_client{client, server}
//	OTel spanmetrics connector：traces_span_metrics_calls_total{service_graph_relationship="a→b"}
//
// 两条都试，查不到（没接 trace / 指标不存在）返回空 —— 四元组边是全覆盖兜底，
// trace 边是「插桩服务间」的语义增强（service.name 直接是身份 + 延迟/错误可叠加）。
func (s *Server) traceServiceEdges(ctx context.Context, minutes int) []NetflowTopoEdge {
	if !s.vm.ok() {
		return nil
	}
	win := time.Duration(minutes) * time.Minute
	out := []NetflowTopoEdge{}

	add := func(src, dst string, count int) {
		if src == "" || dst == "" || src == dst {
			return
		}
		out = append(out, NetflowTopoEdge{
			Src: src, SrcKind: "trace", Dst: dst, DstKind: "trace",
			Direction: "out", Count: count, Active: true,
			LastSeen: time.Now(), SampleComm: "trace",
		})
	}

	// Tempo metrics-generator：client/server 成对指标，取 client 侧即可（数量一致）
	if rows, err := s.vm.query(ctx,
		`sum by (client, server) (increase(traces_service_graph_request_client[`+fmtDuration(win)+`]))`); err == nil {
		for _, x := range rows {
			add(x.Metric["client"], x.Metric["server"], int(x.Value))
		}
	}

	// OTel spanmetrics connector：service_graph_relationship 是 "a→b" 单标签
	if rows, err := s.vm.query(ctx,
		`sum by (service_graph_relationship) (increase(traces_span_metrics_calls_total[`+fmtDuration(win)+`]))`); err == nil {
		for _, x := range rows {
			rel := x.Metric["service_graph_relationship"]
			if a, b, ok := strings.Cut(rel, "→"); ok && a != "" && b != "" {
				add(strings.TrimSpace(a), strings.TrimSpace(b), int(x.Value))
			}
		}
	}
	return out
}

func fmtDuration(d time.Duration) string {
	return strconv.Itoa(int(d.Minutes())) + "m"
}

// netflowTopoNoiseComms 拓扑聚合排除的基础设施进程 comm（ADR 0010 追记）。
// 这些连接是探针 / 运维通道 / 指标抓取，不是业务调用；画进拓扑只会淹没业务边。
// 只在聚合侧过滤：入库保留（「探针为什么失败」要查原始边），原始边列表不过滤。
// cilium-envoy / envoy / kube-proxy 在入库侧已丢（netflowProxyComms，迁移 0076），
// 那是「每条业务边都复制一份」的代理转发；这里挡的是独立存在的噪声边。
var netflowTopoNoiseComms = []string{
	"kubelet",        // 探针 / port-forward / exec 的连接端
	"kubectl",        // kubectl 直连（port-forward 老路径等）
	"kube-apiserver", // 控制面节点上 apiserver 自身的连接
	"etcd",           // etcd 成员间同步
	"containerd",     // 容器运行时（镜像层拉取等）
	"cilium-health",  // Cilium 节点间健康探测
	"prometheus",     // 指标抓取端
	"node_exporter",  // 指标端点（只会被抓取）
}

// netflowTopoNoiseCommSQL 静态内联进聚合 SQL 的 comm 排除清单。
// 名单是编译期常量，没有注入面；数据库层过滤把 LIMIT 20000 的额度让给
// 业务边 —— 探针边量大（kubelet 每容器每窗口一条），Go 侧过滤会让它们白占名额。
var netflowTopoNoiseCommSQL = "('" + strings.Join(netflowTopoNoiseComms, "','") + "')"

// handleNetflowTopology GET /api/v1/netflow-topology?host=&since_minutes=
//
// 输出两类边：四元组折叠边（source=netflow，IP 层全覆盖）+ 链路追踪的
// service graph 边（source=trace，插桩服务间的语义边，若集群有 trace 栈）。
// 原始明细仍在 GET /api/v1/netflows。
func (s *Server) handleNetflowTopology(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetRead)
			return
		}
		host := strings.TrimSpace(r.URL.Query().Get("host"))
		minutes := 15
		if v := r.URL.Query().Get("since_minutes"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 7*24*60 {
				minutes = n
			}
		}

		// 原始边表有上界（活跃边万级），全量取回来在内存里折叠。
		sql := fmt.Sprintf(`
			SELECT hostname, direction, src_ip, dst_ip, dst_port, count,
			       first_seen, last_seen, comm, active
			FROM (
				SELECT hostname, direction, src_ip, dst_ip, dst_port, count,
				       first_seen, last_seen, comm,
				       (last_seen > now() - interval '15 minutes') AS active
				FROM core_agent_netflows
				WHERE last_seen > now() - make_interval(mins => $1::int)
				  AND ($2::text = '' OR hostname = $2)
				  AND comm NOT IN %s
			) t
			ORDER BY last_seen DESC
			LIMIT 20000`, netflowTopoNoiseCommSQL)
		rows, err := s.db.Query(r.Context(), sql, minutes, host)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询拓扑边失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		defer rows.Close()

		type key struct {
			src, dst  string
			dstPort   int
			direction string
		}
		agg := map[key]*NetflowTopoEdge{}
		for rows.Next() {
			var hostname, direction, srcIP, dstIP, comm string
			var dstPort, count int
			var firstSeen, lastSeen time.Time
			var active bool
			if err := rows.Scan(&hostname, &direction, &srcIP, &dstIP, &dstPort, &count,
				&firstSeen, &lastSeen, &comm, &active); err != nil {
				logx.Ctx(r.Context()).Error("扫描拓扑边失败", "err", err)
				writeErr(w, http.StatusInternalServerError, "查询失败")
				return
			}

			// 节点自连的入向观测：同一探针连接的出向观测（comm=调用方）已按 comm
			// 名单挡掉，这里的 comm 是「接收方应用」，名单认不出它 —— 但 src_ip
			// 一定是观测节点自己的 IP，这是它与业务入向唯一的区别（业务入向的
			// src_ip 是对端 Pod / 客户端 IP）。hostNetwork 调用方的出向观测仍会
			// 折出同一条业务边，丢弃不丢信息。
			if direction == "in" && s.nfIdent.nodeOwnIP(hostname, srcIP) {
				continue
			}

			src, srcKind := s.translateSrc(hostname, srcIP)
			dst, dstKind := s.translateDst(dstIP)
			k := key{src, dst, dstPort, direction}
			e, ok := agg[k]
			if !ok {
				e = &NetflowTopoEdge{
					Src: src, SrcKind: srcKind, Dst: dst, DstKind: dstKind,
					DstPort: dstPort, Direction: direction,
					FirstSeen: firstSeen, LastSeen: lastSeen,
				}
				agg[k] = e
			}
			e.Count += count
			e.Edges++
			if active {
				e.Active = true
			}
			if lastSeen.After(e.LastSeen) {
				e.LastSeen = lastSeen
			}
			if firstSeen.Before(e.FirstSeen) {
				e.FirstSeen = firstSeen
			}
			if e.SampleComm == "" && comm != "" && comm != "ksoftirqd/0" {
				e.SampleComm = comm
			}
		}
		if err := rows.Err(); err != nil {
			logx.Ctx(r.Context()).Error("遍历拓扑边失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}

		out := make([]NetflowTopoEdge, 0, len(agg))
		for _, e := range agg {
			out = append(out, *e)
		}
		// 活跃优先、连接数大的优先 —— 页面第一屏看到的是「正在发生且量大」的调用
		sort.Slice(out, func(i, j int) bool {
			if out[i].Active != out[j].Active {
				return out[i].Active
			}
			return out[i].Count > out[j].Count
		})
		// 链路追踪的服务图边（有 trace 栈时叠加，source=trace 与四元组边并列展示）
		out = append(out, s.traceServiceEdges(r.Context(), minutes)...)

		// nfIdent 为 nil（未配置 VM）时快照时间为零值，前端不显示
		var snapAt time.Time
		if s.nfIdent != nil {
			s.nfIdent.mu.RLock()
			snapAt = s.nfIdent.builtAt
			s.nfIdent.mu.RUnlock()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"edges":       out,
			"count":       len(out),
			"snapshot_at": snapAt,
		})
	})(w, r)
}
