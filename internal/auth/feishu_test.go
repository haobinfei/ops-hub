package auth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSanitizeNext(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", "/"},
		{"/", "/"},
		{"/iam", "/iam"},
		{"/iam?tab=users", "/iam?tab=users"},
		{"iam", "/"},        // 必须以 / 开头
		{"//evil.com", "/"}, // 协议相对 → 钓鱼跳板
		{"http://evil.com", "/"},
		{"/a\\b", "/"},    // 反斜杠
		{"/a\nb", "/"},    // 控制字符
		{"#/iam", "/iam"}, // 容错：带 hash 前缀也能接住
		{"#iam", "/"},     // 但裸相对名不行（必须以 / 开头）
	}
	for _, c := range cases {
		if got := sanitizeNext(c.in); got != c.want {
			t.Errorf("sanitizeNext(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFeishuExchangeToken(t *testing.T) {
	ctx := context.Background()
	var gotForm map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		gotForm = map[string]string{}
		for k := range r.PostForm {
			gotForm[k] = r.PostForm.Get(k)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"u-abc","token_type":"Bearer","expires_in":6900}`)
	}))
	defer srv.Close()

	tok, err := feishuExchangeToken(ctx, srv.Client(), srv.URL, "cli_x", "sec", "code1", "https://hub.ss-vip.cn/api/v1/auth/feishu/callback")
	if err != nil {
		t.Fatal(err)
	}
	if tok != "u-abc" {
		t.Fatalf("token = %q, want u-abc", tok)
	}
	for k, want := range map[string]string{
		"grant_type": "authorization_code", "client_id": "cli_x", "client_secret": "sec",
		"code": "code1", "redirect_uri": "https://hub.ss-vip.cn/api/v1/auth/feishu/callback",
	} {
		if gotForm[k] != want {
			t.Errorf("form[%s] = %q, want %q", k, gotForm[k], want)
		}
	}
}

func TestFeishuExchangeTokenRejectsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"code 已使用"}`)
	}))
	defer srv.Close()
	if _, err := feishuExchangeToken(context.Background(), srv.Client(), srv.URL, "c", "s", "x", "r"); err == nil {
		t.Fatal("飞书返回 error 时应当报错")
	}
}

func TestFeishuFetchUser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer u-abc" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"open_id":"ou_x1","union_id":"un_1","name":"张三","email":"zhang@example.com"}}`)
	}))
	defer srv.Close()

	info, err := feishuFetchUser(context.Background(), srv.Client(), srv.URL, "u-abc")
	if err != nil {
		t.Fatal(err)
	}
	if info.OpenID != "ou_x1" || info.Name != "张三" || info.Email != "zhang@example.com" {
		t.Fatalf("解析结果不对: %+v", info)
	}
}

func TestFeishuFetchUserErrorCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":99991663,"msg":"token 无效"}`)
	}))
	defer srv.Close()
	if _, err := feishuFetchUser(context.Background(), srv.Client(), srv.URL, "u-bad"); err == nil {
		t.Fatal("code != 0 时应当报错")
	}
}
