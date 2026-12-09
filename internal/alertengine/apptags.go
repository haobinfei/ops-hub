package alertengine

// 给告警补 catalog 身份（app-id / service / owner）。
//
// 为什么在投递层做，而不是在规则里：
//   - 规则有 85 条，靠人记得写 `* on(namespace,pod) group_left(...) kube_pod_labels`
//     一定会漏；新增规则更容易忘；
//   - 有些规则的分组维度里根本没有 pod（比如按 service 聚合的应用指标），
//     表达式层面补不出来，只能按 deployment 反查；
//   - 补一次所有告警都受益，工单和告警页才能按应用聚合。
//
// 这与 NodeEnricher 是同一套思路（先补维度，再投递），只是数据源不同：
//   - pod 维度：kube_pod_labels（KSM 导出 pod 上的 platform.io/* 标签）
//   - service 维度：kube_deployment_labels（应用指标按 service 聚合时没有 pod）
//
// 查不到的应用直接跳过——不编造身份。编错的 app-id 会让「同一个应用的两条告警」
// 被算成两个应用，比没有更糟。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// catalog 标签很少变，60 秒足够；比 node 映射的 30 秒更宽松，因为它跟着发版走。
const appMapTTL = 60 * time.Second

// 写进事件标签的 key，与 KSM 导出的名字保持一致，
// 这样 core 侧的提取逻辑不用区分「规则自带的」和「富化补的」。
const (
	lblAppID      = "label_platform_io_app_id"
	lblAppService = "label_platform_io_service"
	lblAppOwner   = "label_platform_io_owner"
	// tier 只在 deployment 上有（pods 的 allowlist 没配它），
	// 所以按 pod 命中的告警要靠 service 反查补上。
	lblAppTier = "label_platform_io_tier"
)

type appIdentity struct {
	ID      string
	Service string
	Owner   string
	Tier    string
}

// AppEnricher 维护 (ns,pod) 与 (ns,deployment) 两张映射表。
type AppEnricher struct {
	vm      *VMClient
	cluster string

	mu   sync.RWMutex
	pods map[string]appIdentity // "ns/pod"
	deps map[string]appIdentity // "ns/deployment"
	at   time.Time
	last string
}

// NewAppEnricher cluster 为空表示不限集群（单集群部署时省掉一个过滤条件）。
func NewAppEnricher(vm *VMClient, cluster string) *AppEnricher {
	return &AppEnricher{
		vm:      vm,
		cluster: strings.TrimSpace(cluster),
		pods:    map[string]appIdentity{},
		deps:    map[string]appIdentity{},
	}
}

// Enrich 就地把 catalog 身份写进事件标签；补不上就原样返回。
//
// 已经有 app-id 的不覆盖 —— 那是规则自己 group 出来的，比我们猜的准。
func (e *AppEnricher) Enrich(ctx context.Context, labels map[string]string) {
	if e == nil || len(labels) == 0 {
		return
	}
	if strings.TrimSpace(labels[lblAppID]) != "" {
		return
	}

	ns := strings.TrimSpace(labels["namespace"])
	pod := strings.TrimSpace(labels["pod"])
	// 应用指标常常只带 service，没有 pod
	svc := strings.TrimSpace(labels["service"])
	if svc == "" {
		svc = strings.TrimSpace(labels["deployment"])
	}

	if pod == "" && svc == "" {
		return
	}

	id, ok := e.lookup(ctx, ns, pod, svc)
	if !ok {
		return
	}
	labels[lblAppID] = id.ID
	if id.Service != "" {
		labels[lblAppService] = id.Service
	}
	if id.Owner != "" {
		labels[lblAppOwner] = id.Owner
	}
	if id.Tier != "" {
		labels[lblAppTier] = id.Tier
	}
}

func (e *AppEnricher) lookup(ctx context.Context, ns, pod, svc string) (appIdentity, bool) {
	if id, ok := e.find(ns, pod, svc); ok {
		return id, true
	}
	// 没命中就刷一次（可能是刚发版、新 pod）。刷新有 TTL，风暴时不会打爆 VM。
	e.refresh(ctx)
	return e.find(ns, pod, svc)
}

func (e *AppEnricher) find(ns, pod, svc string) (appIdentity, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if pod != "" {
		if id, ok := e.pods[ns+"/"+pod]; ok {
			return id, true
		}
	}
	if svc != "" {
		if id, ok := e.deps[ns+"/"+svc]; ok {
			return id, true
		}
	}
	// namespace 缺失时（有些指标不带 ns）按名字唯一匹配兜底
	if ns == "" {
		m := e.pods
		key := pod
		if key == "" {
			m, key = e.deps, svc
		}
		for k, id := range m {
			if strings.HasSuffix(k, "/"+key) {
				return id, true
			}
		}
	}
	return appIdentity{}, false
}

func (e *AppEnricher) refresh(ctx context.Context) {
	e.mu.Lock()
	if time.Since(e.at) < appMapTTL {
		e.mu.Unlock()
		return
	}
	e.at = time.Now()
	e.mu.Unlock()

	pods := e.fetch(ctx, "kube_pod_labels", "pod")
	deps := e.fetch(ctx, "kube_deployment_labels", "deployment")
	if pods == nil && deps == nil {
		return // 拉取全失败，沿用旧映射
	}

	// pod 侧没有 tier，用 service 去 deployment 表里借一个
	if pods != nil && deps != nil {
		for k, id := range pods {
			if id.Tier != "" || id.Service == "" {
				continue
			}
			ns := k[:strings.Index(k, "/")]
			if d, ok := deps[ns+"/"+id.Service]; ok {
				id.Tier = d.Tier
				pods[k] = id
			}
		}
	}

	e.mu.Lock()
	if pods != nil {
		e.pods = pods
	}
	if deps != nil {
		e.deps = deps
	}
	e.mu.Unlock()
}

// fetch 拉一张映射表。返回 nil 表示这次失败（调用方保留旧数据）。
func (e *AppEnricher) fetch(ctx context.Context, metric, keyLabel string) map[string]appIdentity {
	// 只取带 app-id 的序列：没打标签的对象不该进映射表（否则会覆盖成空值）
	expr := fmt.Sprintf(`%s{%s!=""}`, metric, lblAppID)
	if e.cluster != "" {
		expr = fmt.Sprintf(`%s{%s!="",cluster=%q}`, metric, lblAppID, e.cluster)
	}
	samples, err := e.vm.Query(ctx, expr)
	if err != nil {
		if msg := err.Error(); msg != e.last {
			logx.Errorf("catalog 维度富化：拉取 %s 失败，沿用旧映射: %v", metric, err)
			e.last = msg
		}
		return nil
	}

	out := make(map[string]appIdentity, len(samples))
	for _, s := range samples {
		ns := strings.TrimSpace(s.Metric["namespace"])
		key := strings.TrimSpace(s.Metric[keyLabel])
		if key == "" {
			continue
		}
		out[ns+"/"+key] = appIdentity{
			ID:      strings.TrimSpace(s.Metric[lblAppID]),
			Service: strings.TrimSpace(s.Metric[lblAppService]),
			Owner:   strings.TrimSpace(s.Metric[lblAppOwner]),
			Tier:    strings.TrimSpace(s.Metric[lblAppTier]),
		}
	}
	return out
}
