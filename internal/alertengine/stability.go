package alertengine

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// 指纹稳定性的静态检查。
//
// 问题：alertd 的指纹由 series 的全部 label 计算。如果 label 里含"随对象
// 重建而变化"的值（Pod 名、容器 ID、Pod IP），同一个逻辑告警在每轮评估里
// 都是新指纹 —— `for` 状态永远从零开始，**告警永不触发，而且没有任何报错**。
//
// 这类问题只有真实运行才能发现（新 Pod 出现时 for 重置，日志里什么都看不到），
// 所以尽可能在加载规则时就提示出来。
//
// 不拒绝启动：按 pod 分组的告警有时是合理的（"每个 Pod 各自的内存水位"），
// 只是要知道它意味着"Pod 重建后重新计时"。

// hardUnstable 这些 label 的值必然随对象重建变化。
var hardUnstable = map[string]bool{
	"pod":          true,
	"pod_name":     true,
	"container_id": true,
	"uid":          true,
	"exported_pod": true,
}

// softUnstable 稳定性取决于数据源：
//   - node-exporter 的 instance 是节点 IP（稳定）
//   - kubelet / cadvisor 的 instance 是 "PodIP:port"（每次重建都变）
var softUnstable = map[string]bool{"instance": true}

var (
	byRe      = regexp.MustCompile(`(?i)\bby\s*\(([^)]*)\)`)
	withoutRe = regexp.MustCompile(`(?i)\bwithout\s*\(([^)]*)\)`)
)

// CheckFingerprintStability 返回可能不稳定的规则说明（空表示都没问题）。
//
// 只看 for > 0 的规则：for=0 的告警无论指纹怎么变都会立即触发，
// 不存在"永远等不到"的问题。
func CheckFingerprintStability(rules []Rule) []string {
	var out []string
	seen := map[string]bool{}

	for _, r := range rules {
		if r.For <= 0 {
			continue
		}
		hard, soft := unstableGroupingLabels(r.Expr)
		if len(hard) == 0 && len(soft) == 0 {
			continue
		}
		key := fmt.Sprintf("%s|%v|%v", r.ID, hard, soft)
		if seen[key] {
			continue
		}
		seen[key] = true

		if len(hard) > 0 {
			out = append(out, fmt.Sprintf(
				"规则「%s」（for=%s）按 %s 分组：这些标签在对象重建后会变，"+
					"同一逻辑告警会被当成新对象，for 永远走不完 —— 确认是否应改成按 service/namespace 聚合",
				r.Name, r.For, strings.Join(hard, "/")))
		}
		if len(soft) > 0 {
			out = append(out, fmt.Sprintf(
				"规则「%s」（for=%s）按 instance 分组：node-exporter 的 instance 是节点 IP（稳定），"+
					"但 kubelet/cadvisor 的 instance 是 PodIP:port（重建即变）—— 确认数据源",
				r.Name, r.For))
		}
	}
	sort.Strings(out)
	return out
}

// unstableGroupingLabels 从表达式里找出参与分组的易变标签。
//
// 规则：
//   - 出现在 `by (...)` 里 → 参与分组，保留在最终 series 的 label 上
//   - 出现在 `without (...)` 里 → 被移除，反而安全
//   - 两处都没有 → 裸指标，label 全保留（这里不做判断，误报太多）
func unstableGroupingLabels(expr string) (hard, soft []string) {
	bySet := map[string]bool{}
	for _, m := range byRe.FindAllStringSubmatch(expr, -1) {
		for _, l := range strings.Split(m[1], ",") {
			l = strings.ToLower(strings.TrimSpace(l))
			if l != "" {
				bySet[l] = true
			}
		}
	}
	if len(bySet) == 0 {
		return nil, nil
	}
	// without 里出现的标签是被移除的：如果同一标签既在 by 又在 without，
	// 以 without 为准（PromQL 不允许混用，但迁移来的表达式可能有历史残留）
	withoutSet := map[string]bool{}
	for _, m := range withoutRe.FindAllStringSubmatch(expr, -1) {
		for _, l := range strings.Split(m[1], ",") {
			l = strings.ToLower(strings.TrimSpace(l))
			if l != "" {
				withoutSet[l] = true
			}
		}
	}

	for l := range bySet {
		if withoutSet[l] {
			continue
		}
		if hardUnstable[l] {
			hard = append(hard, l)
		} else if softUnstable[l] {
			soft = append(soft, l)
		}
	}
	sort.Strings(hard)
	sort.Strings(soft)
	return hard, soft
}
