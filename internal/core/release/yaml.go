package release

// yaml.v3 Node 级的 key 读写（写 gitops 生效文件用）。
//
// 只改目标 key 的 scalar 值，保留文件里其它内容、注释与顺序 —— 不整文件模板化重写。
// 这样「只写有新值的 key」「回滚恢复本单写过的 key」都只是对几个 key 做 set。

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// SetYAMLKeys 把 yaml 文档里若干「点分 key 路径」设为指定字符串值。
// 例：{"serving.chartVersion.next": "0.8.0", "serving.chartVersion.main": "0.8.0"}
// 不存在的中间映射会自动补建；已有标量会被替换为字符串标量；其它节点原样保留。
func SetYAMLKeys(content []byte, sets map[string]string) ([]byte, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(content, &root); err != nil {
		return nil, err
	}
	if root.Kind == 0 {
		// 空文件：建一个空映射文档
		root = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return nil, fmt.Errorf("yaml 顶层不是文档节点")
	}
	m := root.Content[0]
	if m.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("yaml 顶层不是映射")
	}
	keys := make([]string, 0, len(sets))
	for k := range sets {
		keys = append(keys, k)
	}
	sort.Strings(keys) // 输出顺序稳定，便于单测与 diff
	for _, k := range keys {
		parts := strings.Split(k, ".")
		for i, p := range parts {
			if p == "" {
				return nil, fmt.Errorf("非法 key 路径：%q", k)
			}
			_ = i
		}
		if err := setYAMLPath(m, parts, sets[k]); err != nil {
			return nil, err
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&root); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

func setYAMLPath(m *yaml.Node, parts []string, val string) error {
	cur := m
	for i, p := range parts {
		if cur.Kind != yaml.MappingNode {
			return fmt.Errorf("key 路径 %s 的中间节点不是映射", strings.Join(parts[:i], "."))
		}
		var next *yaml.Node
		for j := 0; j+1 < len(cur.Content); j += 2 {
			if cur.Content[j].Value == p {
				next = cur.Content[j+1]
				break
			}
		}
		last := i == len(parts)-1
		if last {
			if next == nil {
				kn := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: p}
				vn := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: val}
				cur.Content = append(cur.Content, kn, vn)
				return nil
			}
			// 替换为字符串标量（清掉旧子节点 / 旧锚点样式，避免序列化出别名）
			next.Kind = yaml.ScalarNode
			next.Tag = "!!str"
			next.Value = val
			next.Content = nil
			next.Alias = nil
			next.Style = 0
			return nil
		}
		if next == nil {
			next = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			kn := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: p}
			cur.Content = append(cur.Content, kn, next)
		}
		if next.Kind != yaml.MappingNode {
			return fmt.Errorf("key 路径 %s 的节点不是映射", strings.Join(parts[:i+1], "."))
		}
		cur = next
	}
	return nil
}

// YAMLValues 按点分 key 路径读标量值；不存在的 key 返回空串（映射键顺序不关心）。
func YAMLValues(content []byte, keys []string) (map[string]string, error) {
	out := map[string]string{}
	var root yaml.Node
	if len(bytes.TrimSpace(content)) > 0 {
		if err := yaml.Unmarshal(content, &root); err != nil {
			return nil, err
		}
	}
	if len(root.Content) == 0 {
		for _, k := range keys {
			out[k] = ""
		}
		return out, nil
	}
	for _, k := range keys {
		cur := root.Content[0]
		found := true
		for _, p := range strings.Split(k, ".") {
			if cur.Kind != yaml.MappingNode {
				found = false
				break
			}
			var next *yaml.Node
			for j := 0; j+1 < len(cur.Content); j += 2 {
				if cur.Content[j].Value == p {
					next = cur.Content[j+1]
					break
				}
			}
			if next == nil {
				found = false
				break
			}
			cur = next
		}
		if found && cur.Kind == yaml.ScalarNode {
			out[k] = cur.Value
		} else {
			out[k] = ""
		}
	}
	return out, nil
}
