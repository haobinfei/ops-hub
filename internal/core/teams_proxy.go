package core

// 团队成员管理的代理：core 转发到 authd。
//
// 为什么走代理而不是 core 直接操作 groups 表：团队/成员是 authd 的职责
// （authd 已经用它产 OIDC 的 groups claim），core 只做「业务组的资源作用域」。
// 保持一层真相源，避免两个服务各写一套成员逻辑最后漂移。
// 前端只访问 core，core 带着浏览器的会话 cookie 转发到 authd。

import (
	"io"
	"net/http"
)

// proxyToAuth 把请求原样转发到 authd 的同名路径。
func (s *Server) proxyToAuth(w http.ResponseWriter, r *http.Request) {
	cookie, _ := r.Cookie("opshub_sid")

	// core 对外叫 /teams，authd 内部叫 /groups —— 映射过去
	target := s.cfg.AuthURL + "/api/v1/groups" + r.URL.Path[len("/api/v1/teams"):]
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "转发失败")
		return
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if ctype := r.Header.Get("Content-Type"); ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "认证服务不可用")
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

// handleListTeams 列团队（含成员）。
func (s *Server) handleListTeams(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("iam:manage") {
			writeErr(w, http.StatusForbidden, "缺少能力 iam:manage")
			return
		}
		s.proxyToAuth(w, r)
	})(w, r)
}

// handleFindUsers 搜用户（email/name），给团队页「加成员」下拉用。
func (s *Server) handleFindUsers(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("iam:manage") {
			writeErr(w, http.StatusForbidden, "缺少能力 iam:manage")
			return
		}
		// /api/v1/users/search 直接对应 authd 同名路径，透传即可
		target := s.cfg.AuthURL + "/api/v1/users/search"
		if q := r.URL.RawQuery; q != "" {
			target += "?" + q
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "转发失败")
			return
		}
		if cookie, _ := r.Cookie("opshub_sid"); cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "认证服务不可用")
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
	})(w, r)
}

// handleAddTeamMember 加成员/设角色。
func (s *Server) handleAddTeamMember(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("iam:manage") {
			writeErr(w, http.StatusForbidden, "缺少能力 iam:manage")
			return
		}
		s.proxyToAuth(w, r)
	})(w, r)
}

// handleRemoveTeamMember 移除成员。
func (s *Server) handleRemoveTeamMember(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("iam:manage") {
			writeErr(w, http.StatusForbidden, "缺少能力 iam:manage")
			return
		}
		s.proxyToAuth(w, r)
	})(w, r)
}
