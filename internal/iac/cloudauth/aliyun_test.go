package cloudauth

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
		_ = r.ParseForm()
		if r.PostForm.Get("grant_type") != "client_credentials" || r.PostForm.Get("scope") != "machine" {
			t.Errorf("请求参数不对: %v", r.PostForm)
		}
		fmt.Fprint(w, `{"access_token":"tok-1","expires_in":900}`)
	}))
	defer srv.Close()

	ts := NewTokenSource(srv.URL, "cid", "s3cret")
	a, err := ts.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := ts.Token(context.Background())
	if a != "tok-1" || b != a {
		t.Errorf("token 不一致: %q %q", a, b)
	}
	// 缓存必须生效：长 apply 中途不能反复打 token 端点
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("token 端点被调用 %d 次，期望 1", n)
	}
}

func TestTokenSourceWithoutSecret(t *testing.T) {
	if NewTokenSource("http://x", "cid", "") != nil {
		t.Fatal("没有 secret 时不应构造")
	}
}

func TestTokenSourceHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"invalid_client"}`)
	}))
	defer srv.Close()
	_, err := NewTokenSource(srv.URL, "cid", "bad").Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("应带状态码: %v", err)
	}
}

func TestAssumeRole(t *testing.T) {
	var gotProvider, gotSession string
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotProvider = r.PostForm.Get("OIDCProviderArn")
		gotSession = r.PostForm.Get("RoleSessionName")
		if r.PostForm.Get("Timestamp") == "" {
			t.Error("STS 匿名接口必须带 Timestamp")
		}
		fmt.Fprint(w, `{"Credentials":{"AccessKeyId":"STS.AK","AccessKeySecret":"SK","SecurityToken":"TOK","Expiration":"2099-01-01T00:00:00Z"}}`)
	}))
	defer sts.Close()
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"t","expires_in":900}`)
	}))
	defer tok.Close()

	ex := NewExchange(NewTokenSource(tok.URL, "cid", "secret"), "acs:ram::1:oidc-provider/p")
	ex.stsURL = sts.URL
	ex.WithSession("opshub-inventory")
	c, err := ex.AssumeRole(context.Background(), "acs:ram::1:role/r")
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessKeyID != "STS.AK" || c.SecurityToken != "TOK" {
		t.Errorf("凭证不对: %+v", c)
	}
	// 会话名要能区分调用方：云审计里靠它分辨平台清单与 runner 执行
	if gotSession != "opshub-inventory" || gotProvider != "acs:ram::1:oidc-provider/p" {
		t.Errorf("请求参数不对: session=%s provider=%s", gotSession, gotProvider)
	}
}

func TestAssumeRoleSurfacesSTSError(t *testing.T) {
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"Code":"InvalidAudience","Message":"audience mismatch"}`)
	}))
	defer sts.Close()
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"t","expires_in":900}`)
	}))
	defer tok.Close()

	ex := NewExchange(NewTokenSource(tok.URL, "cid", "secret"), "acs:ram::1:oidc-provider/p")
	ex.stsURL = sts.URL
	if _, err := ex.AssumeRole(context.Background(), "acs:ram::1:role/r"); err == nil || !strings.Contains(err.Error(), "InvalidAudience") {
		t.Fatalf("应把错误码带出来: %v", err)
	}
}
