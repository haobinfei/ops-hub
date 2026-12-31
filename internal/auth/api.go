package auth

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"
)

type userDTO struct {
	ID           string   `json:"id"`
	Email        string   `json:"email"`
	Name         string   `json:"name"`
	Role         string   `json:"role"`
	Status       string   `json:"status"`
	Groups       []string `json:"groups"`
	LastLoginAt  string   `json:"last_login_at,omitempty"`
	CreatedAt    string   `json:"created_at"`
	FeishuOpenID string   `json:"feishu_open_id,omitempty"`
}

func toDTO(u *User) userDTO {
	d := userDTO{
		ID: u.ID, Email: u.Email, Name: u.Name, Role: u.PlatformRole,
		Status: u.Status, Groups: u.Groups,
		CreatedAt: u.CreatedAt.Format(time.RFC3339),
	}
	if u.LastLoginAt != nil {
		d.LastLoginAt = u.LastLoginAt.Format(time.RFC3339)
	}
	d.FeishuOpenID = u.FeishuOpenID
	return d
}

// ---------- 登录 ----------

type loginReq struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(r) {
		writeErr(w, http.StatusForbidden, "来源不被允许")
		return
	}
	var req loginReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	ip, ua := clientIP(r), r.UserAgent()
	if email == "" || req.Password == "" {
		writeErr(w, http.StatusBadRequest, "邮箱和密码必填")
		return
	}
	if !s.limiter.allow(email) {
		writeErr(w, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试")
		return
	}

	u, err := s.store.UserByEmail(r.Context(), email)
	if err != nil && !errors.Is(err, ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, "内部错误")
		return
	}
	if u == nil {
		// 用户不存在也跑一次 bcrypt，避免用响应时间判断账号是否存在
		VerifyPassword(s.dummyHash, req.Password)
		s.store.LogLogin(r.Context(), email, nil, "fail", ip, ua)
		writeErr(w, http.StatusUnauthorized, "邮箱或密码不正确")
		return
	}
	if !VerifyPassword(u.PasswordHash, req.Password) {
		s.store.LogLogin(r.Context(), email, &u.ID, "fail", ip, ua)
		writeErr(w, http.StatusUnauthorized, "邮箱或密码不正确")
		return
	}
	if !u.IsActive() {
		s.store.LogLogin(r.Context(), email, &u.ID, "disabled", ip, ua)
		writeErr(w, http.StatusForbidden, "账号已停用")
		return
	}

	raw, hash, err := newSessionToken()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "内部错误")
		return
	}
	if err := s.store.CreateSession(r.Context(), u.ID, hash, ip, ua, time.Now().Add(s.cfg.SessionTTL)); err != nil {
		writeErr(w, http.StatusInternalServerError, "创建会话失败")
		return
	}
	s.setSessionCookie(w, raw)
	_ = s.store.TouchLogin(r.Context(), u.ID)
	s.store.LogLogin(r.Context(), email, &u.ID, "ok", ip, ua)

	writeJSON(w, http.StatusOK, map[string]any{
		"user": toDTO(u),
		"caps": u.Capabilities(),
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	u, hash, err := s.currentUser(r)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "内部错误")
		return
	}
	if hash != nil {
		_ = s.store.RevokeSession(r.Context(), hash)
	}
	if u != nil {
		s.store.LogLogin(r.Context(), u.Email, &u.ID, "logout", clientIP(r), r.UserAgent())
	}
	s.clearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u, _, err := s.currentUser(r)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "内部错误")
		return
	}
	if u == nil {
		writeErr(w, http.StatusUnauthorized, "未登录")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user": toDTO(u),
		"caps": u.Capabilities(),
	})
}

// ---------- 用户管理 ----------

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := make([]userDTO, 0, len(users))
	for _, u := range users {
		out = append(out, toDTO(u))
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

type createUserReq struct {
	Email    string `json:"email"`
	Name     string `json:"name"`
	Password string `json:"password"`
	Role     string `json:"role"`
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req createUserReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if !strings.Contains(email, "@") {
		writeErr(w, http.StatusBadRequest, "邮箱格式不正确")
		return
	}
	if req.Role != RoleAdmin && req.Role != RoleUser {
		req.Role = RoleUser
	}
	if err := CheckPasswordPolicy(email, req.Password); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	hash, err := HashPassword(req.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "内部错误")
		return
	}
	u, err := s.store.CreateUser(r.Context(), email, strings.TrimSpace(req.Name), hash, req.Role)
	if errors.Is(err, ErrEmailExists) {
		writeErr(w, http.StatusConflict, "邮箱已存在")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "创建失败")
		return
	}
	writeJSON(w, http.StatusCreated, toDTO(u))
}

type updateUserReq struct {
	Name         string  `json:"name"`
	Role         string  `json:"role"`
	Status       string  `json:"status"`
	FeishuOpenID *string `json:"feishu_open_id,omitempty"` // 传了才改：空串=解绑，ou_ 开头=绑定
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req updateUserReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	cur, err := s.store.UserByID(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if req.Role != RoleAdmin && req.Role != RoleUser {
		req.Role = cur.PlatformRole
	}
	if req.Status != StatusActive && req.Status != StatusDisabled {
		req.Status = cur.Status
	}
	me := userFrom(r.Context())
	if me != nil && me.ID == id && req.Status == StatusDisabled {
		writeErr(w, http.StatusBadRequest, "不能停用自己")
		return
	}
	if me != nil && me.ID == id && req.Role != RoleAdmin {
		writeErr(w, http.StatusBadRequest, "不能把自己降级，请让另一个管理员操作")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = cur.Name
	}
	if err := s.store.UpdateUser(r.Context(), id, name, req.Role, req.Status); err != nil {
		writeErr(w, http.StatusInternalServerError, "更新失败")
		return
	}
	if req.FeishuOpenID != nil {
		v := strings.TrimSpace(*req.FeishuOpenID)
		if v != "" && !strings.HasPrefix(v, "ou_") {
			writeErr(w, http.StatusBadRequest, "feishu_open_id 必须是 ou_ 开头的飞书 open_id，留空表示解绑")
			return
		}
		if err := s.store.LinkFeishu(r.Context(), id, v); errors.Is(err, ErrFeishuLinked) {
			writeErr(w, http.StatusConflict, "该飞书账号已绑定其他用户")
			return
		} else if err != nil {
			writeErr(w, http.StatusInternalServerError, "更新失败")
			return
		}
	}
	u, err := s.store.UserByID(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "更新后查询失败")
		return
	}
	writeJSON(w, http.StatusOK, toDTO(u))
}

type setPasswordReq struct {
	Password string `json:"password"`
}

func (s *Server) handleSetPassword(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req setPasswordReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	u, err := s.store.UserByID(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if err := CheckPasswordPolicy(u.Email, req.Password); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	hash, err := HashPassword(req.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "内部错误")
		return
	}
	if err := s.store.SetPassword(r.Context(), id, hash); err != nil {
		writeErr(w, http.StatusInternalServerError, "重置失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---------- OIDC 客户端 ----------

type clientDTO struct {
	ClientID     string   `json:"client_id"`
	Name         string   `json:"name"`
	Public       bool     `json:"public"`
	RedirectURIs []string `json:"redirect_uris"`
	Scopes       []string `json:"scopes"`
}

func (s *Server) handleListClients(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListClients(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := make([]clientDTO, 0, len(list))
	for _, c := range list {
		out = append(out, clientDTO{
			ClientID: c.ClientID, Name: c.Name, Public: c.IsPublic(),
			RedirectURIs: c.RedirectURIs, Scopes: c.Scopes,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"clients": out})
}

type createClientReq struct {
	ClientID     string   `json:"client_id"`
	Name         string   `json:"name"`
	Public       bool     `json:"public"`
	RedirectURIs []string `json:"redirect_uris"`
	Scopes       []string `json:"scopes"`
}

func (s *Server) handleCreateClient(w http.ResponseWriter, r *http.Request) {
	var req createClientReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	req.ClientID = strings.TrimSpace(req.ClientID)
	// 机器客户端（scope 里有 machine）不参与授权码流程，天然没有回调地址。
	// 强制它填 redirect_uri 只会逼人随手写个假的，改天真被用来跳转反而更危险。
	machine := false
	for _, sc := range req.Scopes {
		if sc == scopeMachine {
			machine = true
		}
	}
	if req.ClientID == "" {
		writeErr(w, http.StatusBadRequest, "client_id 必填")
		return
	}
	if !machine && len(req.RedirectURIs) == 0 {
		writeErr(w, http.StatusBadRequest, "非机器客户端必须填 redirect_uris")
		return
	}
	for _, u := range req.RedirectURIs {
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			writeErr(w, http.StatusBadRequest, "redirect_uri 必须是绝对 URL")
			return
		}
	}
	if len(req.Scopes) == 0 {
		req.Scopes = []string{"openid", "profile", "email"}
	}

	c := &Client{ClientID: req.ClientID, Name: req.Name, RedirectURIs: req.RedirectURIs, Scopes: req.Scopes}
	secret := ""
	if !req.Public {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			writeErr(w, http.StatusInternalServerError, "内部错误")
			return
		}
		secret = base64.RawURLEncoding.EncodeToString(b)
		hash, err := HashPassword(secret)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "内部错误")
			return
		}
		c.SecretHash = hash
	}
	if err := s.store.CreateClient(r.Context(), c); err != nil {
		writeErr(w, http.StatusConflict, "client_id 已存在或写入失败")
		return
	}
	resp := map[string]any{"client_id": c.ClientID, "name": c.Name, "public": c.IsPublic()}
	if secret != "" {
		// secret 只在这里返回一次，库里只存 bcrypt
		resp["client_secret"] = secret
	}
	writeJSON(w, http.StatusCreated, resp)
}

type updateClientReq struct {
	Name         string   `json:"name"`
	RedirectURIs []string `json:"redirect_uris"`
	Scopes       []string `json:"scopes"`
}

func (s *Server) handleUpdateClient(w http.ResponseWriter, r *http.Request) {
	clientID := r.PathValue("client_id")
	var req updateClientReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	cur, err := s.store.ClientByID(r.Context(), clientID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "客户端不存在")
		return
	}
	if req.Name == "" {
		req.Name = cur.Name
	}
	if len(req.RedirectURIs) == 0 {
		req.RedirectURIs = cur.RedirectURIs
	}
	if len(req.Scopes) == 0 {
		req.Scopes = cur.Scopes
	}
	for _, u := range req.RedirectURIs {
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			writeErr(w, http.StatusBadRequest, "redirect_uri 必须是绝对 URL")
			return
		}
	}
	if err := s.store.UpdateClient(r.Context(), clientID, req.Name, req.RedirectURIs, req.Scopes); err != nil {
		writeErr(w, http.StatusInternalServerError, "更新失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"client_id": clientID, "ok": true})
}

func (s *Server) handleDeleteClient(w http.ResponseWriter, r *http.Request) {
	clientID := r.PathValue("client_id")
	if err := s.store.DeleteClient(r.Context(), clientID); err != nil {
		if errors.Is(err, ErrClientMissing) {
			writeErr(w, http.StatusNotFound, "客户端不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, "删除失败")
		return
	}
	w.WriteHeader(http.StatusOK)
}
