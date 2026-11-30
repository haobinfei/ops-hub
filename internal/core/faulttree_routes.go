package core

import (
	"net/http"
)

// requireIAMManage 包一层：未登录 401，无 iam:manage 403。
func (s *Server) requireIAMManage(next http.HandlerFunc) http.HandlerFunc {
	return s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("iam:manage") {
			writeErr(w, http.StatusForbidden, "缺少能力 iam:manage")
			return
		}
		next(w, r)
	})
}

// handleFaultTree 返回故障树配置（分类 + 边 + 规则映射）。读只要求登录。
func (s *Server) handleFaultTree(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		s.faultTree.HandleSnapshot(w, r)
	})(w, r)
}
