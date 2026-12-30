package core

// 发布域「版本对照」接口：GET /api/v1/delivery/sides。
//
// 两列语义（v0.11 / v0.13）：
//   - Target  = git key 里的目标版本（观察期主侧已写成 0.8.0 但还没 sync）
//   - Synced  = Argo CD status.sync.revision（实际已同步版本；chart 源下是 Chart.yaml version）
// 权重 90 / 10 是 git 常量，只展示不参与计算。

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/release"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// releaseSideView 是一侧（next 或 main）的对照视图。
type releaseSideView struct {
	Key          string `json:"key,omitempty"`
	ArgoApp      string `json:"argoApp,omitempty"`
	Target       string `json:"target,omitempty"` // git 目标版本
	Synced       string `json:"synced,omitempty"` // Argo CD sync.revision
	SyncStatus   string `json:"syncStatus,omitempty"`
	HealthStatus string `json:"healthStatus,omitempty"`
}

// releaseCompSidesView 是一个组件的两侧对照。
type releaseCompSidesView struct {
	Component string          `json:"component"`
	Next      releaseSideView `json:"next"`
	Main      releaseSideView `json:"main"`
}

// fillArgoSide 用 Argo CD 只读状态补 synced / syncStatus / healthStatus（未配置或查不到就留空）。
func (s *Server) fillArgoSide(ctx context.Context, v *releaseSideView) {
	if s.argoClient == nil || v.ArgoApp == "" {
		return
	}
	st, err := s.argoClient.GetApp(ctx, v.ArgoApp)
	if err != nil || st == nil {
		return
	}
	v.Synced = st.Revision
	v.SyncStatus = st.SyncStatus
	v.HealthStatus = st.HealthStatus
}

func (s *Server) handleDeliverySides(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseRead) && !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:read")
			return
		}
		apps, err := s.relStore.ListApps(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		chosen, _ := resolveReleaseApp(id, apps, r.URL.Query().Get("app"))
		if chosen == "" {
			writeJSON(w, http.StatusOK, map[string]any{
				"app": "", "components": []releaseCompSidesView{}, "weights": "90 / 10",
			})
			return
		}
		var app *release.ReleaseApp
		for i := range apps {
			if apps[i].ID == chosen {
				a := apps[i]
				app = &a
				break
			}
		}
		if app == nil {
			writeErr(w, http.StatusNotFound, "发布应用不存在")
			return
		}

		views := []releaseCompSidesView{}
		keys := []string{}
		// 目标版本（git key）需要读仓库：先准备好 repo 再拼 keys（单侧不读 next key）
		repo, status, msg := s.releaseAppRepo(r.Context(), app)
		if status != 0 {
			writeErr(w, status, msg)
			return
		}
		add := func(k string) string {
			if k != "" {
				keys = append(keys, k)
			}
			return k
		}
		if app.VersionMode == release.VersionModeIndependent {
			for _, cs := range app.SideList {
				views = append(views, releaseCompSidesView{
					Component: cs.Component,
					Next:      releaseSideView{Key: add(cs.Next.Key), ArgoApp: cs.Next.ArgoApp},
					Main:      releaseSideView{Key: add(cs.Main.Key), ArgoApp: cs.Main.ArgoApp},
				})
			}
		} else {
			single := release.IsSingleSide(app)
			for _, c := range app.Components {
				nk := add(release.ExpandKeyTemplate(app.Sides.Next.Key, c.ID))
				mk := add(release.ExpandKeyTemplate(app.Sides.Main.Key, c.ID))
				nextView := releaseSideView{Key: nk, ArgoApp: app.Sides.Next.ArgoApp}
				if single {
					// 单侧应用（无 next 侧，ADR 0008）：next 侧留空对象，前端显示「—（单侧）」
					nextView = releaseSideView{}
				}
				views = append(views, releaseCompSidesView{
					Component: c.ID,
					Next:      nextView,
					Main:      releaseSideView{Key: mk, ArgoApp: app.Sides.Main.ArgoApp},
				})
			}
		}

		vals, err := s.gitWriter.ReadValues(r.Context(), repo, keys)
		if err != nil {
			logx.Ctx(r.Context()).Error("读两侧目标版本失败", "err", err)
			writeErr(w, http.StatusBadGateway, "读 gitops 失败: "+err.Error())
			return
		}
		for i := range views {
			views[i].Next.Target = vals[views[i].Next.Key]
			views[i].Main.Target = vals[views[i].Main.Key]
			s.fillArgoSide(r.Context(), &views[i].Next)
			s.fillArgoSide(r.Context(), &views[i].Main)
		}
		sort.Slice(views, func(i, j int) bool { return views[i].Component < views[j].Component })
		writeJSON(w, http.StatusOK, map[string]any{
			"app": app.ID, "components": views, "weights": "90 / 10",
		})
	})(w, r)
}

// refreshVersionsForApp 扫一个应用的版本源（helm / git / image）。
// 返回新增版本数、被跳过的组件（[comp]:[type]）与失败状态（status!=0 时 msg 是原因）。
func (s *Server) refreshVersionsForApp(ctx context.Context, app *release.ReleaseApp) (added int, skipped []string, status int, msg string) {
	skipped = []string{}
	// helm index 同一份给所有 helm 组件复用（只拉一次）
	var index map[string][]release.HelmChartVersion
	needHelm := false
	for _, c := range app.Components {
		if c.VersionSource.Type == "helm" && strings.TrimSpace(c.VersionSource.Chart) != "" {
			needHelm = true
		}
	}
	if needHelm {
		if strings.TrimSpace(s.cfg.HelmRepoURL) == "" {
			return 0, skipped, http.StatusServiceUnavailable, "未配置 RELEASE_HELM_REPO_URL（helm 版本源）"
		}
		if s.helmFetcher == nil {
			return 0, skipped, http.StatusServiceUnavailable, "版本发现器未配置"
		}
		hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		raw, err := s.helmFetcher.FetchHelmIndex(hctx, s.cfg.HelmRepoURL)
		cancel()
		if err != nil {
			return 0, skipped, http.StatusBadGateway, err.Error()
		}
		idx, err := release.ParseHelmIndex(raw)
		if err != nil {
			return 0, skipped, http.StatusBadGateway, "解析 helm index 失败"
		}
		index = idx
	}
	for _, c := range app.Components {
		var vs []release.Version
		switch c.VersionSource.Type {
		case "helm":
			if strings.TrimSpace(c.VersionSource.Chart) == "" {
				skipped = append(skipped, c.ID+":helm")
				continue
			}
			vs = release.HelmVersionsFor(index, c.VersionSource.Chart, c.VersionSource.Constraint)
		case "git":
			if s.gitTagFetcher == nil {
				skipped = append(skipped, c.ID+":git")
				continue
			}
			tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			tags, err := s.gitTagFetcher.FetchTags(tctx, c.VersionSource.Chart)
			cancel()
			if err != nil {
				return added, skipped, http.StatusBadGateway, err.Error()
			}
			vs = release.GitVersionsFor(tags, c.VersionSource.Chart, c.VersionSource.Constraint)
		case "image":
			if s.imageTagFetcher == nil {
				skipped = append(skipped, c.ID+":image")
				continue
			}
			tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			tags, err := s.imageTagFetcher.FetchTags(tctx, c.VersionSource.Chart)
			cancel()
			if err != nil {
				return added, skipped, http.StatusBadGateway, err.Error()
			}
			vs = release.ImageVersionsFor(tags, c.VersionSource.Chart, c.VersionSource.Constraint)
		default:
			skipped = append(skipped, c.ID+":"+c.VersionSource.Type)
			continue
		}
		for i := range vs {
			vs[i].AppID = app.ID
			vs[i].Component = c.ID
		}
		n, err := s.relStore.UpsertVersions(ctx, app.ID, c.ID, vs)
		if err != nil {
			logx.Ctx(ctx).Error("保存版本失败", "err", err)
			return added, skipped, http.StatusInternalServerError, "保存版本失败"
		}
		added += n
	}
	return added, skipped, 0, ""
}

// handleRefreshDeliveryVersions 立即重扫版本源（POST /api/v1/delivery/versions/refresh）。
func (s *Server) handleRefreshDeliveryVersions(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseCreate) {
			writeErr(w, http.StatusForbidden, "需要 release:create")
			return
		}
		apps, err := s.relStore.ListApps(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		chosen, _ := resolveReleaseApp(id, apps, r.URL.Query().Get("app"))
		if chosen == "" {
			writeJSON(w, http.StatusOK, map[string]any{"app": "", "added": 0, "skipped": []string{}})
			return
		}
		var app *release.ReleaseApp
		for i := range apps {
			if apps[i].ID == chosen {
				a := apps[i]
				app = &a
				break
			}
		}
		if app == nil {
			writeErr(w, http.StatusNotFound, "发布应用不存在")
			return
		}
		added, skipped, status, msg := s.refreshVersionsForApp(r.Context(), app)
		if status != 0 {
			writeErr(w, status, msg)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"app": app.ID, "added": added, "skipped": skipped})
	})(w, r)
}

// startReleaseScan 周期扫所有发布应用的版本源（RELEASE_SCAN_INTERVAL，默认 5m）。
func (s *Server) startReleaseScan(ctx context.Context) {
	if s.relStore == nil {
		return
	}
	interval := s.releaseScanInterval
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.scanAllReleaseVersions(ctx)
			}
		}
	}()
}

func (s *Server) scanAllReleaseVersions(ctx context.Context) {
	apps, err := s.relStore.ListApps(ctx)
	if err != nil {
		logx.Ctx(ctx).Error("周期版本扫描读应用失败", "err", err)
		return
	}
	for i := range apps {
		if !apps[i].Enabled {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		added, skipped, status, msg := s.refreshVersionsForApp(cctx, &apps[i])
		cancel()
		if status != 0 {
			logx.Ctx(ctx).Warn("周期版本扫描失败", "app", apps[i].ID, "msg", msg)
			continue
		}
		logx.Ctx(ctx).Info("周期版本扫描完成", "app", apps[i].ID, "added", added, "skipped", len(skipped))
	}
}
