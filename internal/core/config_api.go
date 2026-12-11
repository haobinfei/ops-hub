package core

// 配置管理页的 HTTP 接口（PRD 05 #17 / M6）—— 把「只能写 SQL」的三块配置搬上页面。
//
// 三块配置各有归属，读写落在各自的包：
//
//	fault_branches  → faulttree.Resolver（条件判据 ParseBranch 在那边）
//	rca_playbook    → rca.Service（消费方，componentKeywords 在那边）
//	维度回退链      → incident 包的只读常量（是合并算法的一部分，不做可配）
//
// 这一层只做三件事：判权、把领域错误翻成 HTTP 状态码、组装响应。
// 校验逻辑一律不下沉到这里 —— 两处实现必然漂移。

import (
	"net/http"

	"github.com/haobinfei/ops-hub/internal/core/faulttree"
	"github.com/haobinfei/ops-hub/internal/core/incident"
	"github.com/haobinfei/ops-hub/internal/rca"
)

// 配置页使用与故障树页**同一个**能力（requireManage，见 faulttree_routes.go）。
// ⚠️ 不能另起一个 requireConfigManage：两套判权会在某天一边放行一边拒绝，
// 表现为"同一页有的按钮能用、有的 403"，而两个函数单看都对。

// ---------- 分支（US-601） ----------

// handleListBranches GET /api/v1/config/branches
func (s *Server) handleListBranches(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		branches, err := s.faultTree.ListBranches(r.Context())
		if err != nil {
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询失败")
			return
		}
		// classes 一并下发：分支页要用它填「所属类别」下拉，也让页面能显示中文名。
		// 单独再请求一次 /fault-tree 也行，但那样两次请求之间配置可能已经变了，
		// 页面上会出现"下拉里有这个类别、分支列里却没有"。
		writeJSON(w, http.StatusOK, map[string]any{
			"branches": branches,
			"classes":  s.configClasses(r),
		})
	})(w, r)
}

// configClasses 取类别清单（id + 中文名 + 层），给配置页的下拉用。
func (s *Server) configClasses(r *http.Request) []map[string]any {
	snap, err := s.faultTree.Snapshot(r.Context())
	if err != nil {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(snap.Classes))
	for _, c := range snap.Classes {
		out = append(out, map[string]any{"id": c.ID, "name": c.Name, "layer": c.Layer})
	}
	return out
}

// handleSaveBranch PUT /api/v1/config/branches/{id}
func (s *Server) handleSaveBranch(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var b faulttree.Branch
		if err := readJSON(r, &b); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		b.ID = r.PathValue("id")
		if err := s.faultTree.UpsertBranch(r.Context(), b); err != nil {
			// 校验失败是**用户输入问题**（400），不是服务端错误。
			// 报 500 会让人去翻日志，而原因就写在 err 里。
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// handleDeleteBranch DELETE /api/v1/config/branches/{id}
func (s *Server) handleDeleteBranch(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		n, err := s.faultTree.DeleteBranch(r.Context(), r.PathValue("id"))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if n == 0 {
			// 与手册删除一致：没删到东西必须说清楚，不能回 ok:true。
			writeErr(w, http.StatusNotFound, "没有这个 id 的分支")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// ---------- 排查手册（US-602） ----------

// handleListPlaybooks GET /api/v1/config/playbooks
func (s *Server) handleListPlaybooks(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		list, err := s.rca.ListPlaybooks(r.Context())
		if err != nil {
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"playbooks": list,
			// components 是「依赖补齐」支持的组件 key，由 rca 包从
			// componentKeywords 直接导出 —— 页面不能自己写一份清单，
			// 否则后端加了新组件、页面还说"只支持 redis/postgres"。
			"components": rca.SupportedComponents(),
		})
	})(w, r)
}

// handleSavePlaybook PUT /api/v1/config/playbooks
func (s *Server) handleSavePlaybook(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var p rca.PlaybookRow
		if err := readJSON(r, &p); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if err := s.rca.UpsertPlaybook(r.Context(), p, id.Email); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// handleDeletePlaybook DELETE /api/v1/config/playbooks/{name}
func (s *Server) handleDeletePlaybook(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		n, err := s.rca.DeletePlaybook(r.Context(), r.PathValue("name"))
		if err != nil {
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "删除失败")
			return
		}
		if n == 0 {
			// 没删到东西必须说清楚，不能回 ok:true ——
			// 页面会显示"已删除"但列表刷新后它还在，看起来像权限问题。
			writeErr(w, http.StatusNotFound, "没有这个名字的手册")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// ---------- 维度回退链（US-603，只读） ----------

// handleListDimensions GET /api/v1/config/dimensions
//
// 只读：链条是合并算法的一部分（见 incident.DimensionChain 的注释）。
// 下发它而不是让前端写死，理由与 alert_policy 的窗口文案一样 ——
// 页面上写死的顺序在后端改动后不会跟着变，而它会继续以权威的口吻展示。
func (s *Server) handleListDimensions(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		writeJSON(w, http.StatusOK, map[string]any{
			"chain":   incident.DimensionChain(),
			"weakest": incident.WeakestDimension(),
			// notes 跟着链条一起从 incident 包取：接口层自己写一份 map 的话，
			// 那些 key 就是链条的第二份抄写（见 incident.DimensionNote 的注释）。
			"notes":         incident.DimensionNotes(),
			"editable":      false,
			"editable_note": "改回退链等于改合并语义，请走 PR（与冷却期/重启分档阈值同一口径）",
		})
	})(w, r)
}
