package alertengine

// 给告警补 node 维度。
//
// 为什么在投递层做，而不是在每条规则里写：
//   - 规则有 59 条，靠人记得加 `* on(pod) group_left(node) kube_pod_info` 一定会漏；
//   - 很多规则的分组维度里根本没带 pod，表达式层面补不出来；
//   - 补一次所有告警都受益，将来做抑制、影响面、拓扑都对得上。
//
// 映射来自 kube_pod_info（30 秒缓存），查不到的 pod 直接跳过——不编造维度，
// 因为编出来的维度会让抑制把"不相干的两件事"判成同一件。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

const nodeMapTTL = 30 * time.Second

// NodeEnricher pod → node 的映射缓存。
type NodeEnricher struct {
	vm      *VMClient
	cluster string
	// skipJobs 这些 job 的 pod **不参与**映射。
	//
	// 判据是「pod 位置 == 被监控对象位置」是否成立：
	//   - node-exporter 走 hostNetwork，pod 就在被监控的那台机器上 → 必须映射；
	//   - pg-exporter 是远程探活，pod 在哪跟 PG 在哪毫无关系 → 必须跳过，
	//     否则一台采集器所在节点故障会把全部 PG 告警抑制掉。
	skipJobs map[string]bool

	mu   sync.RWMutex
	m    map[string]string // "ns/pod" → node
	at   time.Time
	last string // 上次报错内容，避免刷屏
}

// NewNodeEnricher cluster 为空表示不限集群（单集群部署时省掉一个过滤条件）。
func NewNodeEnricher(vm *VMClient, cluster string, skipJobs []string) *NodeEnricher {
	if len(skipJobs) == 0 {
		// 默认只跳过"远程探活"型采集器；node-exporter 必须保留
		skipJobs = []string{"pg-exporter"}
	}
	e := &NodeEnricher{
		vm:       vm,
		cluster:  strings.TrimSpace(cluster),
		skipJobs: map[string]bool{},
		m:        map[string]string{},
	}
	for _, j := range skipJobs {
		if j = strings.TrimSpace(j); j != "" {
			e.skipJobs[j] = true
		}
	}
	return e
}

// Enrich 返回补了 node 的标签串；补不上就原样返回。
//
// 已经带 node 的（少数规则自己 group 出来了）不覆盖——那是规则作者明确写的，
// 比我们猜的准。
func (e *NodeEnricher) Enrich(ctx context.Context, labels map[string]string, tags []string) []string {
	if e == nil || len(labels) == 0 {
		return tags
	}
	if strings.TrimSpace(labels["node"]) != "" {
		return tags
	}
	if e.skipJobs[strings.TrimSpace(labels["job"])] {
		return tags
	}
	pod := strings.TrimSpace(labels["pod"])
	if pod == "" {
		return tags
	}
	node := e.nodeOf(ctx, strings.TrimSpace(labels["namespace"]), pod)
	if node == "" {
		return tags
	}
	return append(tags, "node="+node)
}

func (e *NodeEnricher) nodeOf(ctx context.Context, ns, pod string) string {
	if v, ok := e.lookup(ns, pod); ok {
		return v
	}
	// 没命中就刷一次（可能是新 pod）。刷新有 TTL，风暴时不会打爆 VM。
	e.refresh(ctx)
	v, _ := e.lookup(ns, pod)
	return v
}

func (e *NodeEnricher) lookup(ns, pod string) (string, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if v, ok := e.m[ns+"/"+pod]; ok {
		return v, true
	}
	// namespace 缺失时（有些指标不带 ns）按 pod 名唯一匹配兜底
	if ns == "" {
		for k, v := range e.m {
			if strings.HasSuffix(k, "/"+pod) {
				return v, true
			}
		}
	}
	return "", false
}

func (e *NodeEnricher) refresh(ctx context.Context) {
	e.mu.Lock()
	if time.Since(e.at) < nodeMapTTL {
		e.mu.Unlock()
		return
	}
	e.at = time.Now()
	e.mu.Unlock()

	expr := `kube_pod_info`
	if e.cluster != "" {
		expr += fmt.Sprintf(`{cluster=%q}`, e.cluster)
	}
	samples, err := e.vm.Query(ctx, expr)
	if err != nil {
		// 拿不到就沿用旧映射：缺维度只是抑制不生效，不该阻断投递
		if msg := err.Error(); msg != e.last {
			logx.Error("node 维度富化：拉取 kube_pod_info 失败，沿用旧映射", "err", err)
			e.last = msg
		}
		return
	}
	next := make(map[string]string, len(samples))
	for _, s := range samples {
		pod, node := strings.TrimSpace(s.Metric["pod"]), strings.TrimSpace(s.Metric["node"])
		if pod == "" || node == "" {
			continue
		}
		next[strings.TrimSpace(s.Metric["namespace"])+"/"+pod] = node
	}
	// 指标源返回空不能覆盖旧映射：VM 抖动一下不该让所有告警瞬间失去 node
	if len(next) == 0 {
		logx.Infof("node 维度富化：kube_pod_info 返回 0 条，保留上一份映射（%d 条）", len(e.m))
		return
	}
	e.mu.Lock()
	e.m = next
	e.last = ""
	e.mu.Unlock()
	logx.Infof("node 维度富化：已加载 %d 个 pod 的节点映射", len(next))
}

// Size 当前映射条数，诊断用。
func (e *NodeEnricher) Size() int {
	if e == nil {
		return 0
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.m)
}
