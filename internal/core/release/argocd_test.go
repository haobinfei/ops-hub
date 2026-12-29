package release

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPArgoClientGetApp(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/api/v1/applications/test-serving-next" {
			t.Errorf("path 不对：%s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{
			"spec":{"source":{"targetRevision":"0.8.0"},"syncPolicy":{}},
			"status":{"sync":{"status":"Synced","revision":"0.8.0"},"health":{"status":"Healthy"}}
		}`))
	}))
	defer srv.Close()
	c := &HTTPArgoClient{BaseURL: srv.URL, ReadToken: "read-tok", SyncToken: "sync-tok"}
	st, err := c.GetApp(context.Background(), "test-serving-next")
	if err != nil {
		t.Fatalf("GetApp: %v", err)
	}
	if gotAuth != "Bearer read-tok" {
		t.Fatalf("读应带只读 token：%q", gotAuth)
	}
	if st.SyncStatus != "Synced" || st.HealthStatus != "Healthy" || st.Revision != "0.8.0" ||
		st.TargetRevision != "0.8.0" || st.Automated {
		t.Fatalf("状态解析不对：%+v", st)
	}
}

func TestHTTPArgoClientSchemalessAutomatedDetected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"spec":{"source":{"targetRevision":"0.8.0"},"syncPolicy":{"automated":{"prune":true}}},"status":{"sync":{"status":"OutOfSync","revision":"0.7.0"},"health":{"status":"Healthy"}}}`))
	}))
	defer srv.Close()
	c := &HTTPArgoClient{BaseURL: srv.URL, ReadToken: "r"}
	st, err := c.GetApp(context.Background(), "test-serving")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Automated {
		t.Fatal("有 automated 字段应识别为 true（业务 app 关闭自动同步后应为 false）")
	}
	if st.SyncStatus != "OutOfSync" || st.Revision != "0.7.0" {
		t.Fatalf("状态不对：%+v", st)
	}
}

func TestHTTPArgoClientSync(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &HTTPArgoClient{BaseURL: srv.URL, ReadToken: "read-tok", SyncToken: "sync-tok"}
	if err := c.Sync(context.Background(), "test-serving", true); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if gotAuth != "Bearer sync-tok" {
		t.Fatalf("sync 应带写 token：%q", gotAuth)
	}
	if gotPath != "/api/v1/applications/test-serving/sync" {
		t.Fatalf("path 不对：%s", gotPath)
	}
	if gotBody["prune"] != true {
		t.Fatalf("body 应带 prune=true：%v", gotBody)
	}
	// 没配写 token → 明确报错，不静默成功
	c2 := &HTTPArgoClient{BaseURL: srv.URL}
	if err := c2.Sync(context.Background(), "test-serving", true); err == nil || !strings.Contains(err.Error(), "ARGOCD_SYNC_TOKEN") {
		t.Fatalf("缺 sync token 应报错：%v", err)
	}
}

func TestHTTPArgoClientErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := &HTTPArgoClient{BaseURL: srv.URL, ReadToken: "r", SyncToken: "s"}
	if _, err := c.GetApp(context.Background(), "x"); err == nil {
		t.Fatal("500 应报错")
	}
	if err := c.Sync(context.Background(), "x", true); err == nil {
		t.Fatal("500 应报错")
	}
	nf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer nf.Close()
	c2 := &HTTPArgoClient{BaseURL: nf.URL, ReadToken: "r"}
	if err := errNoErr(c2.GetApp(context.Background(), "nope")); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("404 应报不存在：%v", err)
	}
}

func errNoErr(_ *ArgoAppStatus, err error) error { return err }
