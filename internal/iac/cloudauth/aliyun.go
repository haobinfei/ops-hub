// Package cloudauth 提供「平台身份 → 云临时凭证」的兑换。
//
// 目前只实现阿里云：authd 的机密客户端换 OIDC token，再 AssumeRoleWithOIDC 换角色。
// 之所以抽成独立包：runner（tfrun）和清单采集（cored）都要用，
// 但两者不该互相 import —— 一个带 pgx 的 runner 包被 API 进程依赖会很难看。
package cloudauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// TokenSource 用 client_credentials 换一个短命 token，并按过期时间缓存。
type TokenSource struct {
	endpoint string
	clientID string
	secret   string
	scope    string
	hc       *http.Client

	mu  sync.Mutex
	tok string
	exp time.Time
}

func NewTokenSource(endpoint, clientID, secret string) *TokenSource {
	if secret == "" {
		return nil
	}
	return &TokenSource{
		endpoint: endpoint,
		clientID: clientID,
		secret:   secret,
		scope:    "machine",
		hc:       &http.Client{Timeout: 15 * time.Second},
	}
}

func (t *TokenSource) Token(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tok != "" && time.Now().Before(t.exp) {
		return t.tok, nil
	}

	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {t.clientID},
		"client_secret": {t.secret},
		"scope":         {t.scope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := t.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("请求 %s: %w", t.endpoint, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("换 token 失败（HTTP %d）: %s", resp.StatusCode, tail(string(body), 200))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("解析 token 响应: %w", err)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("token 响应里没有 access_token")
	}

	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	early := ttl / 5
	if early > 60*time.Second {
		early = 60 * time.Second
	}
	t.tok = out.AccessToken
	t.exp = time.Now().Add(ttl - early)
	return t.tok, nil
}

// Credentials 是 AssumeRoleWithOIDC 换回来的临时凭证。
type Credentials struct {
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
	Expires         time.Time
}

// Exchange 把「客户端凭据换 token」和「token 换云角色」串起来。
//
// 为什么要自己调 STS：alicloud provider 1.x 没有 role_arn / oidc_token 参数，
// 只认 access_key + security_token，它不会替我们调 AssumeRoleWithOIDC。
type Exchange struct {
	tokens      *TokenSource
	providerARN string
	stsURL      string
	session     string
	hc          *http.Client

	mu    sync.Mutex
	creds map[string]*Credentials
}

func NewExchange(tokens *TokenSource, providerARN string) *Exchange {
	if tokens == nil || providerARN == "" {
		return nil
	}
	return &Exchange{
		tokens:      tokens,
		providerARN: providerARN,
		stsURL:      "https://sts.aliyuncs.com/",
		session:     "opshub-platform",
		hc:          &http.Client{Timeout: 20 * time.Second},
	}
}

// WithSession 设置角色会话名：云审计里能据此区分「平台清单」和「runner 执行」。
func (e *Exchange) WithSession(name string) *Exchange {
	e.session = name
	return e
}

func (e *Exchange) AssumeRole(ctx context.Context, roleARN string) (*Credentials, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c, ok := e.creds[roleARN]; ok && time.Now().Before(c.Expires.Add(-5*time.Minute)) {
		return c, nil
	}

	tok, err := e.tokens.Token(ctx)
	if err != nil {
		return nil, err
	}
	// STS 的匿名接口要求带 Timestamp（不带会返回 MissingTimestamp，
	// 而不是「凭证无效」——第一次踩会以为是 token 的问题）。
	form := url.Values{
		"Action":          {"AssumeRoleWithOIDC"},
		"Version":         {"2015-04-01"},
		"Format":          {"JSON"},
		"Timestamp":       {time.Now().UTC().Format("2006-01-02T15:04:05Z")},
		"RoleSessionName": {e.session},
		"RoleArn":         {roleARN},
		"OIDCProviderArn": {e.providerARN},
		"OIDCToken":       {tok},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.stsURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := e.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 STS: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	var out struct {
		Credentials struct {
			AccessKeyID     string `json:"AccessKeyId"`
			AccessKeySecret string `json:"AccessKeySecret"`
			SecurityToken   string `json:"SecurityToken"`
			Expiration      string `json:"Expiration"`
		} `json:"Credentials"`
		Code    string `json:"Code"`
		Message string `json:"Message"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("解析 STS 响应: %w（原始: %s）", err, tail(string(body), 200))
	}
	if out.Credentials.AccessKeyID == "" {
		// 常见 Code：InvalidAudience（RAM 客户端 ID 与 token aud 不一致）、
		// InvalidSubject（信任策略 sub 不对）、NoPermission（角色没绑策略）
		return nil, fmt.Errorf("AssumeRoleWithOIDC 失败: %s %s", out.Code, out.Message)
	}

	exp := time.Now().Add(time.Hour)
	if t, err := time.Parse(time.RFC3339, out.Credentials.Expiration); err == nil {
		exp = t
	}
	c := &Credentials{
		AccessKeyID:     out.Credentials.AccessKeyID,
		AccessKeySecret: out.Credentials.AccessKeySecret,
		SecurityToken:   out.Credentials.SecurityToken,
		Expires:         exp,
	}
	if e.creds == nil {
		e.creds = map[string]*Credentials{}
	}
	e.creds[roleARN] = c
	return c, nil
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
