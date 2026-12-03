package exec

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTokenSourceFetchAndCache(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("表单解析失败: %v", err)
		}
		if got := r.PostForm.Get("grant_type"); got != "client_credentials" {
			t.Errorf("grant_type = %q", got)
		}
		if got := r.PostForm.Get("client_id"); got != "opshub-tfrun" {
			t.Errorf("client_id = %q", got)
		}
		if got := r.PostForm.Get("client_secret"); got != "s3cret" {
			t.Errorf("client_secret 没带上")
		}
		if got := r.PostForm.Get("scope"); got != "machine" {
			t.Errorf("scope = %q，期望 machine", got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"tok-1","expires_in":900,"token_type":"Bearer","scope":"machine"}`)
	}))
	defer srv.Close()

	ts := newTokenSource(srv.URL, "opshub-tfrun", "s3cret")
	if ts == nil {
		t.Fatal("有 secret 时应能构造")
	}
	a, err := ts.token(context.Background())
	if err != nil {
		t.Fatalf("换 token 失败: %v", err)
	}
	b, err := ts.token(context.Background())
	if err != nil {
		t.Fatalf("第二次失败: %v", err)
	}
	if a != "tok-1" || b != a {
		t.Errorf("token 不一致: %q / %q", a, b)
	}
	// 缓存必须生效：一次 apply 里会反复调 tfEnv，不能每次都打 token 端点
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("token 端点被调用了 %d 次，期望 1 次", n)
	}
}

func TestTokenSourceWithoutSecret(t *testing.T) {
	// 没有 secret 时返回 nil：调用方据此判断「没配 OIDC」，
	// 而不是带着空密码去请求一个必然 401 的端点。
	if ts := newTokenSource("http://x", "cid", ""); ts != nil {
		t.Fatal("没有 secret 时不应构造 tokenSource")
	}
}

func TestTokenSourceHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"invalid_client"}`)
	}))
	defer srv.Close()

	ts := newTokenSource(srv.URL, "cid", "bad")
	if _, err := ts.token(context.Background()); err == nil {
		t.Fatal("401 应返回错误")
	} else if !strings.Contains(err.Error(), "401") {
		t.Errorf("错误里应带状态码，实际: %v", err)
	}
}

func TestTokenSourceMissingAccessToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"expires_in":900}`)
	}))
	defer srv.Close()

	ts := newTokenSource(srv.URL, "cid", "sec")
	if _, err := ts.token(context.Background()); err == nil {
		t.Fatal("没有 access_token 应报错，否则会把空串塞进环境变量")
	}
}
