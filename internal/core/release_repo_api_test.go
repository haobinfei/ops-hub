package core

// 发布域「连接仓库 / 读组件 / 落地检查 / 可用版本」接口测试（fakeRepoSource 注入，不连 git 网络）。

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/release"
)

type fakeRepoSource struct {
	files    map[string]string
	readErr  error
	lastRepo release.Repo
}

func (f *fakeRepoSource) ReadFiles(_ context.Context, repo release.Repo) ([]release.RepoFile, error) {
	f.lastRepo = repo
	if f.readErr != nil {
		return nil, f.readErr
	}
	out := []release.RepoFile{}
	for p, c := range f.files {
		out = append(out, release.RepoFile{Path: p, Content: []byte(c)})
	}
	return out, nil
}

func (f *fakeRepoSource) ReadFile(_ context.Context, repo release.Repo, path string) ([]byte, error) {
	f.lastRepo = repo
	if f.readErr != nil {
		return nil, f.readErr
	}
	c, ok := f.files[path]
	if !ok {
		return nil, errors.New("not found")
	}
	return []byte(c), nil
}

const chartValues = "serving:\n  chartVersion:\n    next: 0.8.0\n    main: 0.7.0\n"
const secretValues = "serving:\n  chartVersion:\n    next: 0.8.0\n"

func newRepoTestServer(t *testing.T) (*Server, *fakeReleaseStore, *fakeRepoSource) {
	t.Helper()
	s, f := newRelServer(t, []string{authz.ReleaseAdmin, authz.ReleaseRead, authz.ReleaseCreate}, nil)
	src := &fakeRepoSource{files: map[string]string{
		"values.yaml":         chartValues,
		"values-secrets.yaml": secretValues,
		"templates/app.yaml":  "kind: Application\n",
		"README.md":           "hi",
	}}
	s.repoSource = src
	return s, f, src
}

func TestReleaseRepoFilesReturnsCandidatesAndSecretPassThrough(t *testing.T) {
	s, _, src := newRepoTestServer(t)
	body := `{"repo":{"url":"github.com/haobinfei/gitops","branch":"master","file":"values.yaml",
		"auth":{"mode":"ssh","secret":"PRIVATE-KEY"}}}`
	rec := relReq(t, s, "POST", "/api/v1/release-apps/repo-files", body)
	if rec.Code != 200 {
		t.Fatalf("期望 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	resp := decodeBody(t, rec)
	if resp["connected"] != true {
		t.Fatalf("应 connected=true：%v", resp)
	}
	files := resp["files"].([]any)
	if len(files) != 1 || files[0] != "values.yaml" {
		t.Fatalf("候选文件只应有 values.yaml：%v", files)
	}
	skipped := resp["skipped"].([]any)
	if len(skipped) < 3 {
		t.Fatalf("应带 skipped 明细：%v", skipped)
	}
	if src.lastRepo.Auth.Secret != "PRIVATE-KEY" {
		t.Fatalf("读仓库时没带上明文凭据：%q", src.lastRepo.Auth.Secret)
	}
	if strings.Contains(rec.Body.String(), "PRIVATE-KEY") {
		t.Fatal("响应泄露明文")
	}
}

func TestReleaseRepoFilesAuthAndCredentialError(t *testing.T) {
	s, f, src := newRepoTestServer(t)

	// 缺凭据 → 400
	rec := relReq(t, s, "POST", "/api/v1/release-apps/repo-files",
		`{"repo":{"url":"github.com/x/gitops","branch":"master","auth":{"mode":"ssh"}}}`)
	if rec.Code != 400 {
		t.Fatalf("缺凭据应 400，得到 %d", rec.Code)
	}

	// 用已保存凭据（appId）→ 解密后传给 repoSource
	seedApp(f, "serving", "serving-team")
	ct, nonce, err := release.SealCredential(s.relKey, "serving", []byte("SAVED-KEY"))
	if err != nil {
		t.Fatal(err)
	}
	f.creds["serving"] = release.CredentialWrite{Mode: "ssh", Cipher: ct, Nonce: nonce, KeyVersion: 2}
	rec = relReq(t, s, "POST", "/api/v1/release-apps/repo-files",
		`{"appId":"serving","repo":{"url":"github.com/x/gitops","branch":"master","auth":{"mode":"ssh"}}}`)
	if rec.Code != 200 || src.lastRepo.Auth.Secret != "SAVED-KEY" {
		t.Fatalf("已存凭据应解密后使用：%d %q", rec.Code, src.lastRepo.Auth.Secret)
	}

	// 主密钥缺失 → 503
	s.relKey = nil
	rec = relReq(t, s, "POST", "/api/v1/release-apps/repo-files",
		`{"appId":"serving","repo":{"url":"github.com/x/gitops","branch":"master","auth":{"mode":"ssh"}}}`)
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "不可解密") {
		t.Fatalf("主密钥缺失应 503 不可解密：%d %s", rec.Code, rec.Body.String())
	}
}

func TestReleaseRepoFilesBackendErrorClassified(t *testing.T) {
	s, _, src := newRepoTestServer(t)
	src.readErr = errors.New("remote: Invalid username or password.\nfatal: Authentication failed for 'https://...'")
	rec := relReq(t, s, "POST", "/api/v1/release-apps/repo-files",
		`{"repo":{"url":"github.com/x/gitops","branch":"master","auth":{"mode":"ssh","secret":"K"}}}`)
	if rec.Code != 502 {
		t.Fatalf("仓库错误应 502，得到 %d: %s", rec.Code, rec.Body.String())
	}
	if body := decodeBody(t, rec); body["reason"] != "凭据无效(401)" {
		t.Fatalf("reason 应归为凭据无效(401)：%v", body["reason"])
	}
}

func TestReleaseScanFromEffectiveFile(t *testing.T) {
	s, _, _ := newRepoTestServer(t)
	// serving 单组件
	rec := relReq(t, s, "POST", "/api/v1/release-apps/scan",
		`{"repo":{"url":"github.com/x/gitops","branch":"master","file":"values.yaml","auth":{"mode":"ssh","secret":"K"}},"id":"serving"}`)
	if rec.Code != 200 {
		t.Fatalf("scan 应 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	resp := decodeBody(t, rec)
	comps := resp["components"].([]any)
	if len(comps) != 1 || comps[0].(map[string]any)["id"] != "serving" {
		t.Fatalf("组件不符：%v", comps)
	}
	if resp["versionModeHint"] != "locked" {
		t.Fatalf("hint 应为 locked：%v", resp["versionModeHint"])
	}

	// 应用 id 与文件里的 chartVersion 结构不匹配（authsphere vs serving）→ 400，
	// 不能把 serving 的组件当成 authsphere 的返回（2026-12-30 用户反馈）
	rec = relReq(t, s, "POST", "/api/v1/release-apps/scan",
		`{"repo":{"url":"github.com/x/gitops","branch":"master","file":"values.yaml","auth":{"mode":"ssh","secret":"K"}},"id":"authsphere"}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "没有 app id 为 authsphere") || !strings.Contains(rec.Body.String(), "serving") {
		t.Fatalf("id 不匹配应 400 并说明文件里发现的是 serving：%d %s", rec.Code, rec.Body.String())
	}

	// 缺应用 id → 400（读组件按 app id 过滤；不传会把文件里别的应用的组件返回给新应用）
	rec = relReq(t, s, "POST", "/api/v1/release-apps/scan",
		`{"repo":{"url":"github.com/x/gitops","branch":"master","file":"values.yaml","auth":{"mode":"ssh","secret":"K"}}}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "缺少应用 id") {
		t.Fatalf("缺应用 id 应 400：%d %s", rec.Code, rec.Body.String())
	}

	// 生效文件不在候选列表（values-secrets.yaml 含 secret 被过滤）→ 400
	rec = relReq(t, s, "POST", "/api/v1/release-apps/scan",
		`{"repo":{"url":"github.com/x/gitops","branch":"master","file":"values-secrets.yaml","auth":{"mode":"ssh","secret":"K"}},"id":"serving"}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "不在仓库文件列表") {
		t.Fatalf("不在列表的文件应被拒：%d %s", rec.Code, rec.Body.String())
	}

	// 缺 file → 400
	rec = relReq(t, s, "POST", "/api/v1/release-apps/scan",
		`{"repo":{"url":"github.com/x/gitops","branch":"master","auth":{"mode":"ssh","secret":"K"}}}`)
	if rec.Code != 400 {
		t.Fatalf("缺 file 应 400，得到 %d", rec.Code)
	}
}

func TestReleaseCheckEndpoint(t *testing.T) {
	s, f, _ := newRepoTestServer(t)
	valid := `{"id":"serving","name":"社区主站","owner":"serving-team","versionMode":"locked",
		"repo":{"url":"github.com/haobinfei/gitops","branch":"master","file":"values.yaml","auth":{"mode":"ssh","envRef":"RELEASE_GITOPS_TOKEN"}},
		"components":[{"id":"serving","versionSource":{"type":"helm","chart":"serving"}}],
		"sides":{"next":{"key":"serving.chartVersion.next","argoApp":"test-serving-next"},"main":{"key":"serving.chartVersion.main","argoApp":"test-serving"}}}`
	rec := relReq(t, s, "POST", "/api/v1/release-apps/check", valid)
	if rec.Code != 200 {
		t.Fatalf("check 应 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	checks := decodeBody(t, rec)["checks"].(map[string]any)
	for _, k := range []string{"repo", "file", "auth", "id", "comps", "argo", "keys", "owner"} {
		if checks[k] != "ok" {
			t.Errorf("%s 应 ok，实际 %v", k, checks[k])
		}
	}

	// 缺 owner / file / 组件 → bad / warn
	rec = relReq(t, s, "POST", "/api/v1/release-apps/check",
		`{"id":"serving","name":"x","versionMode":"locked","repo":{"url":"u","branch":"b","auth":{"mode":"ssh"}},"components":[]}`)
	checks = decodeBody(t, rec)["checks"].(map[string]any)
	if checks["comps"] != "bad" || checks["file"] != "bad" || checks["auth"] != "bad" || checks["owner"] != "warn" {
		t.Fatalf("缺项检查不符：%v", checks)
	}

	// 已存凭据时 auth=ok（不用在请求里带明文/envRef）
	seedApp(f, "serving", "serving-team")
	f.creds["serving"] = release.CredentialWrite{Mode: "ssh", Cipher: []byte("x"), Nonce: make([]byte, 12), KeyVersion: 1}
	rec = relReq(t, s, "POST", "/api/v1/release-apps/check",
		`{"id":"serving","name":"社区主站","owner":"serving-team","versionMode":"locked",
		"repo":{"url":"u","branch":"b","file":"values.yaml","auth":{"mode":"ssh"}},
		"components":[{"id":"serving"}],
		"sides":{"next":{"key":"a","argoApp":"n"},"main":{"key":"b","argoApp":"m"}}}`)
	if got := decodeBody(t, rec)["checks"].(map[string]any)["auth"]; got != "ok" {
		t.Fatalf("已有密文应 auth=ok：%v", got)
	}
}

func TestDeliveryVersions(t *testing.T) {
	s, f, _ := newRepoTestServer(t)
	seedApp(f, "serving", "serving-team")
	seedApp(f, "zhulong", "zhulong-team")
	f.versions["serving"] = []release.Version{{AppID: "serving", Component: "serving", Version: "0.8.0", Source: "helm", SourceRef: "serving"}}

	rec := relReq(t, s, "GET", "/api/v1/delivery/versions", "")
	if rec.Code != 200 {
		t.Fatalf("期望 200，得到 %d", rec.Code)
	}
	body := decodeBody(t, rec)
	if body["app"] != "serving" {
		t.Fatalf("默认应用应为 serving：%v", body["app"])
	}
	vs := body["versions"].([]any)
	if len(vs) != 1 || vs[0].(map[string]any)["version"] != "0.8.0" {
		t.Fatalf("版本列表不对：%v", vs)
	}

	// 不可见 app → 退回第一个可见应用（非管理员只看到 serving-team 的）
	s2, f2 := newRelServer(t, []string{authz.ReleaseRead}, []string{"serving-team"})
	seedApp(f2, "serving", "serving-team")
	seedApp(f2, "zhulong", "zhulong-team")
	rec = relReq(t, s2, "GET", "/api/v1/delivery/versions?app=zhulong", "")
	if got := decodeBody(t, rec)["app"]; got != "serving" {
		t.Fatalf("不可见 app 应退回第一个可见应用：%v", got)
	}

	// 无可见应用 → 空态
	s3, _ := newRelServer(t, []string{authz.ReleaseRead}, []string{"nobody"})
	rec = relReq(t, s3, "GET", "/api/v1/delivery/versions", "")
	b2 := decodeBody(t, rec)
	if b2["app"] != "" || len(b2["versions"].([]any)) != 0 {
		t.Fatalf("无可见应用应空态：%v", b2)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("空态应 200：%d", rec.Code)
	}
}

// 平台固定 key（RELEASE_GITOPS_SSH_KEY）：向导不填凭据 → 用平台 key 兜底（source=platform）。
func TestPlatformFixedKeyFallback(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseRead, authz.ReleaseAdmin, authz.ReleaseCreate}, nil)
	s.cfg.ReleaseGitopsSSHKey = "PLATFORM-KEY\n"
	src := &fakeRepoSource{files: map[string]string{"values.yaml": chartValues}}
	s.repoSource = src

	// 新建应用不填 secret/envRef → 允许保存，source=platform，不写 release_app_credentials
	body := `{"id":"billing","name":"计费","versionMode":"locked",
		"repo":{"url":"github.com/haobinfei/gitops","branch":"master","file":"values.yaml","auth":{"mode":"ssh"}},
		"components":[{"id":"billing","versionSource":{"type":"helm","chart":"billing"}}],
		"sides":{"next":{"key":"billing.chartVersion.next","argoApp":"billing-next"},"main":{"key":"billing.chartVersion.main","argoApp":"billing"}}}`
	rec := relReq(t, s, "POST", "/api/v1/release-apps", body)
	if rec.Code != 201 {
		t.Fatalf("平台固定 key 兜底应能保存：%d %s", rec.Code, rec.Body.String())
	}
	resp := decodeBody(t, rec)
	authObj := resp["repo"].(map[string]any)["auth"].(map[string]any)
	if authObj["source"] != "platform" {
		t.Fatalf("source 应为 platform：%v", authObj)
	}
	if _, ok := f.creds["billing"]; ok {
		t.Fatal("平台固定 key 不应写 release_app_credentials")
	}

	// 连接仓库：不传明文 / appId 也能用平台 key
	rec = relReq(t, s, "POST", "/api/v1/release-apps/repo-files",
		`{"repo":{"url":"github.com/haobinfei/gitops","branch":"master","auth":{"mode":"ssh"}}}`)
	if rec.Code != 200 {
		t.Fatalf("平台 key 连接仓库应 200：%d %s", rec.Code, rec.Body.String())
	}
	if src.lastRepo.Auth.Secret != "PLATFORM-KEY\n" {
		t.Fatalf("应把平台 key 原样（含末尾换行）传给 repoSource：%q", src.lastRepo.Auth.Secret)
	}

	// 未配置平台 key 且不填凭据 → 仍 400
	s2, _ := newRelServer(t, []string{authz.ReleaseAdmin}, nil)
	if rec := relReq(t, s2, "POST", "/api/v1/release-apps", body); rec.Code != 400 {
		t.Fatalf("无平台 key 又无凭据应 400，得到 %d", rec.Code)
	}
}
