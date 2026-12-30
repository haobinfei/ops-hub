package core

// 发布域 HTTP API 测试（主缝：httptest 打 /api/v1/release* + 内存 fake 存储）。
//
// 约定：
//   - Server 用 `New(cfg, nil)` 构造（不连库），`relStore` 换成 fake；
//   - 身份走 identityCache 预置（sha256(cookie) → Identity），不依赖 authd / authz 库；
//   - 断言只看外部行为：状态码、响应体、fake 里的落库结果（凭据是否加密、事件是否写入）。

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/release"
)

// ---------- fake store ----------

type fakeReleaseStore struct {
	apps          map[string]*release.ReleaseApp
	creds         map[string]release.CredentialWrite
	orders        map[string]*release.Order
	events        map[string][]release.Event
	execs         map[string][]release.Execution
	running       map[string]bool
	versions      map[string][]release.Version
	lastUpdatedBy string
	execSeq       int64
}

func newFakeReleaseStore() *fakeReleaseStore {
	return &fakeReleaseStore{
		apps:     map[string]*release.ReleaseApp{},
		creds:    map[string]release.CredentialWrite{},
		orders:   map[string]*release.Order{},
		events:   map[string][]release.Event{},
		execs:    map[string][]release.Execution{},
		running:  map[string]bool{},
		versions: map[string][]release.Version{},
	}
}

func (f *fakeReleaseStore) ListApps(ctx context.Context) ([]release.ReleaseApp, error) {
	ids := make([]string, 0, len(f.apps))
	for id := range f.apps {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]release.ReleaseApp, 0, len(ids))
	for _, id := range ids {
		a := *f.apps[id]
		if !a.Enabled {
			continue
		}
		_, a.HasCredential = f.creds[a.ID]
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeReleaseStore) GetApp(_ context.Context, id string) (*release.ReleaseApp, error) {
	a, ok := f.apps[id]
	if !ok {
		return nil, release.ErrNotFound
	}
	cp := *a
	if a.VersionMode == release.VersionModeLocked {
		cp.Sides = a.Sides
	}
	_, cp.HasCredential = f.creds[id]
	return &cp, nil
}

func (f *fakeReleaseStore) CreateApp(_ context.Context, app release.ReleaseApp, cred *release.CredentialWrite) error {
	if _, ok := f.apps[app.ID]; ok {
		return errors.New("exists")
	}
	cp := app
	f.apps[app.ID] = &cp
	if cred != nil {
		f.creds[app.ID] = *cred
	}
	return nil
}

func (f *fakeReleaseStore) UpdateApp(_ context.Context, app release.ReleaseApp, cred *release.CredentialWrite, updatedBy string) error {
	if _, ok := f.apps[app.ID]; !ok {
		return release.ErrNotFound
	}
	cp := app
	f.apps[app.ID] = &cp
	f.lastUpdatedBy = updatedBy
	if cred != nil {
		f.creds[app.ID] = *cred
	}
	return nil
}

func (f *fakeReleaseStore) SaveCredential(_ context.Context, appID string, c release.CredentialWrite, updatedBy string) error {
	if _, ok := f.apps[appID]; !ok {
		return release.ErrNotFound
	}
	f.creds[appID] = c
	f.lastUpdatedBy = updatedBy
	return nil
}

func (f *fakeReleaseStore) Credential(_ context.Context, appID string) (*release.CredentialRow, error) {
	c, ok := f.creds[appID]
	if !ok {
		return nil, release.ErrNotFound
	}
	return &release.CredentialRow{AppID: appID, Mode: c.Mode, Cipher: c.Cipher, Nonce: c.Nonce, KeyVersion: c.KeyVersion}, nil
}

func (f *fakeReleaseStore) UpsertVersions(_ context.Context, appID, component string, vs []release.Version) (int, error) {
	seen := map[string]bool{}
	for _, v := range f.versions[appID] {
		seen[v.Component+"|"+v.Version] = true
	}
	added := 0
	for _, v := range vs {
		k := component + "|" + v.Version
		if seen[k] {
			continue
		}
		seen[k] = true
		v.AppID, v.Component = appID, component
		f.versions[appID] = append(f.versions[appID], v)
		added++
	}
	return added, nil
}

func (f *fakeReleaseStore) ListVersions(_ context.Context, appID string) ([]release.Version, error) {
	v := f.versions[appID]
	if v == nil {
		return []release.Version{}, nil
	}
	return append([]release.Version{}, v...), nil
}

func (f *fakeReleaseStore) ArchiveApp(_ context.Context, id string) error {
	a, ok := f.apps[id]
	if !ok {
		return release.ErrNotFound
	}
	a.Enabled = false
	return nil
}

func (f *fakeReleaseStore) HasRunningOrder(_ context.Context, appID string) (bool, error) {
	return f.running[appID], nil
}

func (f *fakeReleaseStore) ListOrders(_ context.Context, appID, state string) ([]release.Order, error) {
	out := []release.Order{}
	for _, o := range f.orders {
		if appID != "" && o.AppID != appID {
			continue
		}
		if state != "" && o.State != state {
			continue
		}
		out = append(out, *o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ListStaleRunningOrders：UpdatedAt 与 cutoff 都按 'YYYY-MM-DD HH:MM' 格式比较（可字典序）。
func (f *fakeReleaseStore) ListStaleRunningOrders(_ context.Context, cutoff time.Time) ([]release.Order, error) {
	cs := cutoff.Format("2006-01-02 15:04")
	out := []release.Order{}
	for _, o := range f.orders {
		switch o.State {
		case release.StatePromotingNext, release.StatePromotingMain, release.StateRollingBack:
		default:
			continue
		}
		if o.UpdatedAt != "" && o.UpdatedAt < cs {
			out = append(out, *o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeReleaseStore) GetOrder(_ context.Context, id, appID string) (*release.Order, error) {
	o, ok := f.orders[id]
	if !ok || (appID != "" && o.AppID != appID) {
		return nil, release.ErrNotFound
	}
	cp := *o
	return &cp, nil
}

func (f *fakeReleaseStore) CreateOrder(_ context.Context, o release.Order) error {
	if _, ok := f.orders[o.ID]; ok {
		return errors.New("exists")
	}
	cp := o
	f.orders[o.ID] = &cp
	return nil
}

func (f *fakeReleaseStore) TransitionOrder(_ context.Context, t release.OrderTransition) error {
	o, ok := f.orders[t.OrderID]
	if !ok || (t.AppID != "" && o.AppID != t.AppID) || o.State != t.From {
		return release.ErrStateConflict
	}
	o.State = t.To
	if t.ApprovedBy != "" {
		o.ApprovedBy = t.ApprovedBy
	}
	if t.CommitSHA != "" {
		o.CommitSHA = t.CommitSHA
	}
	if t.RollbackCommit != "" {
		o.RollbackCommit = t.RollbackCommit
	}
	if t.Verdict != "" {
		o.Verdict = t.Verdict
	}
	if t.ObservingUntil != "" {
		o.ObservingUntil = t.ObservingUntil
	}
	switch t.To {
	case release.StatePromotingNext:
		o.CurrentLeg = release.LegNext
	case release.StatePromotingMain, release.StateObserving:
		o.CurrentLeg = release.LegMain
	}
	f.events[t.OrderID] = append(f.events[t.OrderID], release.Event{
		OrderID: t.OrderID, Action: t.Action, Actor: t.Actor, Comment: t.Comment, Detail: t.Detail,
	})
	return nil
}

func (f *fakeReleaseStore) AddExecution(_ context.Context, x release.Execution) (int64, error) {
	f.execSeq++
	x.ID = f.execSeq
	f.execs[x.OrderID] = append(f.execs[x.OrderID], x)
	return x.ID, nil
}

func (f *fakeReleaseStore) FinishExecution(_ context.Context, id int64, status, message, argoRevision, argoHealth string) error {
	for orderID, list := range f.execs {
		for i := range list {
			if list[i].ID == id {
				list[i].Status = status
				list[i].Message = message
				list[i].ArgoRevision = argoRevision
				list[i].ArgoHealth = argoHealth
				f.execs[orderID] = list
				return nil
			}
		}
	}
	return nil
}

func (f *fakeReleaseStore) AppendEvent(_ context.Context, ev release.Event) error {
	f.events[ev.OrderID] = append(f.events[ev.OrderID], ev)
	return nil
}

func (f *fakeReleaseStore) ListEvents(_ context.Context, orderID string) ([]release.Event, error) {
	return append([]release.Event{}, f.events[orderID]...), nil
}

func (f *fakeReleaseStore) ListExecutions(_ context.Context, orderID string) ([]release.Execution, error) {
	return append([]release.Execution{}, f.execs[orderID]...), nil
}

// ---------- helpers ----------

const testCookie = "tok"

func testMasterKeyB64() string {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return base64.StdEncoding.EncodeToString(key)
}

// newRelServer 构造带 fake 存储的 Server，并预置一个身份（组 serving-team）。
func newRelServer(t *testing.T, caps []string, groups []string) (*Server, *fakeReleaseStore) {
	t.Helper()
	s, err := New(Config{
		AuthURL:                 "http://127.0.0.1:1",
		ReleaseSecretKey:        testMasterKeyB64(),
		ReleaseSecretKeyVersion: 2,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	fake := newFakeReleaseStore()
	s.relStore = fake
	s.nextOrderID = func() string { return "R-9001" }
	if groups == nil {
		groups = []string{"serving-team"}
	}
	sum := sha256.Sum256([]byte(testCookie))
	s.cache.put(string(sum[:]), &Identity{
		ID: "u1", Email: "wang@example.com", Name: "王锐", Groups: groups, Caps: caps,
	})
	return s, fake
}

func relReq(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(&http.Cookie{Name: "opshub_sid", Value: testCookie})
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	return rec
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("响应不是 JSON: %v body=%s", err, rec.Body.String())
	}
	return m
}

func seedApp(f *fakeReleaseStore, id, owner string) {
	f.apps[id] = &release.ReleaseApp{
		ID: id, Name: id, Owner: owner, VersionMode: release.VersionModeLocked, Enabled: true,
		Repo:       release.Repo{URL: "github.com/haobinfei/gitops", Branch: "master", File: "values.yaml", Auth: release.RepoAuth{Mode: release.AuthModeSSH, Source: release.CredSourceDB}},
		Components: []release.Component{{ID: id, VersionSource: release.VersionSource{Type: "helm", Chart: id}}},
	}
}

// ---------- 发布应用 ----------

func TestReleaseAppsListFilteredByOwner(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseRead}, []string{"serving-team"})
	seedApp(f, "serving", "serving-team")
	seedApp(f, "zhulong", "zhulong-team")
	f.creds["serving"] = release.CredentialWrite{Mode: "ssh", Cipher: []byte("x"), Nonce: make([]byte, 12), KeyVersion: 1}

	rec := relReq(t, s, "GET", "/api/v1/release-apps", "")
	if rec.Code != 200 {
		t.Fatalf("期望 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	apps, _ := body["apps"].([]any)
	if len(apps) != 1 {
		t.Fatalf("只应看到 serving，实际 %d 个：%s", len(apps), rec.Body.String())
	}
	first := apps[0].(map[string]any)
	if first["id"] != "serving" || first["hasCredential"] != true {
		t.Fatalf("应用字段不对：%v", first)
	}
	if strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), `"cipher"`) {
		t.Fatalf("响应不应带凭据字段：%s", rec.Body.String())
	}
}

func TestCreateReleaseAppEncryptsCredential(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseAdmin}, nil)
	body := `{"id":"billing","name":"计费","owner":"serving-team","versionMode":"locked",
		"repo":{"url":"github.com/haobinfei/gitops","branch":"main","file":"billing/values.yaml",
		  "auth":{"mode":"ssh","secret":"PRIVATE-KEY-XYZ"}},
		"components":[{"id":"billing","versionSource":{"type":"helm","chart":"billing","constraint":">=0.1.0"}}],
		"sides":{"next":{"key":"billing.chartVersion.next","argoApp":"billing-next"},"main":{"key":"billing.chartVersion.main","argoApp":"billing"}}}`
	rec := relReq(t, s, "POST", "/api/v1/release-apps", body)
	if rec.Code != 201 {
		t.Fatalf("期望 201，得到 %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "PRIVATE-KEY-XYZ") {
		t.Fatalf("响应泄露了明文：%s", rec.Body.String())
	}
	resp := decodeBody(t, rec)
	if resp["hasCredential"] != true {
		t.Fatalf("应回 hasCredential=true：%v", resp)
	}
	// 落库：密文存在；明文不在 app 行里；可用主密钥解回明文
	cred, ok := f.creds["billing"]
	if !ok || len(cred.Cipher) == 0 || len(cred.Nonce) != 12 || cred.KeyVersion != 2 {
		t.Fatalf("凭据落库不对：%+v", cred)
	}
	if f.apps["billing"].Repo.Auth.Secret != "" {
		t.Fatal("release_apps.repo.auth 不应带明文")
	}
	plain, err := release.OpenCredential(s.relKey, "billing", cred.Cipher, cred.Nonce)
	if err != nil || string(plain) != "PRIVATE-KEY-XYZ" {
		t.Fatalf("解不回明文：%v %q", err, string(plain))
	}
}

func TestCreateReleaseAppValidation(t *testing.T) {
	s, _ := newRelServer(t, []string{authz.ReleaseAdmin}, nil)
	base := `{"id":"billing","name":"计费","versionMode":"locked",
		"repo":{"url":"github.com/haobinfei/gitops","branch":"main","file":"values.yaml","auth":{"mode":"ssh"}},
		"components":[{"id":"billing","versionSource":{"type":"helm","chart":"billing"}}],
		"sides":{"next":{"key":"a","argoApp":"b-next"},"main":{"key":"b","argoApp":"b"}}}`

	// 既无明文也无环境变量引用 → 400
	rec := relReq(t, s, "POST", "/api/v1/release-apps", base)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "凭据") {
		t.Fatalf("缺凭据应 400，得到 %d: %s", rec.Code, rec.Body.String())
	}

	// 主密钥缺失 + 填明文 → 503
	s.relKey = nil
	withSecret := strings.Replace(base, `"auth":{"mode":"ssh"}`, `"auth":{"mode":"ssh","secret":"abc"}`, 1)
	rec = relReq(t, s, "POST", "/api/v1/release-apps", withSecret)
	if rec.Code != 503 {
		t.Fatalf("主密钥缺失应 503，得到 %d: %s", rec.Code, rec.Body.String())
	}

	// 主密钥缺失 + env 引用仍可用 → 201
	withEnv := strings.Replace(base, `"auth":{"mode":"ssh"}`, `"auth":{"mode":"ssh","envRef":"RELEASE_GITOPS_TOKEN"}`, 1)
	rec = relReq(t, s, "POST", "/api/v1/release-apps", withEnv)
	if rec.Code != 201 {
		t.Fatalf("env 引用应能保存，得到 %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	repo := body["repo"].(map[string]any)
	auth := repo["auth"].(map[string]any)
	if auth["source"] != "env" {
		t.Fatalf("source 应为 env：%v", auth)
	}

	// 非法 id / 缺组件
	bad := strings.Replace(base, `"id":"billing"`, `"id":"Billing"`, 1)
	if rec := relReq(t, s, "POST", "/api/v1/release-apps", bad); rec.Code != 400 {
		t.Fatalf("非法 id 应 400，得到 %d", rec.Code)
	}
	noComp := strings.Replace(base, `[{"id":"billing","versionSource":{"type":"helm","chart":"billing"}}]`, `[]`, 1)
	if rec := relReq(t, s, "POST", "/api/v1/release-apps", noComp); rec.Code != 400 {
		t.Fatalf("缺组件应 400，得到 %d", rec.Code)
	}

	// 非管理员 → 403
	s2, _ := newRelServer(t, []string{authz.ReleaseRead}, nil)
	if rec := relReq(t, s2, "POST", "/api/v1/release-apps", base); rec.Code != 403 {
		t.Fatalf("无 release:admin 应 403，得到 %d", rec.Code)
	}
}

func TestUpdateReleaseAppLeavesCredentialWhenSecretBlank(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseAdmin}, nil)
	seedApp(f, "serving", "serving-team")
	f.creds["serving"] = release.CredentialWrite{Mode: "ssh", Cipher: []byte("old"), Nonce: make([]byte, 12), KeyVersion: 1}

	// 明文留空：不改凭据（cred == nil），旧密文原样保留
	body := `{"id":"serving","name":"社区主站","owner":"serving-team","versionMode":"locked",
		"repo":{"url":"github.com/haobinfei/gitops","branch":"master","file":"values.yaml","auth":{"mode":"ssh"}},
		"components":[{"id":"serving","versionSource":{"type":"helm","chart":"serving"}}],
		"sides":{"next":{"key":"serving.chartVersion.next","argoApp":"test-serving-next"},"main":{"key":"serving.chartVersion.main","argoApp":"test-serving"}}}`
	rec := relReq(t, s, "PUT", "/api/v1/release-apps/serving", body)
	if rec.Code != 200 {
		t.Fatalf("期望 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	if string(f.creds["serving"].Cipher) != "old" {
		t.Fatalf("明文留空不应动凭据：%+v", f.creds["serving"])
	}

	// 改 id → 400
	bad := strings.Replace(body, `"id":"serving"`, `"id":"other"`, 1)
	if rec := relReq(t, s, "PUT", "/api/v1/release-apps/serving", bad); rec.Code != 400 {
		t.Fatalf("改 id 应 400，得到 %d", rec.Code)
	}

	// 有进行中单 → 409
	f.running["serving"] = true
	if rec := relReq(t, s, "PUT", "/api/v1/release-apps/serving", body); rec.Code != 409 {
		t.Fatalf("有运行单应 409，得到 %d", rec.Code)
	}
}

func TestPutReleaseCredential(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseAdmin}, nil)
	seedApp(f, "serving", "serving-team")

	// 缺明文 → 400
	if rec := relReq(t, s, "PUT", "/api/v1/release-apps/serving/credential", `{"mode":"ssh"}`); rec.Code != 400 {
		t.Fatalf("缺明文应 400，得到 %d", rec.Code)
	}
	// 正常改 → 200；密文可解、响应无明文
	rec := relReq(t, s, "PUT", "/api/v1/release-apps/serving/credential", `{"mode":"ssh","secret":"NEW-KEY-123"}`)
	if rec.Code != 200 {
		t.Fatalf("期望 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "NEW-KEY-123") {
		t.Fatal("响应泄露明文")
	}
	cred := f.creds["serving"]
	plain, err := release.OpenCredential(s.relKey, "serving", cred.Cipher, cred.Nonce)
	if err != nil || string(plain) != "NEW-KEY-123" {
		t.Fatalf("新凭据解不回：%v %q", err, string(plain))
	}
	// 主密钥缺失 → 503
	s.relKey = nil
	if rec := relReq(t, s, "PUT", "/api/v1/release-apps/serving/credential", `{"mode":"ssh","secret":"X"}`); rec.Code != 503 {
		t.Fatalf("主密钥缺失应 503，得到 %d", rec.Code)
	}
}

func TestArchiveBlockedByRunningOrder(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseAdmin}, nil)
	seedApp(f, "serving", "serving-team")
	f.running["serving"] = true
	if rec := relReq(t, s, "DELETE", "/api/v1/release-apps/serving", ""); rec.Code != 409 {
		t.Fatalf("有运行单应 409，得到 %d", rec.Code)
	}
	f.running["serving"] = false
	if rec := relReq(t, s, "DELETE", "/api/v1/release-apps/serving", ""); rec.Code != 200 {
		t.Fatalf("归档应 200，得到 %d", rec.Code)
	}
	if f.apps["serving"].Enabled {
		t.Fatal("归档后 enabled 应为 false")
	}
}

// ---------- 发布单 ----------

func TestReleasesDefaultAppIsFirstVisible(t *testing.T) {
	// 只有 zhulong 与 serving 可见（billing owner 空、identity 无 release:read? 这里给了 release:read → owner 空的也可见）
	s, f := newRelServer(t, []string{authz.ReleaseRead}, []string{"serving-team", "zhulong-team"})
	seedApp(f, "serving", "serving-team")
	seedApp(f, "zhulong", "zhulong-team")
	seedApp(f, "alpha", "other-team") // 不可见，且 id 更靠前
	f.orders["R-1"] = &release.Order{ID: "R-1", AppID: "serving", State: release.StateDraft}
	f.orders["R-2"] = &release.Order{ID: "R-2", AppID: "zhulong", State: release.StateDraft}

	// 不传 app → 第一个可见应用（serving，按 id 排序）
	rec := relReq(t, s, "GET", "/api/v1/releases", "")
	if rec.Code != 200 {
		t.Fatalf("期望 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["app"] != "serving" {
		t.Fatalf("默认应用应为 serving：%v", body["app"])
	}
	orders, _ := body["orders"].([]any)
	if len(orders) != 1 {
		t.Fatalf("应只列 serving 的单：%v", orders)
	}

	// 未知 / 不可见 app → 也退回第一个可见应用（不是 404）
	rec = relReq(t, s, "GET", "/api/v1/releases?app=alpha", "")
	if got := decodeBody(t, rec)["app"]; got != "serving" {
		t.Fatalf("不可见 app 应退回第一个可见应用，得到 %v", got)
	}

	// 无任何可见应用 → 空态（app 空串，orders 空数组）
	s2, _ := newRelServer(t, []string{authz.ReleaseRead}, []string{"nobody"})
	seedApp(newFakeReleaseStore(), "x", "someone") // 存到别处，证明 s2 的 store 为空
	rec = relReq(t, s2, "GET", "/api/v1/releases", "")
	if rec.Code != 200 {
		t.Fatalf("空态应 200，得到 %d", rec.Code)
	}
	body = decodeBody(t, rec)
	if body["app"] != "" {
		t.Fatalf("无可见应用应返回空 app：%v", body)
	}
}

func TestCreateReleaseOrder(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseRead, authz.ReleaseCreate}, nil)
	seedApp(f, "serving", "serving-team")
	// 版本发现器已发现的版本（建单只能从这些里选）
	f.versions["serving"] = []release.Version{
		{AppID: "serving", Component: "serving", Version: "0.8.0", Digest: "sha256:abc"},
		{AppID: "serving", Component: "serving", Version: "0.7.0"},
	}

	rec := relReq(t, s, "POST", "/api/v1/releases",
		`{"app":"serving","components":[{"component":"serving","version":"0.8.0"}],"comment":"首发"}`)
	if rec.Code != 201 {
		t.Fatalf("期望 201，得到 %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["state"] != release.StateDraft || body["appId"] != "serving" || body["versionLabel"] != "0.8.0" {
		t.Fatalf("建单结果不对：%v", body)
	}
	if _, ok := f.orders["R-9001"]; !ok {
		t.Fatal("单没落库")
	}
	// digest 快照进单（PRD：服务端补 digest 快照）
	if got := f.orders["R-9001"].Components[0].Digest; got != "sha256:abc" {
		t.Fatalf("digest 应快照进单，得到 %q", got)
	}
	if len(f.events["R-9001"]) != 1 || f.events["R-9001"][0].Action != "create" {
		t.Fatalf("应写一条 create 事件：%+v", f.events["R-9001"])
	}

	// 版本不在可用版本里（发现器没发现）→ 400，不能手填不存在的版本
	rec = relReq(t, s, "POST", "/api/v1/releases",
		`{"app":"serving","components":[{"component":"serving","version":"9.9.9"}]}`)
	if rec.Code != 400 {
		t.Fatalf("未知版本应 400，得到 %d: %s", rec.Code, rec.Body.String())
	}
	// 组件不在应用里 → 400
	rec = relReq(t, s, "POST", "/api/v1/releases",
		`{"app":"serving","components":[{"component":"nope","version":"0.8.0"}]}`)
	if rec.Code != 400 {
		t.Fatalf("未知组件应 400，得到 %d", rec.Code)
	}
	// 缺版本 → 400
	rec = relReq(t, s, "POST", "/api/v1/releases",
		`{"app":"serving","components":[{"component":"serving"}]}`)
	if rec.Code != 400 {
		t.Fatalf("缺版本应 400，得到 %d", rec.Code)
	}
	// 无 release:create → 403
	s2, f2 := newRelServer(t, []string{authz.ReleaseRead}, nil)
	seedApp(f2, "serving", "serving-team")
	if rec := relReq(t, s2, "POST", "/api/v1/releases", `{"app":"serving","components":[{"component":"serving","version":"0.8.0"}]}`); rec.Code != 403 {
		t.Fatalf("无创建权应 403，得到 %d", rec.Code)
	}
}

func TestReleaseOrderTransitions(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseRead, authz.ReleaseCreate, authz.ReleaseApprove}, nil)
	seedApp(f, "serving", "serving-team")
	f.orders["R-1"] = &release.Order{ID: "R-1", AppID: "serving", State: release.StateDraft, CreatedBy: "wang@example.com"}

	// draft 直接 approve → 409（非法跃迁）
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-1/approve", ""); rec.Code != 409 {
		t.Fatalf("draft approve 应 409，得到 %d: %s", rec.Code, rec.Body.String())
	}
	// submit → pending_approval
	rec := relReq(t, s, "POST", "/api/v1/releases/R-1/submit", "")
	if rec.Code != 200 || decodeBody(t, rec)["state"] != release.StatePendingApproval {
		t.Fatalf("submit 应到 pending_approval：%d %s", rec.Code, rec.Body.String())
	}
	// approve → approved，并记 approver
	rec = relReq(t, s, "POST", "/api/v1/releases/R-1/approve", "")
	if rec.Code != 200 || decodeBody(t, rec)["state"] != release.StateApproved {
		t.Fatalf("approve 应到 approved：%d %s", rec.Code, rec.Body.String())
	}
	if f.orders["R-1"].ApprovedBy != "王锐" {
		t.Fatalf("批准人应记为 DisplayName：%q", f.orders["R-1"].ApprovedBy)
	}
	// 事件流里应有 submit + approve
	acts := []string{}
	for _, e := range f.events["R-1"] {
		acts = append(acts, e.Action)
	}
	if strings.Join(acts, ",") != "submit,approve" {
		t.Fatalf("事件顺序不对：%v", acts)
	}

	// reject 回 draft
	f.orders["R-2"] = &release.Order{ID: "R-2", AppID: "serving", State: release.StatePendingApproval}
	rec = relReq(t, s, "POST", "/api/v1/releases/R-2/reject", "")
	if rec.Code != 200 || decodeBody(t, rec)["state"] != release.StateDraft {
		t.Fatalf("reject 应回 draft：%d %s", rec.Code, rec.Body.String())
	}

	// cancel 已批准的 → cancelled；再 submit 已取消的 → 409
	f.orders["R-3"] = &release.Order{ID: "R-3", AppID: "serving", State: release.StateApproved}
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-3/cancel", ""); rec.Code != 200 {
		t.Fatalf("cancel 应 200，得到 %d", rec.Code)
	}
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-3/submit", ""); rec.Code != 409 {
		t.Fatalf("已取消再 submit 应 409，得到 %d", rec.Code)
	}

	// 无 approve 能力 → 403
	s2, f2 := newRelServer(t, []string{authz.ReleaseRead, authz.ReleaseCreate}, nil)
	seedApp(f2, "serving", "serving-team")
	f2.orders["R-9"] = &release.Order{ID: "R-9", AppID: "serving", State: release.StatePendingApproval}
	if rec := relReq(t, s2, "POST", "/api/v1/releases/R-9/approve", ""); rec.Code != 403 {
		t.Fatalf("无 approve 权应 403，得到 %d", rec.Code)
	}

	// 他团队的单不可见（按不存在处理 404）
	s3, f3 := newRelServer(t, []string{authz.ReleaseRead}, []string{"serving-team"})
	seedApp(f3, "zhulong", "zhulong-team")
	f3.orders["R-5"] = &release.Order{ID: "R-5", AppID: "zhulong", State: release.StateDraft}
	if rec := relReq(t, s3, "GET", "/api/v1/releases/R-5", ""); rec.Code != 404 {
		t.Fatalf("他应用的单应 404，得到 %d", rec.Code)
	}
}

func TestGetReleaseIncludesEventsAndExecutions(t *testing.T) {
	s, f := newRelServer(t, []string{authz.ReleaseRead}, nil)
	seedApp(f, "serving", "serving-team")
	f.orders["R-1"] = &release.Order{ID: "R-1", AppID: "serving", State: release.StateDraft}
	f.events["R-1"] = []release.Event{{OrderID: "R-1", Action: "create", Actor: "wang@example.com"}}
	f.execs["R-1"] = []release.Execution{{OrderID: "R-1", Action: "next", ArgoApp: "test-serving-next", Status: "running"}}

	rec := relReq(t, s, "GET", "/api/v1/releases/R-1", "")
	if rec.Code != 200 {
		t.Fatalf("期望 200，得到 %d", rec.Code)
	}
	body := decodeBody(t, rec)
	if _, ok := body["order"]; !ok {
		t.Fatal("缺 order")
	}
	if ev, _ := body["events"].([]any); len(ev) != 1 {
		t.Fatalf("events 应 1 条：%v", body["events"])
	}
	if ex, _ := body["executions"].([]any); len(ex) != 1 {
		t.Fatalf("executions 应 1 条：%v", body["executions"])
	}
}
