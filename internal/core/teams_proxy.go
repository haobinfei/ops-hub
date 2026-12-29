package core

// 团队成员管理的代理：core 转发到 authd。
//
// 为什么走代理而不是 core 直接操作 groups 表：团队/成员是 authd 的职责
// （authd 已经用它产 OIDC 的 groups claim），core 只做「团队的资源作用域」。
// 保持一层真相源，避免两个服务各写一套成员逻辑最后漂移。
// 前端只访问 core，core 带着浏览器的会话 cookie 转发到 authd。

import (
	"bytes"
	"io"
	"net/http"
)

// proxyToAuth 把请求转发到 authd。corePath/authPath 用于路径映射：
// core 对外路径 → authd 内部路径。传相同值即「透传」。
func (s *Server) proxyToAuth(w http.ResponseWriter, r *http.Request, corePath, authPath string) {
	cookie, _ := r.Cookie("opshub_sid")

	target := s.cfg.AuthURL + authPath + r.URL.Path[len(corePath):]
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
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

// forwardToAuth 把一个已构造好的 JSON 请求体发到 authd，返回上游状态码与响应体，
// 交给调用方决定怎么回写。给「core 要看上游结果才能做事」的场景用：
// 建团队成功（201）后 core 要写自己的审计（core_audit），不能纯透传。
// 纯透传场景用上面的 proxyToAuth。
func (s *Server) forwardToAuth(w http.ResponseWriter, r *http.Request, method, authPath string, body []byte) (int, []byte, bool) {
	req, err := http.NewRequestWithContext(r.Context(), method, s.cfg.AuthURL+authPath, bytes.NewReader(body))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "转发失败")
		return 0, nil, false
	}
	if cookie, _ := r.Cookie("opshub_sid"); cookie != nil {
		req.AddCookie(cookie)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "认证服务不可用")
		return 0, nil, false
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, respBody, true
}

// handleListTeams 列团队（含成员）。
func (s *Server) handleListTeams(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("iam:manage") {
			writeErr(w, http.StatusForbidden, "缺少能力 iam:manage")
			return
		}
		s.proxyToAuth(w, r, "/api/v1/teams", "/api/v1/groups")
	})(w, r)
}

// handleProxyUsers 把 /api/v1/users 开头的请求透传到 authd（同名路径）。
// 覆盖列表、创建、更新、重置密码 —— 用户管理是 authd 的职责，core 只透传。
func (s *Server) handleProxyUsers(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("iam:manage") {
			writeErr(w, http.StatusForbidden, "缺少能力 iam:manage")
			return
		}
		s.proxyToAuth(w, r, "/api/v1/users", "/api/v1/users")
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
		s.proxyToAuth(w, r, "/api/v1/teams", "/api/v1/groups")
	})(w, r)
}

// handleRemoveTeamMember 移除成员。
func (s *Server) handleRemoveTeamMember(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("iam:manage") {
			writeErr(w, http.StatusForbidden, "缺少能力 iam:manage")
			return
		}
		s.proxyToAuth(w, r, "/api/v1/teams", "/api/v1/groups")
	})(w, r)
}
