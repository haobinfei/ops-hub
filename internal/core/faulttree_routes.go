package core

import (
	"net/http"
)

// requireManage 包一层：未登录 401，无 iam:manage 403，并把身份交给回调。
//
// 与 requireIAMManage 是同一个能力判定的两种回调形态：配置页要写 updated_by，
// 拿不到身份的版本没法做。两者共用下面这一处判定 —— 各写一遍的话，
// 某天一边加了新条件（比如要求二次认证）另一边没加，就会出现
// "同一页有的按钮能用、有的 403"这种最难查的错。
func (s *Server) requireManage(next func(http.ResponseWriter, *http.Request, *Identity)) http.HandlerFunc {
	return s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("iam:manage") {
			writeErr(w, http.StatusForbidden, "缺少能力 iam:manage")
			return
		}
		next(w, r, id)
	})
}

// requireIAMManage 是 requireManage 的无身份版本（既有调用点用不到身份）。
func (s *Server) requireIAMManage(next http.HandlerFunc) http.HandlerFunc {
	return s.requireManage(func(w http.ResponseWriter, r *http.Request, _ *Identity) {
		next(w, r)
	})
}

// handleFaultTree 返回故障树配置（分类 + 边 + 规则映射）。读只要求登录。
func (s *Server) handleFaultTree(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		s.faultTree.HandleSnapshot(w, r)
	})(w, r)
}
