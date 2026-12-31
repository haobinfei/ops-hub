// 飞书扫码登录（ADR 0009）：authd 直连飞书 OAuth，不引入外部 IdP。
//
// 流程：/start 颁发一次性 state（临时 cookie 保存）→ 302 到飞书授权页 → 用户扫码同意 →
// /callback 校验 state → 授权码换 user_access_token → user_info 取身份 →
// 按 open_id 找到（首次按邮箱匹配，再不行按 JIT 建号）平台用户 → 复用密码登录同一套会话。
// 对下游（core 鉴权、OIDC 签发）来说这就是一次普通登录，它们不需要知道飞书的存在。
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	feishuStateCookie = "opshub_feishu_st"
	feishuStatePath   = "/api/v1/auth/feishu/"

	// noPasswordHash 不是合法 bcrypt 串：任何密码比对都失败。
	// JIT 建出的号没有密码可登，只能走飞书；要加密码就在控制台「重置密码」。
	noPasswordHash = "!feishu-jit"
)

// handleSSOProviders 登录页探测：飞书没配置时不渲染入口，避免用户点了才发现没开。
func (s *Server) handleSSOProviders(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"feishu": s.cfg.FeishuEnabled()})
}

// handleFeishuStart 发起授权：发一次性 state，302 到飞书授权页。
// redirect_uri 用 ISSUER 拼出来（浏览器能访问的地址），必须先加进飞书应用的安全设置白名单。
func (s *Server) handleFeishuStart(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.FeishuEnabled() {
		writeErr(w, http.StatusNotFound, "飞书登录未配置")
		return
	}
	next := sanitizeNext(r.URL.Query().Get("next"))
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		writeErr(w, http.StatusInternalServerError, "内部错误")
		return
	}
	state := hex.EncodeToString(b)
	// state 与 next 一起进临时 cookie（QueryEscape 让 next 里的非 ASCII 不进 cookie 值）。
	// SameSite=Lax 在跨站顶层导航（飞书跳回来）时会带上，正好够用；Path 收窄到回调前缀。
	http.SetCookie(w, &http.Cookie{
		Name: feishuStateCookie, Value: state + "|" + url.QueryEscape(next),
		Path: feishuStatePath, HttpOnly: true, Secure: s.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode, MaxAge: 600,
	})
	q := url.Values{
		"client_id":     {s.cfg.FeishuAppID},
		"redirect_uri":  {s.cfg.Issuer + "/api/v1/auth/feishu/callback"},
		"response_type": {"code"},
		"state":         {state},
	}
	http.Redirect(w, r, s.cfg.FeishuAuthzURL+"?"+q.Encode(), http.StatusFound)
}

// handleFeishuCallback 回调：state 校验 → 换 token → 取身份 → 落会话 → 跳回前端。
// 任何失败都回登录页带 feishu_error，不直接给 API 错误——这是浏览器跳转，不是 fetch。
func (s *Server) handleFeishuCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ip, ua := clientIP(r), r.UserAgent()

	wantState, next := "", "/"
	if c, err := r.Cookie(feishuStateCookie); err == nil && c.Value != "" {
		// 一次性：读完就清，重放/重试都必须重新走 start
		http.SetCookie(w, &http.Cookie{
			Name: feishuStateCookie, Value: "", Path: feishuStatePath,
			HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode, MaxAge: -1,
		})
		if i := strings.IndexByte(c.Value, '|'); i > 0 {
			wantState = c.Value[:i]
			if n, err := url.QueryUnescape(c.Value[i+1:]); err == nil {
				next = sanitizeNext(n)
			}
		}
	}
	fail := func(reason string) {
		dest := "/#/login?feishu_error=" + url.QueryEscape(reason) + "&next=" + url.QueryEscape(next)
		http.Redirect(w, r, dest, http.StatusFound)
	}

	state := r.URL.Query().Get("state")
	if wantState == "" || state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(wantState)) != 1 {
		fail("state")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		// 没带 code：通常是用户在授权页点了取消
		fail("denied")
		return
	}

	redirectURI := s.cfg.Issuer + "/api/v1/auth/feishu/callback"
	tok, err := feishuExchangeToken(ctx, s.fs, s.cfg.FeishuTokenURL, s.cfg.FeishuAppID, s.cfg.FeishuAppSecret, code, redirectURI)
	if err != nil {
		fail("failed")
		return
	}
	info, err := feishuFetchUser(ctx, s.fs, s.cfg.FeishuUserinfoURL, tok)
	if err != nil || info.OpenID == "" {
		fail("failed")
		return
	}

	u, err := s.store.UserByFeishuOpenID(ctx, info.OpenID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		fail("failed")
		return
	}
	needLink := false
	if u == nil && info.Email != "" {
		// 首次登录：按邮箱把飞书身份挂到已有用户上。平台账号是权威，飞书只是身份证。
		u2, err2 := s.store.UserByEmail(ctx, info.Email)
		if errors.Is(err2, ErrNotFound) {
			// 没有同邮箱用户，落到 JIT 分支
		} else if err2 != nil {
			fail("failed")
			return
		} else {
			u = u2
			needLink = true
		}
	}
	if u == nil {
		if !s.cfg.FeishuJIT {
			fail("unlinked")
			return
		}
		email := info.Email
		if email == "" {
			// 飞书没绑邮箱时给个只在本库有意义的占位邮箱（email 列 NOT NULL UNIQUE）。
			// open_id 全局唯一所以不会撞别人；解绑后再登录生成同一占位，能找回同一个人。
			email = "feishu-" + info.OpenID + "@feishu.local"
		}
		u, err = s.store.CreateUser(ctx, strings.ToLower(email), feishuName(info), noPasswordHash, RoleUser)
		if errors.Is(err, ErrEmailExists) {
			// 占位邮箱只可能撞在同一个 open_id 上（并发双击回调）：直接绑回这个号
			u, err = s.store.UserByEmail(ctx, strings.ToLower(email))
		}
		if err != nil {
			fail("failed")
			return
		}
		needLink = true
	}
	if !u.IsActive() {
		s.store.LogLogin(ctx, u.Email, &u.ID, "disabled", ip, ua)
		fail("disabled")
		return
	}
	if needLink {
		if err := s.store.LinkFeishu(ctx, u.ID, info.OpenID); errors.Is(err, ErrFeishuLinked) {
			fail("linked")
			return
		} else if err != nil {
			fail("failed")
			return
		}
	}

	raw, hash, err := newSessionToken()
	if err != nil {
		fail("failed")
		return
	}
	if err := s.store.CreateSession(ctx, u.ID, hash, ip, ua, time.Now().Add(s.cfg.SessionTTL)); err != nil {
		fail("failed")
		return
	}
	s.setSessionCookie(w, raw)
	_ = s.store.TouchLogin(ctx, u.ID)
	s.store.LogLogin(ctx, u.Email, &u.ID, "ok", ip, ua)
	http.Redirect(w, r, "/#"+next, http.StatusFound)
}

// sanitizeNext 只放行站内路径。回调后要跳回前端（hash 路由），开放重定向会变成
// 钓鱼跳板，所以这里收得很死：必须 / 开头、不能协议相对（//）、不能有反斜杠和控制字符。
func sanitizeNext(next string) string {
	next = strings.TrimSpace(next)
	next = strings.TrimPrefix(next, "#") // 容错：调用方可能把 hash 一并传过来
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.Contains(next, "\\") {
		return "/"
	}
	for _, r := range next {
		if r < 0x20 || r == 0x7f {
			return "/"
		}
	}
	return next
}

// ---------- 飞书外呼（端点可配置，测试里指向 httptest）----------

type feishuUser struct {
	OpenID  string
	UnionID string
	Name    string
	Email   string
}

// feishuExchangeToken 授权码换 user_access_token（OAuth v3 端点，表单编码）。
func feishuExchangeToken(ctx context.Context, hc *http.Client, tokenURL, appID, appSecret, code, redirectURI string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {appID},
		"client_secret": {appSecret},
		"code":          {code},
		"redirect_uri":  {redirectURI},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		Desc        string `json:"error_description"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, res.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("解析飞书 token 响应: %w", err)
	}
	if out.AccessToken == "" {
		if out.Error != "" {
			return "", fmt.Errorf("飞书拒绝授权码: %s %s", out.Error, out.Desc)
		}
		return "", fmt.Errorf("飞书 token 响应缺 access_token（HTTP %d）", res.StatusCode)
	}
	return out.AccessToken, nil
}

// feishuFetchUser 用 user_access_token 取飞书身份。
// email 需要应用开通「获取用户邮箱信息」权限，没有就不返回——登录不能强依赖它。
func feishuFetchUser(ctx context.Context, hc *http.Client, userinfoURL, accessToken string) (*feishuUser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, userinfoURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			OpenID  string `json:"open_id"`
			UnionID string `json:"union_id"`
			Name    string `json:"name"`
			Email   string `json:"email"`
		} `json:"data"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, res.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("解析飞书 user_info 响应: %w", err)
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("飞书 user_info: code=%d %s", out.Code, out.Msg)
	}
	return &feishuUser{OpenID: out.Data.OpenID, UnionID: out.Data.UnionID, Name: out.Data.Name, Email: out.Data.Email}, nil
}

func feishuName(info *feishuUser) string {
	if n := strings.TrimSpace(info.Name); n != "" {
		return n
	}
	return "飞书用户"
}
