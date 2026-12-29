package release

// 仓库文件过滤（PRD §2A.3 连接仓库 第 1 步，v0.10 / v0.13）。
//
// 生效文件不允许手填：连接仓库后按下列规则返回「候选生效文件列表」，用户从列表里选。
//   1. 只认 *.yaml / *.yml（递归）；
//   2. 排除 .git/、templates/、charts/ 下的路径；
//   3. 路径含 secret 或 credential 的一律不列（如 values-secrets.yaml）；
//   4. 逐文件解析，只留含 chartVersion 键（任意嵌套层）的文件；
//   5. 单文件 > 1MB 跳过并记 skipped；解析失败跳过并记 skipped；
//   6. 按路径排序；超过 200 个的记 over_limit。

import (
	"bytes"
	"io"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// RepoFile 是待过滤的一个仓库文件（路径 + 内容）。
type RepoFile struct {
	Path    string
	Content []byte
}

// Skipped 是被跳过/排除的文件及原因（随 repo-files 响应返回，让人看得见）。
type Skipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// 跳过原因（repo-files 响应 skipped[].reason 的稳定词表）。
const (
	SkipNotYAML        = "not_yaml"
	SkipExcludedPath   = "excluded_path" // .git/ templates/ charts/
	SkipSecretPath     = "secret_path"   // 路径含 secret / credential
	SkipTooLarge       = "too_large"     // > MaxRepoFileBytes
	SkipParseError     = "parse_error"
	SkipNoChartVersion = "no_chart_version"
	SkipOverLimit      = "over_limit" // 超过 MaxRepoFiles
)

// FilterRepoFiles 按规则筛出候选生效文件（排序后的路径列表）与被跳过的文件。
// 纯函数：不碰 IO，便于单测（真实实现读 git 树的文件内容后喂这里）。
func FilterRepoFiles(files []RepoFile) (kept []string, skipped []Skipped) {
	type cand struct {
		path    string
		content []byte
	}
	cands := make([]cand, 0, len(files))
	for _, f := range files {
		p := normalizeRepoPath(f.Path)
		if p == "" {
			continue
		}
		lower := strings.ToLower(p)
		if !strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml") {
			skipped = append(skipped, Skipped{Path: p, Reason: SkipNotYAML})
			continue
		}
		if pathHasDir(p, ".git") || pathHasDir(p, "templates") || pathHasDir(p, "charts") {
			skipped = append(skipped, Skipped{Path: p, Reason: SkipExcludedPath})
			continue
		}
		if strings.Contains(lower, "secret") || strings.Contains(lower, "credential") {
			skipped = append(skipped, Skipped{Path: p, Reason: SkipSecretPath})
			continue
		}
		if len(f.Content) > MaxRepoFileBytes {
			skipped = append(skipped, Skipped{Path: p, Reason: SkipTooLarge})
			continue
		}
		has, err := ContainsChartVersion(f.Content)
		if err != nil {
			skipped = append(skipped, Skipped{Path: p, Reason: SkipParseError})
			continue
		}
		if !has {
			skipped = append(skipped, Skipped{Path: p, Reason: SkipNoChartVersion})
			continue
		}
		cands = append(cands, cand{path: p, content: f.Content})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].path < cands[j].path })
	if len(cands) > MaxRepoFiles {
		for _, c := range cands[MaxRepoFiles:] {
			skipped = append(skipped, Skipped{Path: c.path, Reason: SkipOverLimit})
		}
		cands = cands[:MaxRepoFiles]
	}
	sort.Slice(skipped, func(i, j int) bool { return skipped[i].Path < skipped[j].Path })
	kept = make([]string, 0, len(cands))
	for _, c := range cands {
		kept = append(kept, c.path)
	}
	return kept, skipped
}

// normalizeRepoPath 去掉 ./ 与开头 / 的噪音（仓库返回的相对路径）。
func normalizeRepoPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.TrimPrefix(p, "/")
	return p
}

// pathHasDir 判断路径里是否有名为 dir 的目录段（不含文件名本身）。
func pathHasDir(p, dir string) bool {
	parts := strings.Split(p, "/")
	for _, s := range parts[:len(parts)-1] {
		if s == dir {
			return true
		}
	}
	return false
}

// ContainsChartVersion 解析 YAML（可能多文档）并判断任意嵌套层是否出现 chartVersion 键。
// 空文档/空文件返回 (false, nil)；非法 YAML 返回错误（调用方记 parse_error 跳过）。
func ContainsChartVersion(content []byte) (bool, error) {
	if len(bytes.TrimSpace(content)) == 0 {
		return false, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(content))
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if nodeHasKey(&n, "chartVersion") {
			return true, nil
		}
	}
}

func nodeHasKey(n *yaml.Node, key string) bool {
	if n == nil {
		return false
	}
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, c := range n.Content {
			if nodeHasKey(c, key) {
				return true
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				return true
			}
			if nodeHasKey(n.Content[i+1], key) {
				return true
			}
		}
	case yaml.AliasNode:
		return nodeHasKey(n.Alias, key)
	}
	return false
}
