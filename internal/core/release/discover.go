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
	"net/url"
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
//
// 认证：
//   - Token：直接作为 Bearer 发（静态 token）
//   - Username/Password：先带 Basic 试；遇到 401 + `WWW-Authenticate: Bearer realm=...`
//     挑战时走 token 服务（Basic 换 access_token 再带 Bearer 重试）——ACR 即如此
type HTTPRegistryTagFetcher struct {
	Token    string // 可选：静态 Bearer token
	Username string // 可选：registry 账号（Basic / token 服务认证）
	Password string
	HC       *http.Client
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
	u := scheme + host + "/v2/" + name + "/tags/list"

	auth := ""
	if f.Token != "" {
		auth = "Bearer " + f.Token
	} else if f.Username != "" {
		auth = "Basic " + base64.StdEncoding.EncodeToString([]byte(f.Username+":"+f.Password))
	}
	tags, challenge, err := f.getTags(ctx, u, auth)
	if err == nil {
		return tags, nil
	}
	if challenge == "" {
		return nil, err
	}
	// 401 带 Bearer 挑战 → 去 token 服务换 access_token，再带 Bearer 重试一次
	tok, terr := f.bearerToken(ctx, challenge, name)
	if terr != nil {
		return nil, terr
	}
	tags, _, err = f.getTags(ctx, u, "Bearer "+tok)
	return tags, err
}

// getTags 发一次 tags/list；401 时把 WWW-Authenticate（挑战）一起返回，让调用方决定是否走 token 流程。
func (f *HTTPRegistryTagFetcher) getTags(ctx context.Context, u, auth string) (tags []string, challenge string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	hc := f.HC
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, resp.Header.Get("WWW-Authenticate"),
			fmt.Errorf("拉取镜像 tag 失败（%s）: %s", resp.Status, strings.TrimSpace(string(readN(resp.Body, 200))))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("拉取镜像 tag 失败（%s）: %s", resp.Status, strings.TrimSpace(string(readN(resp.Body, 200))))
	}
	var payload struct {
		Tags []string `json:"tags"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, "", err
	}
	return payload.Tags, "", nil
}

// bearerToken 按 `WWW-Authenticate: Bearer realm="...",service="...",scope="..."` 挑战，
// 拿账号密码（或匿名）去 token 服务换 access_token。
func (f *HTTPRegistryTagFetcher) bearerToken(ctx context.Context, challenge, repoName string) (string, error) {
	realm, service, scope := parseBearerChallenge(challenge)
	if realm == "" {
		return "", fmt.Errorf("registry 要求认证，但挑战里没有 Bearer realm（%s）；请配 RELEASE_REGISTRY_USERNAME / RELEASE_REGISTRY_PASSWORD 或 RELEASE_REGISTRY_TOKEN", challenge)
	}
	if scope == "" {
		scope = "repository:" + repoName + ":pull"
	}
	q := url.Values{}
	if service != "" {
		q.Set("service", service)
	}
	q.Set("scope", scope)
	u := realm
	if strings.Contains(realm, "?") {
		u += "&" + q.Encode()
	} else {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	if f.Username != "" {
		req.SetBasicAuth(f.Username, f.Password)
	}
	hc := f.HC
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry token 服务返回 %s: %s", resp.Status, strings.TrimSpace(string(readN(resp.Body, 200))))
	}
	var payload struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return "", err
	}
	tok := payload.Token
	if tok == "" {
		tok = payload.AccessToken
	}
	if tok == "" {
		return "", fmt.Errorf("registry token 服务未返回 token")
	}
	return tok, nil
}

// parseBearerChallenge 解析 `Bearer realm="...",service="...",scope="..."`（值可带或不带引号）。
func parseBearerChallenge(h string) (realm, service, scope string) {
	h = strings.TrimSpace(h)
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return "", "", ""
	}
	for _, part := range strings.Split(h[7:], ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		v := strings.Trim(strings.TrimSpace(kv[1]), `"`)
		switch strings.ToLower(strings.TrimSpace(kv[0])) {
		case "realm":
			realm = v
		case "service":
			service = v
		case "scope":
			scope = v
		}
	}
	return realm, service, scope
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
