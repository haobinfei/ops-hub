package core

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// handleMe 给前端用：一次拿到身份、全局能力、按团队细分的能力。
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		writeJSON(w, http.StatusOK, map[string]any{
			"user":   map[string]string{"id": id.ID, "email": id.Email, "name": id.Name, "role": id.Role},
			"caps":   id.Caps,
			"scopes": id.Scopes,
		})
	})(w, r)
}

// handleAccess 是权限管理页的数据源：角色定义 + 团队 + 绑定，一次取全。
func (s *Server) handleAccess(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IAMManage) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IAMManage)
			return
		}
		groups, err := s.groups.ListTeams(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询团队失败")
			return
		}
		bindings, err := s.groups.ListBindings(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询绑定失败")
			return
		}
		clusters, wildcardNS := s.scopeOptions(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"roles":    s.authz.Roles.All(),
			"groups":   groups,
			"bindings": bindings,
			"scope_options": map[string]any{
				"clusters":            clusters,
				"wildcard_namespaces": wildcardNS,
			},
		})
	})(w, r)
}

type teamReq struct {
	Name        string `json:"name"` // 团队名，也是归属值（serving/platform）
	Description string `json:"description"`
}

func (s *Server) handleCreateTeam(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IAMManage) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IAMManage)
			return
		}
		var req teamReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if req.Name == "" || !validID(req.Name) {
			writeErr(w, http.StatusBadRequest, "团队名只能用字母数字和 - _")
			return
		}
		// 建团队的写入口统一在 authd（groups 表是 OIDC groups claim 的唯一身份源，
		// core 不直写）：core 只做能力检查，写入转发 authd 的 POST /api/v1/groups。
		// 校验与重名语义在 authd 侧也有一份，两边同口径。
		payload, _ := json.Marshal(map[string]string{
			"name": req.Name, "description": req.Description,
		})
		code, body, ok := s.forwardToAuth(w, r, http.MethodPost, "/api/v1/groups", payload)
		if !ok {
			return
		}
		// authd 无审计设施，team.create 的审计留在 core：转发成功（201）才记，
		// 409/4xx 原样透传给前端（团队页 409 内联展示依赖 error 消息原文）。
		if code == http.StatusCreated {
			_ = s.audit.Record(r.Context(), id.Email, id.ID, "team.create", "team", req.Name,
				map[string]any{"description": req.Description})
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(code)
		_, _ = w.Write(body)
	})(w, r)
}

type nsReq struct {
	Cluster   string `json:"cluster"` // 集群名；'*' 表示所有集群
	Namespace string `json:"namespace"`
}

// validScopePart 资源作用域两段（集群名 / namespace）的轻校验：
// 非空、无空白、不含路径分隔符（会进 URL 路径）。
func validScopePart(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	if strings.ContainsAny(s, " \t\r\n/") {
		return false
	}
	return true
}

func (s *Server) handleAttachNamespace(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IAMManage) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IAMManage)
			return
		}
		var req nsReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		req.Cluster = strings.TrimSpace(req.Cluster)
		req.Namespace = strings.TrimSpace(req.Namespace)
		if !validScopePart(req.Cluster) || !validScopePart(req.Namespace) {
			writeErr(w, http.StatusBadRequest, "cluster 和 namespace 必填，且不能含空白或 /")
			return
		}
		gid := r.PathValue("id")
		if err := s.groups.AttachNamespace(r.Context(), gid, req.Cluster, req.Namespace); err != nil {
			writeErr(w, http.StatusInternalServerError, "挂载失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "team.attach_ns", "team", gid,
			map[string]any{"cluster": req.Cluster, "namespace": req.Namespace})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}

func (s *Server) handleDetachNamespace(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IAMManage) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IAMManage)
			return
		}
		cluster := r.PathValue("cluster")
		ns := r.PathValue("ns")
		if !validScopePart(cluster) || !validScopePart(ns) {
			writeErr(w, http.StatusBadRequest, "cluster 和 namespace 非法")
			return
		}
		if err := s.groups.DetachNamespace(r.Context(), cluster, ns); err != nil {
			writeErr(w, http.StatusInternalServerError, "解除失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "team.detach_ns", "team",
			r.PathValue("id"), map[string]any{"cluster": cluster, "namespace": ns})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}

type bindingReq struct {
	SubjectType string `json:"subject_type"`
	SubjectID   string `json:"subject_id"`
	Role        string `json:"role"`
	ScopeType   string `json:"scope_type"`
	ScopeID     string `json:"scope_id"`
}

func (s *Server) handleAddBinding(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IAMManage) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IAMManage)
			return
		}
		var req bindingReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if req.SubjectType != "user" && req.SubjectType != "group" {
			writeErr(w, http.StatusBadRequest, "subject_type 只能是 user 或 group")
			return
		}
		if _, ok := s.authz.Roles.Get(req.Role); !ok {
			writeErr(w, http.StatusBadRequest, "角色不存在: "+req.Role)
			return
		}
		if req.ScopeType != "global" && req.ScopeType != "team" {
			writeErr(w, http.StatusBadRequest, "scope_type 只能是 global 或 team_name")
			return
		}
		if req.ScopeType == "team" && req.ScopeID == "" {
			writeErr(w, http.StatusBadRequest, "团队范围必须给 scope_id")
			return
		}
		if req.ScopeType == "global" {
			req.ScopeID = ""
		}
		// 团队范围统一存**团队名**：matchScope 拿 sc.ID 跟 TeamOfNamespace 返回的
		// team_name 直接比，存 uuid 会永远匹配不上 —— 而且绑定照样建成功，
		// 表现为「授权了但一点效果没有」，极难排查（实测踩过）。
		// 这里同时接受 uuid，转成名字再存。
		if req.ScopeType == "team" {
			teams, err := s.groups.ListTeams(r.Context())
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "读取团队失败")
				return
			}
			name := ""
			for _, g := range teams {
				if g.Name == req.ScopeID || g.ID == req.ScopeID {
					name = g.Name
					break
				}
			}
			if name == "" {
				writeErr(w, http.StatusBadRequest, "团队不存在: "+req.ScopeID)
				return
			}
			req.ScopeID = name
		}
		bindingID, err := s.groups.AddBinding(r.Context(), authz.Binding{
			SubjectType: req.SubjectType, SubjectID: req.SubjectID, Role: req.Role,
			ScopeType: req.ScopeType, ScopeID: req.ScopeID, GrantedBy: id.Email,
		})
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "授权失败")
			return
		}
		// object_id 与撤销保持同一口径：都用绑定 id，两条记录才能对上
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "rbac.grant", "role_binding",
			bindingID, map[string]any{
				"subject_type": req.SubjectType, "subject_id": req.SubjectID,
				"role": req.Role, "scope_type": req.ScopeType, "scope_id": req.ScopeID,
			})
		writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "id": bindingID})
	})(w, r)
}

func (s *Server) handleDeleteBinding(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IAMManage) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IAMManage)
			return
		}
		bid := r.PathValue("id")
		if bid == "" {
			writeErr(w, http.StatusBadRequest, "id 非法")
			return
		}
		// 先读出来，撤销之后这条记录就不存在了，审计要留得住
		old, err := s.groups.BindingByID(r.Context(), bid)
		if errors.Is(err, authz.ErrNoBinding) {
			writeErr(w, http.StatusNotFound, "绑定不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询绑定失败")
			return
		}

		if err := s.groups.DeleteBinding(r.Context(), bid); err != nil {
			if errors.Is(err, authz.ErrNoBinding) {
				writeErr(w, http.StatusNotFound, "绑定不存在")
				return
			}
			logx.Ctx(r.Context()).Error("删除绑定失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "删除失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "rbac.revoke", "role_binding",
			r.PathValue("id"), map[string]any{
				"subject_type": old.SubjectType, "subject_id": old.SubjectID,
				"role": old.Role, "scope_type": old.ScopeType, "scope_id": old.ScopeID,
			})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}

func validID(s string) bool {
	if len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
