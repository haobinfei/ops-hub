// Package discover 从 Git 仓库里找出 Terraform 根模块，供平台自动登记工作区。
//
// 判据只有一条：目录里某个 .tf 文件含 `backend "s3"`。
// 这条判据很窄，但正是我们要的 —— modules/ 下的目录没有 backend，不该被当成根模块；
// 有 backend 的目录才需要独立一份 state，也就才需要一条工作区记录。
package discover

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"
)

// Repo 是一个 GitLab 仓库的定位信息。
type Repo struct {
	Base        string // https://gitlab.ss-vip.cn
	ProjectPath string // 17853309409/ops-infra
	Name        string // ops-infra（用于推导工作区名）
}

// ParseRepoURL 解析仓库地址。只支持 http(s)，SSH 形式让调用方换掉 ——
// 平台扫描走 HTTPS + token，不碰 SSH 私钥。
func ParseRepoURL(raw string) (Repo, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return Repo{}, fmt.Errorf("仓库地址不可解析: %s", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return Repo{}, fmt.Errorf("只支持 http(s) 仓库地址: %s", raw)
	}
	p := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git")
	if p == "" {
		return Repo{}, fmt.Errorf("仓库地址缺少项目路径: %s", raw)
	}
	return Repo{
		Base:        u.Scheme + "://" + u.Host,
		ProjectPath: p,
		Name:        path.Base(p),
	}, nil
}

// Module 是一个被识别出来的根模块。
type Module struct {
	Path     string // aliyun/dev/ecs-spot
	Evidence string // 哪个文件里发现了 backend 块
}

type Client struct {
	Token string
	HC    *http.Client
}

func NewClient(token string) *Client {
	return &Client{Token: token, HC: &http.Client{Timeout: 30 * time.Second}}
}

type treeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

// Scan 找出仓库里所有根模块。
//
// 分两步：先递归列文件树（一次分页请求），再只对「含 .tf 的目录」拉 1~2 个文件确认
// backend 块。不 clone 整个仓库 —— 扫描只需要元数据，克隆几十 MB 没必要。
func (c *Client) Scan(ctx context.Context, repo Repo, ref string) ([]Module, error) {
	if ref == "" {
		ref = "main"
	}
	files, err := c.listFiles(ctx, repo, ref)
	if err != nil {
		return nil, err
	}

	// 按目录聚合候选文件：优先 versions.tf / main.tf / backend.tf
	cand := map[string][]string{}
	for _, f := range files {
		if !strings.HasSuffix(f, ".tf") {
			continue
		}
		dir := path.Dir(f)
		if dir == "." {
			dir = ""
		}
		cand[dir] = append(cand[dir], f)
	}

	dirs := make([]string, 0, len(cand))
	for d := range cand {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	var out []Module
	for _, d := range dirs {
		ordered := orderCandidates(cand[d])
		for _, f := range ordered {
			body, err := c.fileRaw(ctx, repo, ref, f)
			if err != nil {
				continue
			}
			if hasBackendBlock(body) {
				out = append(out, Module{Path: d, Evidence: f})
				break
			}
		}
	}
	return out, nil
}

// orderCandidates 让最可能命中 backend 的文件先被读：少一次请求就少一点延迟。
func orderCandidates(files []string) []string {
	weight := func(f string) int {
		b := path.Base(f)
		switch b {
		case "versions.tf":
			return 0
		case "backend.tf":
			return 1
		case "main.tf":
			return 2
		}
		return 3
	}
	sort.Slice(files, func(i, j int) bool { return weight(files[i]) < weight(files[j]) })
	return files
}

func (c *Client) listFiles(ctx context.Context, repo Repo, ref string) ([]string, error) {
	var out []string
	for page := 1; page <= 50; page++ {
		u := fmt.Sprintf("%s/api/v4/projects/%s/repository/tree?recursive=true&ref=%s&per_page=100&page=%d",
			repo.Base, url.PathEscape(repo.ProjectPath), url.QueryEscape(ref), page)
		body, err := c.get(ctx, u)
		if err != nil {
			return nil, err
		}
		var entries []treeEntry
		if err := json.Unmarshal(body, &entries); err != nil {
			return nil, fmt.Errorf("解析文件树失败: %w", err)
		}
		for _, e := range entries {
			if e.Type == "blob" {
				out = append(out, e.Path)
			}
		}
		if len(entries) < 100 {
			break
		}
	}
	return out, nil
}

func (c *Client) fileRaw(ctx context.Context, repo Repo, ref, file string) (string, error) {
	u := fmt.Sprintf("%s/api/v4/projects/%s/repository/files/%s/raw?ref=%s",
		repo.Base, url.PathEscape(repo.ProjectPath), url.PathEscape(file), url.QueryEscape(ref))
	body, err := c.get(ctx, u)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func (c *Client) get(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("PRIVATE-TOKEN", c.Token)
	}
	resp, err := c.HC.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		// deploy token（gitlab+deploy-token-N）只能做 git clone，调 API 一律 401。
		// 这个错必须说清，否则会以为是地址或项目路径写错了。
		return nil, fmt.Errorf("仓库令牌无 API 权限：deploy token 只能 clone，扫描需要 read_api 的项目访问令牌")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s → %d: %s", u, resp.StatusCode, firstLine(string(body)))
	}
	return body, nil
}

// hasBackendBlock 判断文件里是否有 backend 块。
//
// 不用 HCL 解析器：这里只需要一个信号，而 terraform-config-inspect 会引入整个 HCL 依赖。
// 匹配 `backend "xxx"` 后面跟 `{`，容忍换行与注释行。
func hasBackendBlock(src string) bool {
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if strings.Contains(trimmed, "backend") && strings.Contains(trimmed, "{") {
			if i := strings.Index(trimmed, "backend"); i >= 0 {
				rest := trimmed[i+len("backend"):]
				if strings.Contains(rest, "{") {
					return true
				}
			}
		}
	}
	return false
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// EnvFromPath 从目录名里取环境：aliyun/dev/ecs-spot → dev。
// 取不到就退回 staging 以外的最小假设：报错让调用方显式指定，别猜。
func EnvFromPath(p string) (string, error) {
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case "dev", "staging", "prod":
			return seg, nil
		}
	}
	return "", fmt.Errorf("无法从目录 %s 推断环境（期望含 dev/staging/prod 段）", p)
}
