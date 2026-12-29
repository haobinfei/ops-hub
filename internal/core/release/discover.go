package release

// 版本发现器的 helm 部分（PRD §5.2）：
//   - Nexus helm 仓匿名读 index.yaml（Argo CD 无该仓凭据已证）
//   - 按 versionSource.Chart 取版本 + versionSource.Constraint 过滤（semver）
// image registry / git tag 的源在后续接（先记 skipped）。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// HelmChartVersion 是 helm index.yaml 里一个版本条目。
type HelmChartVersion struct {
	Version string `yaml:"version"`
	Created string `yaml:"created"`
}

// ParseHelmIndex 解析 helm repo index.yaml → chart 名 → 版本列表。
func ParseHelmIndex(content []byte) (map[string][]HelmChartVersion, error) {
	var doc struct {
		Entries map[string][]HelmChartVersion `yaml:"entries"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, err
	}
	if doc.Entries == nil {
		doc.Entries = map[string][]HelmChartVersion{}
	}
	return doc.Entries, nil
}

// HelmVersionsFor 取某 chart 的版本（按 semver 约束过滤，按 semver 倒序）。
// 返回的 Version 只有 Version/Source/SourceRef/DiscoveredAt；AppID/Component 由调用方填。
func HelmVersionsFor(index map[string][]HelmChartVersion, chart, constraint string) []Version {
	out := []Version{}
	for _, it := range index[chart] {
		ver := strings.TrimSpace(it.Version)
		if ver == "" || !MatchConstraint(ver, constraint) {
			continue
		}
		out = append(out, Version{
			Version: ver, Source: "helm", SourceRef: chart, DiscoveredAt: strings.TrimSpace(it.Created),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, aok := ParseSemver(out[i].Version)
		b, bok := ParseSemver(out[j].Version)
		if aok && bok {
			return a.Compare(b) > 0
		}
		return out[i].Version > out[j].Version
	})
	return out
}

// HelmIndexFetcher 拉 helm index.yaml（测试注入 fake）。
type HelmIndexFetcher interface {
	FetchHelmIndex(ctx context.Context, repoURL string) ([]byte, error)
}

// HTTPHelmIndexFetcher 是匿名 HTTP GET 实现。
type HTTPHelmIndexFetcher struct {
	HC *http.Client
}

// FetchHelmIndex 拉取 {repoURL}/index.yaml（限 16MB）。
func (f *HTTPHelmIndexFetcher) FetchHelmIndex(ctx context.Context, repoURL string) ([]byte, error) {
	u := strings.TrimRight(repoURL, "/") + "/index.yaml"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	hc := f.HC
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("拉取 helm index 失败: %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}

// ---------- git tag 源（git ls-remote --tags） ----------

// GitTagFetcher 拉 git 仓库的 tag 列表（测试注入 fake）。
type GitTagFetcher interface {
	FetchTags(ctx context.Context, repoURL string) ([]string, error)
}

// GitCLITagFetcher 用 git 二进制 ls-remote --tags 实现（本地 git 已用于写入与读取）。
type GitCLITagFetcher struct {
	Token string // 可选：私有 github 仓的 token（走 http.extraHeader，不进 URL）
}

// FetchTags 列出远程 tag 名（去重、去掉 ^{} 解引用行）。
func (f *GitCLITagFetcher) FetchTags(ctx context.Context, repoURL string) ([]string, error) {
	args := []string{"-c", "credential.helper=", "-c", "core.askPass="}
	if f.Token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + f.Token))
		args = append(args, "-c", "http.extraHeader=Authorization: Basic "+basic)
	}
	args = append(args, "ls-remote", "--tags", repoURL)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/true")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("git ls-remote 失败: %s", msg)
	}
	return ParseGitLsRemoteTags(stdout.String()), nil
}

// ParseGitLsRemoteTags 解析 git ls-remote --tags 输出里的 tag 名（去 ^{}、去重、稳定顺序）。
func ParseGitLsRemoteTags(out string) []string {
	seen := map[string]bool{}
	tags := []string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		ref := fields[1]
		if !strings.HasPrefix(ref, "refs/tags/") {
			continue
		}
		ref = strings.TrimSuffix(strings.TrimPrefix(ref, "refs/tags/"), "^{}")
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		tags = append(tags, ref)
	}
	return tags
}

// GitVersionsFor 把 tag 列表按 semver 约束过滤（非 semver 的 tag 丢弃），按 semver 倒序。
func GitVersionsFor(tags []string, repoURL, constraint string) []Version {
	out := []Version{}
	for _, t := range tags {
		if _, ok := ParseSemver(t); !ok || !MatchConstraint(t, constraint) {
			continue
		}
		out = append(out, Version{Version: t, Source: "git", SourceRef: repoURL})
	}
	sortSemverDesc(out)
	return out
}

func sortSemverDesc(out []Version) {
	sort.SliceStable(out, func(i, j int) bool {
		a, aok := ParseSemver(out[i].Version)
		b, bok := ParseSemver(out[j].Version)
		if aok && bok {
			return a.Compare(b) > 0
		}
		return out[i].Version > out[j].Version
	})
}

// ---------- 镜像 tag 源（Docker Registry v2 tags/list） ----------

// ImageTagFetcher 拉镜像仓库 tag 列表（测试注入 fake）。
type ImageTagFetcher interface {
	FetchTags(ctx context.Context, imageRepo string) ([]string, error)
}

// HTTPRegistryTagFetcher 调 Docker Registry v2 的 tags/list（GET /v2/<name>/tags/list）。
type HTTPRegistryTagFetcher struct {
	Token string // 可选 Bearer token
	HC    *http.Client
}

// FetchTags 请求 {host}/v2/{name}/tags/list 并解析 tags。
func (f *HTTPRegistryTagFetcher) FetchTags(ctx context.Context, imageRepo string) ([]string, error) {
	imageRepo = strings.TrimSpace(imageRepo)
	scheme := "https://"
	rest := imageRepo
	if strings.HasPrefix(rest, "http://") {
		scheme = "http://"
		rest = strings.TrimPrefix(rest, "http://")
	} else if strings.HasPrefix(rest, "https://") {
		rest = strings.TrimPrefix(rest, "https://")
	}
	host, name, ok := splitImageRepo(rest)
	if !ok {
		return nil, fmt.Errorf("镜像 repo 需形如 <registry>/<namespace>/<name>：%s", imageRepo)
	}
	return f.getTags(ctx, scheme+host+"/v2/"+name+"/tags/list")
}

func (f *HTTPRegistryTagFetcher) getTags(ctx context.Context, u string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if f.Token != "" {
		req.Header.Set("Authorization", "Bearer "+f.Token)
	}
	hc := f.HC
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("拉取镜像 tag 失败（%s）: %s", resp.Status, strings.TrimSpace(string(readN(resp.Body, 200))))
	}
	var payload struct {
		Tags []string `json:"tags"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Tags, nil
}

func readN(r io.Reader, n int64) []byte {
	b, _ := io.ReadAll(io.LimitReader(r, n))
	return b
}

// splitImageRepo 把 registry/ns/name 拆成 host 与 name（host 必须含 "." 或 ":"，避免把 docker 官方短名当 registry）。
func splitImageRepo(imageRepo string) (string, string, bool) {
	parts := strings.SplitN(strings.TrimSpace(imageRepo), "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// ImageVersionsFor 把 tag 列表按 semver 约束过滤（非 semver 丢弃），按 semver 倒序。
func ImageVersionsFor(tags []string, imageRepo, constraint string) []Version {
	out := []Version{}
	for _, t := range tags {
		if _, ok := ParseSemver(t); !ok || !MatchConstraint(t, constraint) {
			continue
		}
		out = append(out, Version{Version: t, Source: "image", SourceRef: imageRepo})
	}
	sortSemverDesc(out)
	return out
}
