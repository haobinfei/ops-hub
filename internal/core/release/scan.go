package release

// 从生效文件读组件（「从仓库读取组件」scan 的纯逻辑，PRD §2A.3 v0.10）。
//
// 识别三种既有的 chartVersion 写法（与 values.yaml 现状、原型 mock 一致）：
//   1. serving.chartVersion.{next,main}: 0.8.0          → 组件 serving（locked 单组件）
//   2. zhulong.chartVersion.{next,main}.api: 1.5.0      → 组件 api（locked 多组件）
//   3. platform.a.chartVersion.{next,main}: 2.2.0       → 组件 a（independent）
// 规则：chartVersion 的父路径深度=1 → locked；>=2（<app>.<component>.chartVersion）→ independent 提示。
// 这里只读文件结构与 key 路径；Argo CD 应用名来自注解（后续接入 Argo CD 客户端后再补）。

import (
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// ScannedComponent 是从生效文件读出的一个组件与它的两侧 key。
type ScannedComponent struct {
	ID      string `json:"id"`
	NextKey string `json:"nextKey"`
	MainKey string `json:"mainKey"`
}

// ScanResult 是 scan 的结果（组件草稿 + 推断的 versionMode）。
type ScanResult struct {
	Components      []ScannedComponent `json:"components"`
	VersionModeHint string             `json:"versionModeHint,omitempty"`
}

// ScanComponents 解析生效文件里的 chartVersion 结构（可能有多个嵌套位置）。
func ScanComponents(content []byte) (ScanResult, error) {
	res := ScanResult{VersionModeHint: VersionModeLocked}
	var root yaml.Node
	if err := yaml.Unmarshal(content, &root); err != nil {
		return res, err
	}
	if len(root.Content) == 0 {
		return res, nil
	}
	seen := map[string]bool{}
	independent := false
	var walk func(n *yaml.Node, path []string)
	walk = func(n *yaml.Node, path []string) {
		if n == nil {
			return
		}
		switch n.Kind {
		case yaml.DocumentNode:
			for _, c := range n.Content {
				walk(c, path)
			}
		case yaml.SequenceNode:
			for _, c := range n.Content {
				walk(c, path)
			}
		case yaml.MappingNode:
			var cv *yaml.Node
			for i := 0; i+1 < len(n.Content); i += 2 {
				if n.Content[i].Value == "chartVersion" {
					cv = n.Content[i+1]
					break
				}
			}
			if cv != nil && cv.Kind == yaml.MappingNode && len(path) > 0 {
				prefix := strings.Join(path, ".")
				if len(path) > 1 {
					independent = true
				}
				var nextN, mainN *yaml.Node
				for i := 0; i+1 < len(cv.Content); i += 2 {
					switch cv.Content[i].Value {
					case "next":
						nextN = cv.Content[i+1]
					case "main":
						mainN = cv.Content[i+1]
					}
				}
				// 有没有 next 侧只看 chartVersion 下有没有 next 键（单侧发布判定，ADR 0008）：
				// 没有 next 键 → NextKey 留空，向导按「仅主侧（无小流量侧）」展示。
				nextScalar := nextN != nil && nextN.Kind == yaml.ScalarNode
				mainScalar := mainN != nil && mainN.Kind == yaml.ScalarNode
				if nextScalar || mainScalar {
					// 单组件（serving）或 <app>.<component>.chartVersion（independent）
					id := path[len(path)-1]
					if !seen[id] {
						seen[id] = true
						sc := ScannedComponent{ID: id}
						if nextScalar {
							sc.NextKey = prefix + ".chartVersion.next"
						}
						if mainScalar {
							sc.MainKey = prefix + ".chartVersion.main"
						}
						res.Components = append(res.Components, sc)
					}
					return
				}
				// 多组件：chartVersion.{next,main} 下是按组件 id 的映射
				nextMap := nextN != nil && nextN.Kind == yaml.MappingNode
				mainMap := mainN != nil && mainN.Kind == yaml.MappingNode
				ids := map[string]bool{}
				for _, sideN := range []*yaml.Node{nextN, mainN} {
					if sideN != nil && sideN.Kind == yaml.MappingNode {
						for i := 0; i+1 < len(sideN.Content); i += 2 {
							ids[sideN.Content[i].Value] = true
						}
					}
				}
				for id := range ids {
					if seen[id] {
						continue
					}
					seen[id] = true
					sc := ScannedComponent{ID: id}
					if nextMap {
						sc.NextKey = prefix + ".chartVersion.next." + id
					}
					if mainMap {
						sc.MainKey = prefix + ".chartVersion.main." + id
					}
					res.Components = append(res.Components, sc)
				}
				return
			}
			for i := 0; i+1 < len(n.Content); i += 2 {
				walk(n.Content[i+1], append(path, n.Content[i].Value))
			}
		}
	}
	walk(&root, nil)
	sort.Slice(res.Components, func(i, j int) bool { return res.Components[i].ID < res.Components[j].ID })
	if independent {
		res.VersionModeHint = VersionModeIndependent
	}
	return res, nil
}

// ScannedAppID 返回该组件所属的应用顶层 key（chartVersion 路径的首段）：
// serving.chartVersion.next → serving；zhulong.chartVersion.next.api → zhulong；
// platform.a.chartVersion.next → platform。
func ScannedAppID(c ScannedComponent) string {
	key := c.NextKey
	if key == "" {
		key = c.MainKey
	}
	if i := strings.Index(key, "."); i >= 0 {
		return key[:i]
	}
	return key
}

// FilterScannedByApp 只保留属于该应用 id 的组件（顶层 key == appID）。
// appID 为空时原样返回（老行为：返回文件里所有 chartVersion 结构）。
// 背景（2026-12-30 用户反馈）：gitops values.yaml 里只有 serving 的 chartVersion 结构，
// 新建 authsphere 应用时 scan 不带/不校验 app id，会把 serving 的组件当 authsphere 的返回。
func FilterScannedByApp(comps []ScannedComponent, appID string) []ScannedComponent {
	if appID == "" || len(comps) == 0 {
		return comps
	}
	out := make([]ScannedComponent, 0, len(comps))
	for _, c := range comps {
		if ScannedAppID(c) == appID {
			out = append(out, c)
		}
	}
	return out
}

// SideKeyTemplate 把一组扫描出的 key 归约成 locked 多组件的 <component> 模板（第一条命中的组件）。
// 例：zhulong.chartVersion.next.api → zhulong.chartVersion.next.<component>
func SideKeyTemplate(kind, firstKey, component string) string {
	if component == "" || firstKey == "" {
		return firstKey
	}
	if strings.HasSuffix(firstKey, "."+component) {
		return strings.TrimSuffix(firstKey, "."+component) + "." + ComponentPlaceholder
	}
	// 形如 zhulong.chartVersion.next.<component> 已经带占位符的也原样返回
	return firstKey
}
