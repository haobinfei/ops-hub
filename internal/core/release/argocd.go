package release

// Argo CD 客户端（PRD §5.2 / ADR 0007）。
//
// 权限边界：
//   - 读：GET /api/v1/applications/{name}（ARGOCD_TOKEN 只读 token）
//   - 写：**只有** POST /api/v1/applications/{name}/sync（ARGOCD_SYNC_TOKEN 写 token，body 带 prune）
//   - 不调 rollback、不删资源、不改 Application 对象（红线 1）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// ArgoAppStatus 是收敛判定需要的 Application 状态（只读）。
type ArgoAppStatus struct {
	Name           string `json:"name"`
	SyncStatus     string `json:"syncStatus"`     // Synced / OutOfSync
	HealthStatus   string `json:"healthStatus"`   // Healthy / Progressing / Degraded
	Revision       string `json:"revision"`       // status.sync.revision（chart 源下等于 Chart.yaml version）
	TargetRevision string `json:"targetRevision"` // spec.source.targetRevision（来自 gitops values）
	Automated      bool   `json:"automated"`      // spec.syncPolicy.automated 是否存在（业务 app 应为 false）
}

// ArgoAppInfo 是 Argo CD 里的一个 Application（向导「绑定 Argo CD 应用」下拉用，只读）。
type ArgoAppInfo struct {
	Name           string `json:"name"`
	Project        string `json:"project,omitempty"`
	Namespace      string `json:"namespace,omitempty"`   // spec.destination.namespace
	ReleaseUnit    string `json:"releaseUnit,omitempty"` // 注解 platform.io/release-unit
	TargetRevision string `json:"targetRevision,omitempty"`
}

// ArgoClient 是平台对 Argo CD 的最小接口（测试注入 fake）。
type ArgoClient interface {
	GetApp(ctx context.Context, name string) (*ArgoAppStatus, error)
	// ListApps 列出全部 Application（只读；发布应用向导绑定用）。
	ListApps(ctx context.Context) ([]ArgoAppInfo, error)
	Sync(ctx context.Context, name string, prune bool) error
}

// HTTPArgoClient 是基于 REST 的实现。
type HTTPArgoClient struct {
	BaseURL   string // 如 http://argocd-server.argocd
	ReadToken string // ARGOCD_TOKEN
	SyncToken string // ARGOCD_SYNC_TOKEN（只给 get + sync）
	HC        *http.Client
}

func (c *HTTPArgoClient) httpClient() *http.Client {
	if c.HC != nil {
		return c.HC
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (c *HTTPArgoClient) base() string { return strings.TrimRight(c.BaseURL, "/") }

// GetApp 读 Application 状态（只读）。
func (c *HTTPArgoClient) GetApp(ctx context.Context, name string) (*ArgoAppStatus, error) {
	tok := c.ReadToken
	if tok == "" {
		tok = c.SyncToken
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base()+"/api/v1/applications/"+url.PathEscape(name), nil)
	if err != nil {
		return nil, err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("Application %s 不存在", name)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Argo CD 返回 %s: %s", resp.Status, snippet(body))
	}
	var payload struct {
		Spec struct {
			Source struct {
				TargetRevision string `json:"targetRevision"`
			} `json:"source"`
			SyncPolicy struct {
				Automated json.RawMessage `json:"automated"`
			} `json:"syncPolicy"`
		} `json:"spec"`
		Status struct {
			Sync struct {
				Status   string `json:"status"`
				Revision string `json:"revision"`
			} `json:"sync"`
			Health struct {
				Status string `json:"status"`
			} `json:"health"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("解析 Argo CD 响应失败: %w", err)
	}
	auto := strings.TrimSpace(string(payload.Spec.SyncPolicy.Automated))
	return &ArgoAppStatus{
		Name:           name,
		SyncStatus:     payload.Status.Sync.Status,
		HealthStatus:   payload.Status.Health.Status,
		Revision:       payload.Status.Sync.Revision,
		TargetRevision: payload.Spec.Source.TargetRevision,
		Automated:      auto != "" && auto != "null",
	}, nil
}

// ListApps 列出全部 Application（只读；GET /api/v1/applications）。
// 只取向导选题需要的字段（name / project / dest namespace / release-unit 注解 / targetRevision），
// 响应体可能较大（每个 Application 带 last-applied-configuration 注解），限 8MB。
func (c *HTTPArgoClient) ListApps(ctx context.Context) ([]ArgoAppInfo, error) {
	tok := c.ReadToken
	if tok == "" {
		tok = c.SyncToken
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base()+"/api/v1/applications", nil)
	if err != nil {
		return nil, err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Argo CD 返回 %s: %s", resp.Status, snippet(body))
	}
	var payload struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				Project     string `json:"project"`
				Destination struct {
					Namespace string `json:"namespace"`
				} `json:"destination"`
				Source struct {
					TargetRevision string `json:"targetRevision"`
				} `json:"source"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("解析 Argo CD 响应失败: %w", err)
	}
	out := make([]ArgoAppInfo, 0, len(payload.Items))
	for _, it := range payload.Items {
		if it.Metadata.Name == "" {
			continue
		}
		out = append(out, ArgoAppInfo{
			Name:           it.Metadata.Name,
			Project:        it.Spec.Project,
			Namespace:      it.Spec.Destination.Namespace,
			ReleaseUnit:    it.Metadata.Annotations["platform.io/release-unit"],
			TargetRevision: it.Spec.Source.TargetRevision,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Sync 触发一次同步（唯一的写操作）。prune=true 保持原 automated.prune 的行为。
func (c *HTTPArgoClient) Sync(ctx context.Context, name string, prune bool) error {
	if c.SyncToken == "" {
		return fmt.Errorf("未配置 ARGOCD_SYNC_TOKEN")
	}
	bodyBytes, _ := json.Marshal(map[string]any{"prune": prune})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.base()+"/api/v1/applications/"+url.PathEscape(name)+"/sync", bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.SyncToken)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("调 sync 失败（%s）: %s", resp.Status, snippet(body))
	}
	return nil
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
