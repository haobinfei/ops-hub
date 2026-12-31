// Package auth 是运维中枢的认证服务（authd）。
//
// 边界：只管「你是谁」——登录、会话、OIDC 签发、用户与组、客户端注册。
// 不管「你能做什么」：业务授权由 core 的 authz 判定，这里只给出 platform_role，
// 用来决定「能不能进认证控制台」。
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/platform/config"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

const sessionCookie = "opshub_sid"

type Server struct {
	cfg     *config.Config
	store   *Store
	signer  *Signer
	mux     *http.ServeMux
	limiter *loginLimiter
	// dummyHash 用于「用户不存在」时也跑一次 bcrypt，避免用响应时间枚举账号。
	dummyHash string
	// fs 只打飞书的两个外呼（换 token、取用户信息），给个短超时：飞书挂了不能拖死登录页。
	fs *http.Client
}

func New(cfg *config.Config, pool *pgxpool.Pool) (*Server, error) {
	signer, err := LoadOrCreateSigner(cfg.JWTKeyDir, cfg.Issuer)
	if err != nil {
		return nil, err
	}
	dummy, err := HashPassword("ops-hub-dummy-password")
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:       cfg,
		store:     NewStore(pool),
		signer:    signer,
		mux:       http.NewServeMux(),
		limiter:   newLoginLimiter(5, time.Minute),
		dummyHash: dummy,
		fs:        &http.Client{Timeout: 10 * time.Second},
	}
	s.routes()
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	s.mux.HandleFunc("GET /.well-known/openid-configuration", s.handleDiscovery)
	s.mux.HandleFunc("GET /.well-known/jwks.json", s.handleJWKS)
	s.mux.HandleFunc("GET /oauth/authorize", s.handleAuthorize)
	s.mux.HandleFunc("POST /oauth/token", s.handleToken)
	s.mux.HandleFunc("GET /oauth/userinfo", s.handleUserinfo)
	s.mux.HandleFunc("POST /oauth/revoke", s.handleRevoke)

	s.mux.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.handleLogout)
	s.mux.HandleFunc("GET /api/v1/auth/me", s.handleMe)

	// 飞书扫码登录（ADR 0009）。sso 给登录页探测入口显隐；
	// start/callback 是 OAuth 的两跳。nginx 的 /api/v1/auth 白名单已覆盖，不用改反代。
	s.mux.HandleFunc("GET /api/v1/auth/sso", s.handleSSOProviders)
	s.mux.HandleFunc("GET /api/v1/auth/feishu/start", s.handleFeishuStart)
	s.mux.HandleFunc("GET /api/v1/auth/feishu/callback", s.handleFeishuCallback)

	s.mux.HandleFunc("GET /api/v1/users", s.requireAdmin(s.handleListUsers))
	s.mux.HandleFunc("POST /api/v1/users", s.requireAdmin(s.handleCreateUser))
	s.mux.HandleFunc("PATCH /api/v1/users/{id}", s.requireAdmin(s.handleUpdateUser))
	s.mux.HandleFunc("POST /api/v1/users/{id}/password", s.requireAdmin(s.handleSetPassword))

	// 团队（groups）与成员：团队的资源作用域在 core，这里管成员/负责人
	s.mux.HandleFunc("GET /api/v1/groups", s.requireAdmin(s.handleListTeams))
	s.mux.HandleFunc("POST /api/v1/groups", s.requireAdmin(s.handleCreateTeam))
	s.mux.HandleFunc("GET /api/v1/users/search", s.requireAdmin(s.handleFindUsers))
	s.mux.HandleFunc("POST /api/v1/groups/{id}/members", s.requireAdmin(s.handleAddMember))
	s.mux.HandleFunc("DELETE /api/v1/groups/{id}/members/{user_id}", s.requireAdmin(s.handleRemoveMember))

	s.mux.HandleFunc("GET /api/v1/clients", s.requireAdmin(s.handleListClients))
	s.mux.HandleFunc("POST /api/v1/clients", s.requireAdmin(s.handleCreateClient))
	s.mux.HandleFunc("PATCH /api/v1/clients/{client_id}", s.requireAdmin(s.handleUpdateClient))
	s.mux.HandleFunc("DELETE /api/v1/clients/{client_id}", s.requireAdmin(s.handleDeleteClient))

	if s.cfg.WebDist != "" {
		s.mux.Handle("/", spaHandler(s.cfg.WebDist))
	}
}

// spaHandler 托管前端：静态文件直出，找不到的路径回退到 index.html。
// 前端用的是 hash 路由，理论上不会产生深链请求；但 /login 这类路径仍需要回退，
// 否则刷新会 404。
func spaHandler(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	index := filepath.Join(dir, "index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := filepath.Clean("/" + strings.TrimPrefix(r.URL.Path, "/"))
		full := filepath.Join(dir, clean)
		if st, err := os.Stat(full); err == nil && !st.IsDir() {
			files.ServeHTTP(w, r)
			return
		}
		if st, err := os.Stat(full); err == nil && st.IsDir() {
			if _, err := os.Stat(filepath.Join(full, "index.html")); err == nil {
				files.ServeHTTP(w, r)
				return
			}
		}
		http.ServeFile(w, r, index)
	})
}

// ---------- 会话 ----------

func newSessionToken() (raw string, hash []byte, err error) {
	b := make([]byte, 32)
	if _, err = rand.Read(b); err != nil {
		return "", nil, err
	}
	raw = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(raw))
	return raw, sum[:], nil
}

func (s *Server) setSessionCookie(w http.ResponseWriter, raw string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    raw,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(s.cfg.SessionTTL.Seconds()),
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true,
		Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
}

// currentUser 从 cookie 解析会话；没有会话返回 (nil, nil)。
func (s *Server) currentUser(r *http.Request) (*User, []byte, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, nil, nil
	}
	sum := sha256.Sum256([]byte(c.Value))
	uid, err := s.store.SessionUserID(r.Context(), sum[:])
	if errors.Is(err, ErrNotFound) {
		return nil, sum[:], nil
	}
	if err != nil {
		return nil, sum[:], err
	}
	u, err := s.store.UserByID(r.Context(), uid)
	if errors.Is(err, ErrNotFound) || (u != nil && !u.IsActive()) {
		return nil, sum[:], nil
	}
	return u, sum[:], err
}

type ctxKey struct{}

func withUser(ctx context.Context, u *User) context.Context {
	return context.WithValue(ctx, ctxKey{}, u)
}

func userFrom(ctx context.Context) *User {
	u, _ := ctx.Value(ctxKey{}).(*User)
	return u
}

// requireAdmin 要求登录且 platform_role=admin。
func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, _, err := s.currentUser(r)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "内部错误")
			return
		}
		if u == nil {
			writeErr(w, http.StatusUnauthorized, "未登录")
			return
		}
		if !u.IsAdmin() {
			writeErr(w, http.StatusForbidden, "需要管理员")
			return
		}
		next(w, r.WithContext(withUser(r.Context(), u)))
	}
}

// ---------- 杂项 ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func readJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// sameOrigin 用于 cookie 鉴权的写接口，挡掉跨站表单提交。
// SameSite=Lax 已经挡了大部分，这一层是给老浏览器和不支持 SameSite 的客户端兜底。
func (s *Server) sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // 非浏览器客户端（curl / 服务端调用），没有 CSRF 风险
	}
	for _, o := range s.cfg.AllowedOrigins {
		if strings.EqualFold(o, origin) {
			return true
		}
	}
	if host := r.Host; host != "" {
		if strings.EqualFold(origin, "http://"+host) || strings.EqualFold(origin, "https://"+host) {
			return true
		}
	}
	return false
}

// loginLimiter 按邮箱限速，防在线爆破。进程内实现：多副本时每副本独立计数，
// 对内部系统的规模足够；要全局一致再接 Redis。
type loginLimiter struct {
	mu     sync.Mutex
	n      int
	win    time.Duration
	hits   map[string][]time.Time
	lastGC time.Time
}

func newLoginLimiter(n int, win time.Duration) *loginLimiter {
	return &loginLimiter{n: n, win: win, hits: map[string][]time.Time{}, lastGC: time.Now()}
}

func (l *loginLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Sub(l.lastGC) > 10*time.Minute {
		for k, v := range l.hits {
			if len(v) == 0 || now.Sub(v[len(v)-1]) > l.win {
				delete(l.hits, k)
			}
		}
		l.lastGC = now
	}
	keep := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if now.Sub(t) < l.win {
			keep = append(keep, t)
		}
	}
	if len(keep) >= l.n {
		l.hits[key] = keep
		return false
	}
	l.hits[key] = append(keep, now)
	return true
}

// Bootstrap 只在一个用户都没有时创建初始管理员。
// 不做「每次启动重置密码」——那会让线上被人用环境变量改密码。
func (s *Server) Bootstrap(ctx context.Context) error {
	n, err := s.store.CountUsers(ctx)
	if err != nil {
		return err
	}
	if n > 0 || s.cfg.AdminEmail == "" || s.cfg.AdminPassword == "" {
		return nil
	}
	if err := CheckPasswordPolicy(s.cfg.AdminEmail, s.cfg.AdminPassword); err != nil {
		return err
	}
	hash, err := HashPassword(s.cfg.AdminPassword)
	if err != nil {
		return err
	}
	u, err := s.store.CreateUser(ctx, s.cfg.AdminEmail, "管理员", hash, RoleAdmin)
	if err != nil {
		return err
	}
	logx.Infof("已创建初始管理员 %s（id=%s）", u.Email, u.ID)
	return nil
}
