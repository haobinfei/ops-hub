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
