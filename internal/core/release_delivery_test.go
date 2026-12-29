package core

// GET /api/v1/delivery/sides 测试：目标版本（git key）与已同步版本（Argo CD sync.revision）分列。

import (
	"context"
	"errors"
	"testing"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/release"
)

func TestDeliverySidesLockedSingle(t *testing.T) {
	t.Setenv("RELEASE_GITOPS_TOKEN", "env-secret")
	s, f := newRelServer(t, []string{authz.ReleaseRead}, nil)
	seedServingApp(f)
	gw := &fakeGitWriter{values: map[string]string{
		"serving.chartVersion.next": "0.8.0",
		"serving.chartVersion.main": "0.7.0",
	}}
	ar := &fakeArgo{apps: map[string]*release.ArgoAppStatus{
		"test-serving-next": {SyncStatus: "Synced", HealthStatus: "Healthy", Revision: "0.8.0"},
		"test-serving":      {SyncStatus: "OutOfSync", HealthStatus: "Healthy", Revision: "0.7.0"},
	}}
	s.gitWriter = gw
	s.argoClient = ar

	rec := relReq(t, s, "GET", "/api/v1/delivery/sides", "")
	if rec.Code != 200 {
		t.Fatalf("期望 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["app"] != "serving" || body["weights"] != "90 / 10" {
		t.Fatalf("外层字段不对：%v", body)
	}
	comps := body["components"].([]any)
	if len(comps) != 1 {
		t.Fatalf("应 1 个组件：%v", comps)
	}
	c := comps[0].(map[string]any)
	next := c["next"].(map[string]any)
	main := c["main"].(map[string]any)
	if next["target"] != "0.8.0" || next["synced"] != "0.8.0" || next["syncStatus"] != "Synced" || next["healthStatus"] != "Healthy" {
		t.Fatalf("next 侧不对：%v", next)
	}
	if main["key"] != "serving.chartVersion.main" || main["target"] != "0.7.0" || main["synced"] != "0.7.0" || main["syncStatus"] != "OutOfSync" {
		t.Fatalf("main 侧不对：%v", main)
	}
	// 观察期语义：主侧目标 0.8.0 / 已同步 0.7.0 应能分别表示
	gw.values["serving.chartVersion.main"] = "0.8.0"
	rec = relReq(t, s, "GET", "/api/v1/delivery/sides", "")
	main = decodeBody(t, rec)["components"].([]any)[0].(map[string]any)["main"].(map[string]any)
	if main["target"] != "0.8.0" || main["synced"] != "0.7.0" {
		t.Fatalf("目标/已同步应分列：%v", main)
	}
}

func TestDeliverySidesWithoutArgoClient(t *testing.T) {
	t.Setenv("RELEASE_GITOPS_TOKEN", "env-secret")
	s, f := newRelServer(t, []string{authz.ReleaseRead}, nil)
	seedServingApp(f)
	s.gitWriter = &fakeGitWriter{values: map[string]string{
		"serving.chartVersion.next": "0.8.0", "serving.chartVersion.main": "0.7.0",
	}}
	s.argoClient = nil
	rec := relReq(t, s, "GET", "/api/v1/delivery/sides", "")
	if rec.Code != 200 {
		t.Fatalf("无 Argo client 也应 200：%d %s", rec.Code, rec.Body.String())
	}
	next := decodeBody(t, rec)["components"].([]any)[0].(map[string]any)["next"].(map[string]any)
	if next["target"] != "0.8.0" {
		t.Fatalf("target 仍应有：%v", next)
	}
	if v, ok := next["synced"]; ok && v != "" {
		t.Fatalf("无 argo 时 synced 应缺省：%v", next)
	}
}

func TestDeliverySidesLockedMultiExpandsTemplate(t *testing.T) {
	t.Setenv("RELEASE_GITOPS_TOKEN", "env-secret")
	s, f := newRelServer(t, []string{authz.ReleaseRead}, nil)
	f.apps["zhulong"] = &release.ReleaseApp{
		ID: "zhulong", Name: "珠龙", Owner: "serving-team", VersionMode: release.VersionModeLocked, Enabled: true,
		Repo: release.Repo{URL: "u", Branch: "master", File: "values.yaml",
			Auth: release.RepoAuth{Mode: release.AuthModeSSH, Source: release.CredSourceEnv, EnvRef: "RELEASE_GITOPS_TOKEN"}},
		Components: []release.Component{{ID: "api"}, {ID: "web"}},
		Sides: release.Sides{
			Next: release.SideTarget{Key: "zhulong.chartVersion.next.<component>", ArgoApp: "zhulong-next"},
			Main: release.SideTarget{Key: "zhulong.chartVersion.main.<component>", ArgoApp: "zhulong"},
		},
	}
	s.gitWriter = &fakeGitWriter{values: map[string]string{
		"zhulong.chartVersion.next.api": "1.6.0", "zhulong.chartVersion.main.api": "1.5.0",
		"zhulong.chartVersion.next.web": "2.3.2", "zhulong.chartVersion.main.web": "2.3.1",
	}}
	s.argoClient = &fakeArgo{apps: map[string]*release.ArgoAppStatus{
		"zhulong-next": {SyncStatus: "Synced", HealthStatus: "Healthy", Revision: "1.6.0"},
		"zhulong":      {SyncStatus: "OutOfSync", HealthStatus: "Healthy", Revision: "1.5.0"},
	}}
	rec := relReq(t, s, "GET", "/api/v1/delivery/sides?app=zhulong", "")
	if rec.Code != 200 {
		t.Fatalf("break 200: %d %s", rec.Code, rec.Body.String())
	}
	comps := decodeBody(t, rec)["components"].([]any)
	if len(comps) != 2 {
		t.Fatalf("应 2 个组件：%v", comps)
	}
	api := comps[0].(map[string]any)
	if api["component"] != "api" {
		t.Fatalf("按组件 id 排序：%v", api)
	}
	n := api["next"].(map[string]any)
	m := api["main"].(map[string]any)
	if n["key"] != "zhulong.chartVersion.next.api" || n["target"] != "1.6.0" || n["argoApp"] != "zhulong-next" {
		t.Fatalf("api next 不对：%v", n)
	}
	if m["key"] != "zhulong.chartVersion.main.api" || m["target"] != "1.5.0" || m["synced"] != "1.5.0" {
		t.Fatalf("api main 不对：%v", m)
	}
}

func TestDeliverySidesIndependentAndEmpty(t *testing.T) {
	t.Setenv("RELEASE_GITOPS_TOKEN", "env-secret")
	s, f := newRelServer(t, []string{authz.ReleaseRead}, nil)
	f.apps["platform"] = &release.ReleaseApp{
		ID: "platform", Name: "平台", Owner: "serving-team", VersionMode: release.VersionModeIndependent, Enabled: true,
		Repo: release.Repo{URL: "u", Branch: "master", File: "values.yaml",
			Auth: release.RepoAuth{Mode: release.AuthModeSSH, Source: release.CredSourceEnv, EnvRef: "RELEASE_GITOPS_TOKEN"}},
		Components: []release.Component{{ID: "a"}, {ID: "b"}},
		SideList: []release.ComponentSide{
			{Component: "a", Next: release.SideTarget{Key: "platform.a.chartVersion.next", ArgoApp: "platform-a-next"},
				Main: release.SideTarget{Key: "platform.a.chartVersion.main", ArgoApp: "platform-a"}},
			{Component: "b", Next: release.SideTarget{Key: "platform.b.chartVersion.next", ArgoApp: "platform-b-next"},
				Main: release.SideTarget{Key: "platform.b.chartVersion.main", ArgoApp: "platform-b"}},
		},
	}
	s.gitWriter = &fakeGitWriter{values: map[string]string{
		"platform.a.chartVersion.next": "2.2.0", "platform.a.chartVersion.main": "2.1.0",
		"platform.b.chartVersion.next": "1.8.0", "platform.b.chartVersion.main": "1.8.0",
	}}
	s.argoClient = &fakeArgo{apps: map[string]*release.ArgoAppStatus{
		"platform-a-next": {SyncStatus: "Synced", HealthStatus: "Healthy", Revision: "2.2.0"},
		"platform-a":      {SyncStatus: "OutOfSync", HealthStatus: "Healthy", Revision: "2.1.0"},
		"platform-b-next": {SyncStatus: "Synced", HealthStatus: "Healthy", Revision: "1.8.0"},
		"platform-b":      {SyncStatus: "Synced", HealthStatus: "Healthy", Revision: "1.8.0"},
	}}
	rec := relReq(t, s, "GET", "/api/v1/delivery/sides?app=platform", "")
	if rec.Code != 200 {
		t.Fatalf("200: %d %s", rec.Code, rec.Body.String())
	}
	comps := decodeBody(t, rec)["components"].([]any)
	if len(comps) != 2 {
		t.Fatalf("应 2 组件：%v", comps)
	}
	b := comps[1].(map[string]any)
	if b["component"] != "b" || b["next"].(map[string]any)["synced"] != "1.8.0" {
		t.Fatalf("independent 组件视图不对：%v", b)
	}

	// 无可见应用 → 空态
	s2, _ := newRelServer(t, []string{authz.ReleaseRead}, []string{"nobody"})
	rec = relReq(t, s2, "GET", "/api/v1/delivery/sides", "")
	body := decodeBody(t, rec)
	if body["app"] != "" || len(body["components"].([]any)) != 0 {
		t.Fatalf("空态不对：%v", body)
	}
}

// ---------- versions/refresh（helm 源） ----------

type fakeHelmFetcher struct {
	body    []byte
	err     error
	calls   int
	lastURL string
}

func (f *fakeHelmFetcher) FetchHelmIndex(_ context.Context, repoURL string) ([]byte, error) {
	f.calls++
	f.lastURL = repoURL
	if f.err != nil {
		return nil, f.err
	}
	return f.body, nil
}

const refreshIndex = `apiVersion: v1
entries:
  serving:
    - version: 0.7.0
      created: "2026-12-01T00:00:00Z"
    - version: 0.8.0
      created: "2026-12-29T14:02:00Z"
    - version: 0.8.1
      created: "2026-12-29T15:40:00Z"
`

func TestRefreshDeliveryVersionsHelm(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseRead, authz.ReleaseCreate}, nil)
	f.apps["serving"] = &release.ReleaseApp{
		ID: "serving", Name: "社区主站", Owner: "serving-team", VersionMode: release.VersionModeLocked, Enabled: true,
		Repo:       release.Repo{URL: "u", Branch: "master", File: "values.yaml"},
		Components: []release.Component{{ID: "serving", VersionSource: release.VersionSource{Type: "helm", Chart: "serving", Constraint: ">=0.8.0"}}},
	}
	s.cfg.HelmRepoURL = "http://nexus/helm"
	fetcher := &fakeHelmFetcher{body: []byte(refreshIndex)}
	s.helmFetcher = fetcher

	rec := relReq(t, s, "POST", "/api/v1/delivery/versions/refresh", "")
	if rec.Code != 200 {
		t.Fatalf("refresh 应 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["app"] != "serving" || body["added"].(float64) != 2 {
		t.Fatalf("应新增 2 个版本（0.8.0/0.8.1，0.7.0 被约束过滤）：%v", body)
	}
	if fetcher.lastURL != "http://nexus/helm" {
		t.Fatalf("应拉配置的 helm 仓库：%q", fetcher.lastURL)
	}
	if len(f.versions["serving"]) != 2 {
		t.Fatalf("版本应落库：%+v", f.versions["serving"])
	}
	// 再跑一次：不重复加
	rec = relReq(t, s, "POST", "/api/v1/delivery/versions/refresh", "")
	if decodeBody(t, rec)["added"].(float64) != 0 {
		t.Fatalf("重复 refresh 不应新增：%s", rec.Body.String())
	}
	// GET /delivery/versions 能看到
	rec = relReq(t, s, "GET", "/api/v1/delivery/versions", "")
	if vs := decodeBody(t, rec)["versions"].([]any); len(vs) != 2 {
		t.Fatalf("GET versions 应 2 条：%v", vs)
	}
}

func TestRefreshDeliveryVersionsErrors(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseRead, authz.ReleaseCreate}, nil)
	f.apps["serving"] = &release.ReleaseApp{
		ID: "serving", Name: "s", Owner: "serving-team", VersionMode: release.VersionModeLocked, Enabled: true,
		Repo:       release.Repo{URL: "u", Branch: "master", File: "values.yaml"},
		Components: []release.Component{{ID: "serving", VersionSource: release.VersionSource{Type: "helm", Chart: "serving"}}},
	}
	// 未配置 RELEASE_HELM_REPO_URL → 503
	if rec := relReq(t, s, "POST", "/api/v1/delivery/versions/refresh", ""); rec.Code != 503 {
		t.Fatalf("未配置 helm 仓应 503，得到 %d", rec.Code)
	}
	// 拉取失败 → 502
	s.cfg.HelmRepoURL = "http://nexus/helm"
	s.helmFetcher = &fakeHelmFetcher{err: errors.New("connection refused")}
	if rec := relReq(t, s, "POST", "/api/v1/delivery/versions/refresh", ""); rec.Code != 502 {
		t.Fatalf("拉取失败应 502，得到 %d", rec.Code)
	}
	// 无 release:create → 403
	s2, f2 := newRelServer(t, []string{authz.ReleaseRead}, nil)
	f2.apps["serving"] = f.apps["serving"]
	if rec := relReq(t, s2, "POST", "/api/v1/delivery/versions/refresh", ""); rec.Code != 403 {
		t.Fatalf("无 create 权应 403，得到 %d", rec.Code)
	}
	// 只有非 helm 源 → skipped，不需要 helm 仓（200 但 added=0）
	s3, f3 := newRelServer(t, []string{authz.ReleaseRead, authz.ReleaseCreate}, nil)
	s3.imageTagFetcher = nil // 模拟镜像源未配置 → 记 skipped 而不是去网络拉取
	f3.apps["platform"] = &release.ReleaseApp{
		ID: "platform", Name: "p", Owner: "serving-team", VersionMode: release.VersionModeIndependent, Enabled: true,
		Repo:       release.Repo{URL: "u", Branch: "master", File: "values.yaml"},
		Components: []release.Component{{ID: "a", VersionSource: release.VersionSource{Type: "image", Chart: "reg/a"}}},
	}
	rec := relReq(t, s3, "POST", "/api/v1/delivery/versions/refresh?app=platform", "")
	if rec.Code != 200 {
		t.Fatalf("image 源应 200（skipped）：%d %s", rec.Code, rec.Body.String())
	}
	if sk, _ := decodeBody(t, rec)["skipped"].([]any); len(sk) != 1 {
		t.Fatalf("应记 skipped：%s", rec.Body.String())
	}
}

// ---------- git / image 版本源 ----------

type fakeGitTagFetcher struct {
	tags map[string][]string
	err  error
}

func (f *fakeGitTagFetcher) FetchTags(_ context.Context, repoURL string) ([]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.tags[repoURL], nil
}

type fakeImageTagFetcher struct {
	tags map[string][]string
	err  error
}

func (f *fakeImageTagFetcher) FetchTags(_ context.Context, imageRepo string) ([]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.tags[imageRepo], nil
}

func TestRefreshDeliveryVersionsGitAndImage(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseRead, authz.ReleaseCreate}, nil)
	f.apps["platform"] = &release.ReleaseApp{
		ID: "platform", Name: "平台", Owner: "serving-team", VersionMode: release.VersionModeIndependent, Enabled: true,
		Repo: release.Repo{URL: "u", Branch: "master", File: "values.yaml"},
		Components: []release.Component{
			{ID: "a", VersionSource: release.VersionSource{Type: "git", Chart: "github.com/x/a", Constraint: ">=1.0.0"}},
			{ID: "b", VersionSource: release.VersionSource{Type: "image", Chart: "reg.example.com/ns/b", Constraint: ">=2.0.0"}},
			{ID: "c", VersionSource: release.VersionSource{Type: "weird", Chart: "x"}},
		},
	}
	s.gitTagFetcher = &fakeGitTagFetcher{tags: map[string][]string{
		"github.com/x/a": {"v0.9.0", "v1.1.0", "v1.0.0", "not-semver"},
	}}
	s.imageTagFetcher = &fakeImageTagFetcher{tags: map[string][]string{
		"reg.example.com/ns/b": {"2.0.0", "2.1.0", "1.9.0"},
	}}
	rec := relReq(t, s, "POST", "/api/v1/delivery/versions/refresh?app=platform", "")
	if rec.Code != 200 {
		t.Fatalf("refresh 应 200：%d %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["added"].(float64) != 4 {
		t.Fatalf("应新增 4 个版本（a: v1.1.0/v1.0.0；b: 2.1.0/2.0.0），实际 %v", body)
	}
	if sk, _ := body["skipped"].([]any); len(sk) != 1 || sk[0] != "c:weird" {
		t.Fatalf("未知类型应 skipped：%v", body["skipped"])
	}
	if len(f.versions["platform"]) != 4 {
		t.Fatalf("版本应落库 4 条：%+v", f.versions["platform"])
	}
}
