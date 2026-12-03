package exec

// 用 client_credentials 换云厂商需要的 OIDC 令牌。
//
// 存在的理由：这个集群不是 ACK，集群自己的 issuer 是集群内域名，阿里云拉不到
// JWKS，所以 RRSA 那套用不了。但平台自己有公网 OIDC 服务（authd），
// 让 tfrun 以一个「机密客户端」的身份去换 token，效果等价于自建 RRSA：
// 没有长期密钥，token 十几分钟过期，失效半径是单个客户端。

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

type tokenSource struct {
	endpoint string
	clientID string
	secret   string
	scope    string
	hc       *http.Client

	mu  sync.Mutex
	tok string
	exp time.Time
}

func newTokenSource(endpoint, clientID, secret string) *tokenSource {
	if secret == "" {
		return nil
	}
	return &tokenSource{
		endpoint: endpoint,
		clientID: clientID,
		secret:   secret,
		scope:    "machine",
		hc:       &http.Client{Timeout: 15 * time.Second},
	}
}

// token 返回可用令牌，按过期时间缓存。
//
// 缓存不是优化，是必要：一次 apply 可能跑几十分钟，中途不能因为 token 过期而失败；
// 但每次 run 都换一次也无所谓（token 端点很轻）。这里按 exp 缓存，
// 提前 60 秒失效，避免边界上刚好过期。
func (t *tokenSource) token(ctx context.Context) (string, error) {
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
		// 不回显 secret；只带状态码与响应体前 200 字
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

// stsCredentials 是 AssumeRoleWithOIDC 换回来的临时凭证。
type stsCredentials struct {
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
	Expires         time.Time
}

// oidcExchange 把「客户端凭据换 token」和「token 换云角色」两步串起来。
//
// 为什么要自己调 STS：alicloud provider 1.x 没有 role_arn / oidc_token 参数，
// 只认 access_key + security_token（或 credentials_uri）。它不会替我们调
// AssumeRoleWithOIDC，所以这一步必须由 runner 完成。
//
// 换回来的仍是临时凭证（默认 1 小时），不落长期密钥——这一点没有妥协。
type oidcExchange struct {
	tokens      *tokenSource
	providerARN string
	stsURL      string
	hc          *http.Client

	mu    sync.Mutex
	creds *stsCredentials
}

func newOIDCExchange(tokens *tokenSource, providerARN string) *oidcExchange {
	if tokens == nil || providerARN == "" {
		return nil
	}
	return &oidcExchange{
		tokens:      tokens,
		providerARN: providerARN,
		stsURL:      "https://sts.aliyuncs.com/",
		hc:          &http.Client{Timeout: 20 * time.Second},
	}
}

func (e *oidcExchange) credentials(ctx context.Context, roleARN string) (*stsCredentials, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.creds != nil && time.Now().Before(e.creds.Expires.Add(-5*time.Minute)) {
		return e.creds, nil
	}

	tok, err := e.tokens.token(ctx)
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
		"RoleSessionName": {"opshub-tfrun"},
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
		// 常见 Code：InvalidAudience（RAM 里的客户端 ID 与 token aud 不一致）、
		// InvalidSubject（信任策略 sub 不对）、NoPermission（角色没绑策略）
		return nil, fmt.Errorf("AssumeRoleWithOIDC 失败: %s %s", out.Code, out.Message)
	}

	exp := time.Now().Add(time.Hour)
	if t, err := time.Parse(time.RFC3339, out.Credentials.Expiration); err == nil {
		exp = t
	}
	e.creds = &stsCredentials{
		AccessKeyID:     out.Credentials.AccessKeyID,
		AccessKeySecret: out.Credentials.AccessKeySecret,
		SecurityToken:   out.Credentials.SecurityToken,
		Expires:         exp,
	}
	return e.creds, nil
}
