package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (s *Server) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	iss := s.cfg.Issuer
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                iss,
		"authorization_endpoint":                iss + "/oauth/authorize",
		"token_endpoint":                        iss + "/oauth/token",
		"userinfo_endpoint":                     iss + "/oauth/userinfo",
		"jwks_uri":                              iss + "/.well-known/jwks.json",
		"revocation_endpoint":                   iss + "/oauth/revoke",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token", "client_credentials"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"scopes_supported":                      []string{"openid", "profile", "email", "groups", "offline_access"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post", "none"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (s *Server) handleJWKS(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.signer.JWKS())
}

// ---------- /oauth/authorize ----------

func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	state := q.Get("state")
	scope := normalizeScope(q.Get("scope"))
	nonce := q.Get("nonce")
	challenge := q.Get("code_challenge")
	method := q.Get("code_challenge_method")

	c, err := s.store.ClientByID(r.Context(), clientID)
	if err != nil {
		authorizeErrorPage(w, http.StatusBadRequest, "未知的 client_id")
		return
	}
	// redirect_uri 必须先校验，不合法时绝对不能跳转——否则会变成开放重定向
	if redirectURI == "" || !c.AllowsRedirect(redirectURI) {
		authorizeErrorPage(w, http.StatusBadRequest, "redirect_uri 未在客户端注册")
		return
	}
	if q.Get("response_type") != "code" {
		redirectErr(w, r, redirectURI, state, "unsupported_response_type", "仅支持 code")
		return
	}
	if !strings.Contains(" "+scope+" ", " openid ") {
		redirectErr(w, r, redirectURI, state, "invalid_scope", "必须包含 openid")
		return
	}
	for _, sc := range strings.Fields(scope) {
		// offline_access 只是「请给我 refresh token」，不涉及任何数据访问，
		// 不按客户端白名单限制——否则每个新客户端都要先补一次 scope。
		if sc == "offline_access" {
			continue
		}
		if !c.AllowsScope(sc) {
			redirectErr(w, r, redirectURI, state, "invalid_scope", "客户端未获授权使用 "+sc)
			return
		}
	}
	if c.IsPublic() {
		if challenge == "" || method != "S256" {
			redirectErr(w, r, redirectURI, state, "invalid_request", "public 客户端必须使用 PKCE(S256)")
			return
		}
	}

	u, _, err := s.currentUser(r)
	if err != nil {
		authorizeErrorPage(w, http.StatusInternalServerError, "内部错误")
		return
	}
	if u == nil {
		next := url.QueryEscape(r.URL.RequestURI())
		http.Redirect(w, r, "/login.html?next="+next, http.StatusFound)
		return
	}

	code, hash, err := newSessionToken()
	if err != nil {
		authorizeErrorPage(w, http.StatusInternalServerError, "内部错误")
		return
	}
	if err := s.store.CreateCode(r.Context(), hash, c.ClientID, u.ID, redirectURI, scope, nonce, challenge, method,
		time.Now().Add(s.cfg.CodeTTL)); err != nil {
		authorizeErrorPage(w, http.StatusInternalServerError, "创建授权码失败")
		return
	}

	u2, _ := url.Parse(redirectURI)
	qq := u2.Query()
	qq.Set("code", code)
	if state != "" {
		qq.Set("state", state)
	}
	u2.RawQuery = qq.Encode()
	http.Redirect(w, r, u2.String(), http.StatusFound)
}

// ---------- /oauth/token ----------

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		tokenErr(w, http.StatusBadRequest, "invalid_request", "表单解析失败")
		return
	}
	grant := r.PostForm.Get("grant_type")

	clientID, clientSecret, hasBasic := r.BasicAuth()
	if !hasBasic {
		clientID = r.PostForm.Get("client_id")
		clientSecret = r.PostForm.Get("client_secret")
	}
	c, err := s.store.ClientByID(r.Context(), clientID)
	if err != nil {
		tokenErr(w, http.StatusUnauthorized, "invalid_client", "客户端认证失败")
		return
	}
	if !c.IsPublic() {
		if clientSecret == "" || !VerifyPassword(c.SecretHash, clientSecret) {
			tokenErr(w, http.StatusUnauthorized, "invalid_client", "客户端认证失败")
			return
		}
	}

	switch grant {
	case "authorization_code":
		s.grantCode(w, r, c)
	case "refresh_token":
		s.grantRefresh(w, r, c)
	case "client_credentials":
		s.grantClientCredentials(w, r, c)
	default:
		tokenErr(w, http.StatusBadRequest, "unsupported_grant_type", "不支持的 grant_type")
	}
}

// grantClientCredentials 签发「机器身份」token。
//
// 用途是云厂商的 OIDC 联邦（阿里云 AssumeRoleWithOIDC 等）：runner 没有人可以
// 点登录，只能拿 client_id/secret 自己换一个短命 token。
//
// 两道闸，缺一不可：
//   - 必须是机密客户端：public 客户端没有 secret，等于谁都能冒充这把身份；
//   - 客户端必须显式拥有 machine scope：不新加「机器」这个能力位，就没法
//     把「能登录」和「能对外代表平台」分开。
func (s *Server) grantClientCredentials(w http.ResponseWriter, r *http.Request, c *Client) {
	if c.IsPublic() {
		tokenErr(w, http.StatusUnauthorized, "invalid_client", "client_credentials 只支持机密客户端")
		return
	}
	if !c.AllowsScope(scopeMachine) {
		tokenErr(w, http.StatusBadRequest, "invalid_scope", "客户端未获授权使用 "+scopeMachine)
		return
	}
	scope := normalizeScope(r.PostForm.Get("scope"))
	if scope == "" {
		scope = scopeMachine
	}
	for _, sc := range strings.Fields(scope) {
		if sc == "offline_access" {
			continue
		}
		if !c.AllowsScope(sc) {
			tokenErr(w, http.StatusBadRequest, "invalid_scope", "客户端未获授权使用 "+sc)
			return
		}
	}
	ttl := s.cfg.AccessTokenTTL
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	tok, err := s.signer.SignClient(c.ClientID, c.ClientID, scope, ttl)
	if err != nil {
		tokenErr(w, http.StatusInternalServerError, "server_error", "签发失败")
		return
	}
	// 不发 refresh token：机器可以随时用 secret 再换一次，
	// 而 refresh token 会变成第二份长期凭据，反而更难管。
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": tok,
		"token_type":   "Bearer",
		"expires_in":   int(ttl.Seconds()),
		"scope":        scope,
	})
}

func (s *Server) grantCode(w http.ResponseWriter, r *http.Request, c *Client) {
	code := r.PostForm.Get("code")
	redirectURI := r.PostForm.Get("redirect_uri")
	verifier := r.PostForm.Get("code_verifier")
	if code == "" {
		tokenErr(w, http.StatusBadRequest, "invalid_request", "缺少 code")
		return
	}

	sum := sha256.Sum256([]byte(code))
	row, err := s.store.ConsumeCode(r.Context(), sum[:])
	if err != nil {
		switch {
		case errors.Is(err, ErrCodeUsed):
			tokenErr(w, http.StatusBadRequest, "invalid_grant", "授权码已被使用")
		case errors.Is(err, ErrCodeExpired):
			tokenErr(w, http.StatusBadRequest, "invalid_grant", "授权码已过期")
		default:
			tokenErr(w, http.StatusBadRequest, "invalid_grant", "授权码无效")
		}
		return
	}
	if row.ClientID != c.ClientID {
		tokenErr(w, http.StatusBadRequest, "invalid_grant", "授权码不属于该客户端")
		return
	}
	if redirectURI != row.RedirectURI {
		tokenErr(w, http.StatusBadRequest, "invalid_grant", "redirect_uri 不一致")
		return
	}
	if row.Challenge != "" {
		if verifier == "" || !verifyPKCE(verifier, row.Challenge) {
			tokenErr(w, http.StatusBadRequest, "invalid_grant", "PKCE 校验失败")
			return
		}
	} else if c.IsPublic() {
		tokenErr(w, http.StatusBadRequest, "invalid_grant", "public 客户端缺少 PKCE")
		return
	}

	u, err := s.store.UserByID(r.Context(), row.UserID)
	if err != nil || !u.IsActive() {
		tokenErr(w, http.StatusBadRequest, "invalid_grant", "用户不可用")
		return
	}

	access, err := s.signer.Sign(u, c.ClientID, row.Scope, s.cfg.AccessTokenTTL)
	if err != nil {
		tokenErr(w, http.StatusInternalServerError, "server_error", "签发失败")
		return
	}
	idToken := ""
	if strings.Contains(" "+row.Scope+" ", " openid ") {
		idToken, err = s.signer.SignIDToken(u, c.ClientID, row.Nonce, s.cfg.AccessTokenTTL)
		if err != nil {
			tokenErr(w, http.StatusInternalServerError, "server_error", "签发失败")
			return
		}
	}
	refresh, err := s.issueRefresh(r, c.ClientID, u.ID, row.Scope)
	if err != nil {
		tokenErr(w, http.StatusInternalServerError, "server_error", "签发失败")
		return
	}

	resp := map[string]any{
		"access_token": access,
		"token_type":   "Bearer",
		"expires_in":   int(s.cfg.AccessTokenTTL.Seconds()),
		"scope":        row.Scope,
	}
	if idToken != "" {
		resp["id_token"] = idToken
	}
	if refresh != "" {
		resp["refresh_token"] = refresh
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) grantRefresh(w http.ResponseWriter, r *http.Request, c *Client) {
	raw := r.PostForm.Get("refresh_token")
	if raw == "" {
		tokenErr(w, http.StatusBadRequest, "invalid_request", "缺少 refresh_token")
		return
	}
	sum := sha256.Sum256([]byte(raw))
	row, err := s.store.ConsumeRefresh(r.Context(), sum[:])
	if err != nil {
		tokenErr(w, http.StatusBadRequest, "invalid_grant", "refresh_token 无效或已撤销")
		return
	}
	if row.ClientID != c.ClientID {
		tokenErr(w, http.StatusBadRequest, "invalid_grant", "refresh_token 不属于该客户端")
		return
	}
	u, err := s.store.UserByID(r.Context(), row.UserID)
	if err != nil || !u.IsActive() {
		tokenErr(w, http.StatusBadRequest, "invalid_grant", "用户不可用")
		return
	}
	access, err := s.signer.Sign(u, c.ClientID, row.Scope, s.cfg.AccessTokenTTL)
	if err != nil {
		tokenErr(w, http.StatusInternalServerError, "server_error", "签发失败")
		return
	}
	refresh, err := s.issueRefresh(r, c.ClientID, u.ID, row.Scope)
	if err != nil {
		tokenErr(w, http.StatusInternalServerError, "server_error", "签发失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(s.cfg.AccessTokenTTL.Seconds()),
		"scope":         row.Scope,
		"refresh_token": refresh,
	})
}

func (s *Server) issueRefresh(r *http.Request, clientID, userID, scope string) (string, error) {
	if !strings.Contains(" "+scope+" ", " offline_access ") {
		return "", nil
	}
	raw, hash, err := newSessionToken()
	if err != nil {
		return "", err
	}
	if err := s.store.CreateRefresh(r.Context(), hash, clientID, userID, scope, time.Now().Add(s.cfg.RefreshTTL)); err != nil {
		return "", err
	}
	return raw, nil
}

// ---------- userinfo / revoke ----------

func (s *Server) handleUserinfo(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		w.Header().Set("WWW-Authenticate", `Bearer realm="ops-hub"`)
		writeErr(w, http.StatusUnauthorized, "缺少 Bearer token")
		return
	}
	claims, err := s.signer.Verify(strings.TrimPrefix(auth, "Bearer "))
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeErr(w, http.StatusUnauthorized, "token 无效或已过期")
		return
	}
	out := map[string]any{"sub": claims.Subject}
	if strings.Contains(" "+claims.Scope+" ", " email ") {
		out["email"] = claims.Email
	}
	if strings.Contains(" "+claims.Scope+" ", " profile ") {
		out["name"] = claims.Name
	}
	if strings.Contains(" "+claims.Scope+" ", " groups ") {
		out["groups"] = claims.Groups
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeErr(w, http.StatusBadRequest, "表单解析失败")
		return
	}
	tok := r.PostForm.Get("token")
	if tok != "" {
		sum := sha256.Sum256([]byte(tok))
		_ = s.store.RevokeRefresh(r.Context(), sum[:])
	}
	// RFC 7009：无论 token 是否存在都返回 200
	w.WriteHeader(http.StatusOK)
}

// ---------- 工具 ----------

func normalizeScope(s string) string {
	seen := map[string]bool{}
	var out []string
	for _, f := range strings.Fields(s) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return "openid"
	}
	return strings.Join(out, " ")
}

func verifyPKCE(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

func tokenErr(w http.ResponseWriter, code int, errCode, desc string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, code, map[string]string{"error": errCode, "error_description": desc})
}

func redirectErr(w http.ResponseWriter, r *http.Request, redirectURI, state, code, desc string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		authorizeErrorPage(w, http.StatusBadRequest, desc)
		return
	}
	q := u.Query()
	q.Set("error", code)
	q.Set("error_description", desc)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func authorizeErrorPage(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>授权失败</title>
<body style="font:14px/1.6 system-ui;padding:40px;color:#1d1d1b">
<h2 style="font-size:16px">授权请求不合法</h2><p>%s</p></body>`, msg)
}
