package release

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

const sampleHelmIndex = `apiVersion: v1
entries:
  serving:
    - name: serving
      version: 0.7.0
      created: "2026-12-01T00:00:00Z"
    - name: serving
      version: 0.8.0
      created: "2026-12-29T14:02:00Z"
    - name: serving
      version: 0.8.1
      created: "2026-12-29T15:40:00Z"
    - name: serving
      version: 0.9.0-beta.1
      created: "2026-12-29T16:00:00Z"
  other:
    - name: other
      version: 1.0.0
`

func TestParseHelmIndexOf(t *testing.T) {
	index, err := ParseHelmIndex([]byte(sampleHelmIndex))
	if err != nil {
		t.Fatal(err)
	}
	if len(index["serving"]) != 4 || len(index["other"]) != 1 {
		t.Fatalf("解析数量不对：%+v", index)
	}
	if _, err := ParseHelmIndex([]byte(":\n - [bad")); err == nil {
		t.Fatal("非法 index 应报错")
	}
}

func TestHelmVersionsForFiltersAndSorts(t *testing.T) {
	index, err := ParseHelmIndex([]byte(sampleHelmIndex))
	if err != nil {
		t.Fatal(err)
	}
	vs := HelmVersionsFor(index, "serving", ">=0.8.0")
	if len(vs) != 3 {
		t.Fatalf("应 3 个版本（0.8.0/0.8.1/0.9.0-beta.1），实际 %+v", vs)
	}
	if vs[0].Version != "0.9.0-beta.1" || vs[1].Version != "0.8.1" || vs[2].Version != "0.8.0" {
		t.Fatalf("应按 semver 倒序：%+v", vs)
	}
	if vs[0].Source != "helm" || vs[0].SourceRef != "serving" || vs[0].DiscoveredAt == "" {
		t.Fatalf("来源字段不对：%+v", vs[0])
	}
	// 无约束：全部版本；不存在的 chart → 空
	if all := HelmVersionsFor(index, "serving", ""); len(all) != 4 {
		t.Fatalf("空约束应全给：%d", len(all))
	}
	if none := HelmVersionsFor(index, "nope", ""); len(none) != 0 {
		t.Fatalf("未知 chart 应为空：%v", none)
	}
}

func TestHTTPHelmIndexFetcher(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(sampleHelmIndex))
	}))
	defer srv.Close()
	f := &HTTPHelmIndexFetcher{}
	raw, err := f.FetchHelmIndex(context.Background(), srv.URL+"/repository/helm/")
	if err != nil {
		t.Fatalf("FetchHelmIndex: %v", err)
	}
	if gotPath != "/repository/helm/index.yaml" {
		t.Fatalf("应拉 {repo}/index.yaml，实际 %s", gotPath)
	}
	if len(raw) == 0 {
		t.Fatal("应返回内容")
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer bad.Close()
	if _, err := f.FetchHelmIndex(context.Background(), bad.URL); err == nil {
		t.Fatal("非 200 应报错")
	}
}

func TestParseGitLsRemoteTags(t *testing.T) {
	out := `abc123	refs/tags/v1.0.0
def456	refs/tags/v1.0.0^{}
aaa111	refs/tags/v1.1.0
bbb222	refs/heads/main
`
	tags := ParseGitLsRemoteTags(out)
	if len(tags) != 2 || tags[0] != "v1.0.0" || tags[1] != "v1.1.0" {
		t.Fatalf("tag 解析不对：%v", tags)
	}
	vs := GitVersionsFor(tags, "github.com/x/a", ">=1.0.0")
	if len(vs) != 2 || vs[0].Version != "v1.1.0" || vs[1].Version != "v1.0.0" {
		t.Fatalf("git 版本过滤/排序不对：%+v", vs)
	}
	if vs[0].Source != "git" || vs[0].SourceRef != "github.com/x/a" {
		t.Fatalf("来源字段不对：%+v", vs[0])
	}
	if got := GitVersionsFor([]string{"v0.9.0", "not-semver"}, "r", ">=1.0.0"); len(got) != 0 {
		t.Fatalf("不应有命中：%v", got)
	}
}

func TestImageVersionsFor(t *testing.T) {
	vs := ImageVersionsFor([]string{"2.0.0", "2.1.0", "1.9.0", "latest"}, "reg.example.com/ns/b", ">=2.0.0")
	if len(vs) != 2 || vs[0].Version != "2.1.0" || vs[1].Version != "2.0.0" {
		t.Fatalf("image 版本不对：%+v", vs)
	}
	if vs[0].Source != "image" || vs[0].SourceRef != "reg.example.com/ns/b" {
		t.Fatalf("来源字段不对：%+v", vs[0])
	}
}

func TestHTTPRegistryTagFetcher(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"name":"ns/b","tags":["2.0.0","2.1.0"]}`))
	}))
	defer srv.Close()
	f := &HTTPRegistryTagFetcher{Token: "tok"}
	tags, err := f.FetchTags(context.Background(), srv.URL+"/ns/b")
	if err != nil {
		t.Fatalf("FetchTags: %v", err)
	}
	if gotPath != "/v2/ns/b/tags/list" || gotAuth != "Bearer tok" {
		t.Fatalf("请求不对：path=%s auth=%s", gotPath, gotAuth)
	}
	if len(tags) != 2 || tags[0] != "2.0.0" {
		t.Fatalf("tags 不对：%v", tags)
	}
	if _, err := f.FetchTags(context.Background(), "justname"); err == nil {
		t.Fatal("非法镜像 repo 应报错")
	}
}

func TestHTTPRegistryTagFetcherBearerChallenge(t *testing.T) {
	var srv *httptest.Server
	var tokenCalled bool
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/ns/b/tags/list":
			if r.Header.Get("Authorization") == "Bearer issued-token" {
				_, _ = w.Write([]byte(`{"name":"ns/b","tags":["1.0.0","1.1.0"]}`))
				return
			}
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg.example.com",scope="repository:ns/b:pull"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`))
		case "/token":
			u, p, ok := r.BasicAuth()
			if !ok || u != "user" || p != "pw" ||
				r.URL.Query().Get("service") != "reg.example.com" ||
				r.URL.Query().Get("scope") != "repository:ns/b:pull" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			tokenCalled = true
			_, _ = w.Write([]byte(`{"access_token":"issued-token"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	f := &HTTPRegistryTagFetcher{Username: "user", Password: "pw"}
	tags, err := f.FetchTags(context.Background(), srv.URL+"/ns/b")
	if err != nil {
		t.Fatalf("FetchTags: %v", err)
	}
	if !tokenCalled || len(tags) != 2 || tags[0] != "1.0.0" {
		t.Fatalf("token 换票流程不对：called=%v tags=%v", tokenCalled, tags)
	}

	// 没配账号密码（匿名）→ token 服务 401 → 报错
	f2 := &HTTPRegistryTagFetcher{}
	if _, err := f2.FetchTags(context.Background(), srv.URL+"/ns/b"); err == nil {
		t.Fatal("匿名且需要认证应报错")
	}
}
