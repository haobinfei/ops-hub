package core

// 配置管理页的 HTTP 接口 —— 排查手册与合并维度。
//
// 两块配置各有归属：
//
//	rca_playbook    → rca.Service（消费方，componentKeywords 在那边）
//	维度回退链      → incident 包的只读常量（是合并算法的一部分，不做可配）
//
// 这一层只做三件事：判权、把领域错误翻成 HTTP 状态码、组装响应。
// 校验逻辑一律不下沉到这里 —— 两处实现必然漂移。

import (
	"net/http"

	"github.com/haobinfei/ops-hub/internal/core/incident"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
	"github.com/haobinfei/ops-hub/internal/rca"
)

// 配置页写接口使用 requireManage（iam:manage）。
// ⚠️ 不能另起一个 requireConfigManage：两套判权会在某天一边放行一边拒绝，
// 表现为"同一页有的按钮能用、有的 403"，而两个函数单看都对。

// requireManage 包一层：未登录 401，无 iam:manage 403，并把身份交给回调。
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

// ---------- 根因调查运行期配置（断点续跑参数，ADR 0004 / issue #2） ----------
//
// 读：登录即可（页面要展示）；写：iam:manage（与排查手册同一口径）。
// rcad 与 rca-agent 都直接读 rca_runtime_config 表，不在接口层做推送。

// handleGetRuntimeConfig GET /api/v1/config/rca
func (s *Server) handleGetRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		cfg, err := s.rca.RuntimeConfig(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Errorf("查询根因调查运行期配置失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"config":   cfg,
			"defaults": rca.DefaultRuntimeConfig(),
			// 校验区间由后端下发，页面不抄一份（两处漂移时页面会显示错误的输入提示）
			"bounds": map[string]any{
				"orphan_after_seconds":  []int{rca.MinOrphanAfterSeconds, rca.MaxOrphanAfterSeconds},
				"max_attempts":          []int{rca.MinMaxAttempts, rca.MaxMaxAttempts},
				"resume_window_minutes": []int{rca.MinResumeWindowMinutes, rca.MaxResumeWindowMinutes},
				"checkpoint_ttl_hours":  []int{rca.MinCheckpointTTLHours, rca.MaxCheckpointTTLHours},
			},
			"effective_note": "保存后 rcad 下一轮 tick（≤30 秒）生效；rca-agent 按 checkpoint 保留时长在下一次清理周期回收过期 checkpoint。",
		})
	})(w, r)
}

// handleSaveRuntimeConfig PUT /api/v1/config/rca
func (s *Server) handleSaveRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var in rca.RuntimeConfig
		if err := readJSON(r, &in); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		// 校验在领域层（rca.RuntimeConfig.Validate）只有一份实现；这里先判一次，
		// 把「参数不合法」翻成 400，而不是和数据库错误一起变成 500。
		if err := in.Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		before, _ := s.rca.RuntimeConfig(r.Context())
		if err := s.rca.SaveRuntimeConfig(r.Context(), in, id.Email); err != nil {
			logx.Ctx(r.Context()).Errorf("保存根因调查运行期配置失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "config.rca.update", "config", "rca",
			map[string]any{
				"before": map[string]any{
					"orphan_after_seconds":  before.OrphanAfterSeconds,
					"max_attempts":          before.MaxAttempts,
					"resume_window_minutes": before.ResumeWindowMinutes,
					"checkpoint_ttl_hours":  before.CheckpointTTLHours,
				},
				"after": map[string]any{
					"orphan_after_seconds":  in.OrphanAfterSeconds,
					"max_attempts":          in.MaxAttempts,
					"resume_window_minutes": in.ResumeWindowMinutes,
					"checkpoint_ttl_hours":  in.CheckpointTTLHours,
				},
			})
		cfg, err := s.rca.RuntimeConfig(r.Context())
		if err != nil {
			cfg = in
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cfg})
	})(w, r)
}
