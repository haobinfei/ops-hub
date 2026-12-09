package core

// 基础设施域（Terraform 多云管理）的 HTTP 接口。
//
// 边界：这里只做「登记工作区、发起运行、看结果」。
//   - 不执行 terraform（在 tfrun 里，见 internal/iac/exec）；
//   - 不存 HCL（在 GitLab）；
//   - 不改云上资源（除了发起一次 apply，而那也必须引用一份已存在的 plan）。
//
// 一个刻意的限制：apply 只能对「某一条计划」发起，没有「直接 apply 当前目录」的接口。
// 只要允许后者，plan 与 apply 之间就可以插进任何改动，前面所有约束都成了摆设。

import (
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/iac"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// ---------- 云账号 ----------

func (s *Server) handleIACAccounts(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IACRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACRead)
			return
		}
		switch r.Method {
		case http.MethodGet:
			accounts, err := s.iac.Accounts(r.Context())
			if err != nil {
				logx.Ctx(r.Context()).Error("查询云账号失败", "err", err)
				writeErr(w, http.StatusInternalServerError, "查询失败")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"accounts": accounts})
		case http.MethodPost:
			if !id.Can(authz.IACManage) {
				writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACManage)
				return
			}
			var req struct {
				Provider      string `json:"provider"`
				Name          string `json:"name"`
				AccountID     string `json:"account_id"`
				DefaultRegion string `json:"default_region"`
				CredMode      string `json:"cred_mode"`
				RoleARN       string `json:"role_arn"`
				SecretRef     string `json:"secret_ref"`
				MaxParallel   int    `json:"max_parallel"`
			}
			if err := readJSON(r, &req); err != nil {
				writeErr(w, http.StatusBadRequest, "请求格式错误")
				return
			}
			a := iac.Account{
				Provider: req.Provider, Name: req.Name, AccountID: req.AccountID,
				DefaultRegion: req.DefaultRegion, CredMode: req.CredMode,
				RoleARN: req.RoleARN, SecretRef: req.SecretRef,
				MaxParallel: req.MaxParallel, CreatedBy: id.DisplayName(),
			}
			if a.CredMode == "" {
				a.CredMode = "oidc"
			}
			if a.MaxParallel == 0 {
				a.MaxParallel = 2
			}
			if err := iac.ValidateAccount(a); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if err := s.iac.CreateAccount(r.Context(), &a); err != nil {
				if isUniqueViolation(err) {
					writeErr(w, http.StatusConflict, "账号名已存在")
					return
				}
				logx.Ctx(r.Context()).Error("创建云账号失败", "err", err)
				writeErr(w, http.StatusInternalServerError, "创建失败")
				return
			}
			s.audit.Record(r.Context(), id.DisplayName(), id.ID, "iac.account.create", "iac_account", a.ID,
				map[string]any{"name": a.Name, "provider": a.Provider})
			writeJSON(w, http.StatusOK, map[string]any{"account": a})
		default:
			writeErr(w, http.StatusMethodNotAllowed, "不支持的方法")
		}
	})(w, r)
}

// ---------- 工作区 ----------

func (s *Server) handleIACWorkspaces(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		global, teams, err := s.iacScope(r, id)
		if err != nil {
			logx.Ctx(r.Context()).Error("解析可见团队失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		switch r.Method {
		case http.MethodGet:
			if !global && len(teams) == 0 {
				writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACRead)
				return
			}
			list, err := s.iac.Workspaces(r.Context(), teams, global)
			if err != nil {
				logx.Ctx(r.Context()).Error("查询工作区失败", "err", err)
				writeErr(w, http.StatusInternalServerError, "查询失败")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"workspaces": list, "teams": teams, "global": global})
		case http.MethodPost:
			if !id.Can(authz.IACManage) {
				writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACManage)
				return
			}
			var req struct {
				Name         string            `json:"name"`
				RepoURL      string            `json:"repo_url"`
				Path         string            `json:"path"`
				DefaultRef   string            `json:"default_ref"`
				AccountID    string            `json:"account_id"`
				Env          string            `json:"env"`
				TFVersion    string            `json:"tf_version"`
				Vars         map[string]string `json:"vars"`
				SecretRefs   map[string]string `json:"secret_refs"`
				AutoPlan     string            `json:"auto_plan"`
				AllowDestroy bool              `json:"allow_destroy"`
				OwnerTeam    string            `json:"owner_team"`
			}
			if err := readJSON(r, &req); err != nil {
				writeErr(w, http.StatusBadRequest, "请求格式错误")
				return
			}
			acct, err := s.iac.Account(r.Context(), req.AccountID)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "云账号不存在")
				return
			}
			ws := iac.Workspace{
				Name: req.Name, RepoURL: req.RepoURL, Path: req.Path,
				DefaultRef: req.DefaultRef, AccountID: req.AccountID, Env: req.Env,
				TFVersion: req.TFVersion, Vars: req.Vars, SecretRefs: req.SecretRefs,
				AutoPlan: req.AutoPlan, AllowDestroy: req.AllowDestroy,
				OwnerTeam: req.OwnerTeam, CreatedBy: id.DisplayName(),
			}
			if ws.DefaultRef == "" {
				ws.DefaultRef = "main"
			}
			if ws.Env == "" {
				ws.Env = "dev"
			}
			if ws.TFVersion == "" {
				ws.TFVersion = "1.10"
			}
			if err := iac.ValidateWorkspace(ws); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			// backend_key 由 provider/env/name 推导，创建后不可改：
			// 改名等于换 state 文件，下一次 plan 会把所有资源当新资源重建。
			ws.BackendKey = iac.BackendKey(acct.Provider, ws.Env, ws.Name)
			if err := s.iac.CreateWorkspace(r.Context(), &ws); err != nil {
				if isUniqueViolation(err) {
					writeErr(w, http.StatusConflict, "工作区名已存在")
					return
				}
				logx.Ctx(r.Context()).Error("创建工作区失败", "err", err)
				writeErr(w, http.StatusInternalServerError, "创建失败")
				return
			}
			s.audit.Record(r.Context(), id.DisplayName(), id.ID, "iac.workspace.create", "iac_workspace", ws.ID,
				map[string]any{"name": ws.Name, "env": ws.Env, "backend_key": ws.BackendKey})
			writeJSON(w, http.StatusOK, map[string]any{"workspace": ws})
		default:
			writeErr(w, http.StatusMethodNotAllowed, "不支持的方法")
		}
	})(w, r)
}

func (s *Server) handleIACPatchWorkspace(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IACManage) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACManage)
			return
		}
		var req struct {
			AutoPlan     *string            `json:"auto_plan"`
			AllowDestroy *bool              `json:"allow_destroy"`
			OwnerTeam    *string            `json:"owner_team"`
			Enabled      *bool              `json:"enabled"`
			Vars         *map[string]string `json:"vars"`
			SecretRefs   *map[string]string `json:"secret_refs"`
		}
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		wsID := r.PathValue("id")
		// 用校验器兜一遍「只改了部分字段」的情况：拿现有记录合并后再验。
		cur, err := s.iac.Workspace(r.Context(), wsID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "工作区不存在")
			return
		}
		merged := cur
		if req.AutoPlan != nil {
			merged.AutoPlan = *req.AutoPlan
		}
		if req.AllowDestroy != nil {
			merged.AllowDestroy = *req.AllowDestroy
		}
		if req.OwnerTeam != nil {
			merged.OwnerTeam = *req.OwnerTeam
		}
		if req.Enabled != nil {
			merged.Enabled = *req.Enabled
		}
		if req.Vars != nil {
			merged.Vars = *req.Vars
		}
		if req.SecretRefs != nil {
			merged.SecretRefs = *req.SecretRefs
		}
		if err := iac.ValidateWorkspace(merged); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		p := iac.WorkspacePatch{
			AutoPlan: req.AutoPlan, AllowDestroy: req.AllowDestroy, OwnerTeam: req.OwnerTeam,
			Enabled: req.Enabled, Vars: req.Vars, SecretRefs: req.SecretRefs,
		}
		if err := s.iac.UpdateWorkspace(r.Context(), wsID, p); err != nil {
			logx.Ctx(r.Context()).Error("更新工作区失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "更新失败")
			return
		}
		detail := map[string]any{}
		if req.AllowDestroy != nil {
			detail["allow_destroy"] = *req.AllowDestroy
		}
		if req.Enabled != nil {
			detail["enabled"] = *req.Enabled
		}
		if req.OwnerTeam != nil {
			detail["owner_team"] = *req.OwnerTeam
		}
		s.audit.Record(r.Context(), id.DisplayName(), id.ID, "iac.workspace.update", "iac_workspace", wsID, detail)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// ---------- 运行 ----------

func (s *Server) handleIACRuns(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		global, teams, err := s.iacScope(r, id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		switch r.Method {
		case http.MethodGet:
			if !global && len(teams) == 0 {
				writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACRead)
				return
			}
			runs, err := s.iac.Runs(r.Context(), r.URL.Query().Get("workspace_id"), teams, global, 100)
			if err != nil {
				logx.Ctx(r.Context()).Error("查询运行失败", "err", err)
				writeErr(w, http.StatusInternalServerError, "查询失败")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
		case http.MethodPost:
			s.createIACRun(w, r, id)
		default:
			writeErr(w, http.StatusMethodNotAllowed, "不支持的方法")
		}
	})(w, r)
}

func (s *Server) createIACRun(w http.ResponseWriter, r *http.Request, id *Identity) {
	var req struct {
		WorkspaceID string `json:"workspace_id"`
		Kind        string `json:"kind"`
		Ref         string `json:"ref"`
		PlanRunID   string `json:"plan_run_id"`
		Reason      string `json:"reason"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	// 权限按「这次要做什么」判，而不是按域判：
	// 能 plan 不等于能 apply，能 apply 不等于能 destroy。
	switch req.Kind {
	case iac.KindApply, iac.KindDestroy:
		if !id.Can(authz.IACApply) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACApply)
			return
		}
	default:
		if !id.Can(authz.IACPlan) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACPlan)
			return
		}
	}

	ws, err := s.iac.Workspace(r.Context(), req.WorkspaceID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "工作区不存在")
		return
	}
	ok, err := s.iacCanSee(r, id, ws)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "查询失败")
		return
	}
	if !ok {
		writeErr(w, http.StatusForbidden, "无权操作该工作区")
		return
	}

	var plan *iac.Run
	if req.PlanRunID != "" {
		p, err := s.iac.Run(r.Context(), req.PlanRunID)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "引用的计划不存在")
			return
		}
		plan = &p
	}
	if req.Kind == iac.KindApply && plan == nil {
		writeErr(w, http.StatusBadRequest, "apply 必须引用一份具体的计划")
		return
	}
	if err := iac.ValidateRun(req.Kind, ws, plan, time.Now()); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	run := iac.Run{
		WorkspaceID: ws.ID, Kind: req.Kind, Trigger: "manual", Ref: req.Ref,
		PlanRunID: req.PlanRunID, Reason: req.Reason,
		RequestedBy: id.DisplayName(), RequestedID: id.ID,
	}
	if err := s.iac.CreateRun(r.Context(), &run); err != nil {
		logx.Ctx(r.Context()).Error("创建运行失败", "err", err)
		writeErr(w, http.StatusInternalServerError, "创建失败")
		return
	}
	s.audit.Record(r.Context(), id.DisplayName(), id.ID, "iac.run.create", "iac_run", run.ID,
		map[string]any{"workspace": ws.Name, "kind": run.Kind, "ref": run.Ref, "plan_run": run.PlanRunID})

	saved, err := s.iac.Run(r.Context(), run.ID)
	if err != nil {
		saved = run
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": saved})
}

func (s *Server) handleIACRun(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		run, err := s.iac.Run(r.Context(), r.PathValue("id"))
		if err != nil {
			writeErr(w, http.StatusNotFound, "运行不存在")
			return
		}
		ws, err := s.iac.Workspace(r.Context(), run.WorkspaceID)
		if err == nil {
			if ok, _ := s.iacCanSee(r, id, ws); !ok {
				writeErr(w, http.StatusForbidden, "无权查看该运行")
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"run": run})
	})(w, r)
}

func (s *Server) handleIACRunLogs(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		run, err := s.iac.Run(r.Context(), r.PathValue("id"))
		if err != nil {
			writeErr(w, http.StatusNotFound, "运行不存在")
			return
		}
		ws, err := s.iac.Workspace(r.Context(), run.WorkspaceID)
		if err == nil {
			if ok, _ := s.iacCanSee(r, id, ws); !ok {
				writeErr(w, http.StatusForbidden, "无权查看该运行的日志")
				return
			}
		}
		if run.LogKey == "" {
			writeJSON(w, http.StatusOK, map[string]any{"lines": []string{}})
			return
		}
		if s.artifacts == nil {
			writeErr(w, http.StatusServiceUnavailable, "日志存储未配置")
			return
		}
		rc, err := s.artifacts.Get(r.Context(), run.LogKey)
		if err != nil {
			// 日志还没落盘（run 刚起）不是错误，前端会继续轮询
			writeJSON(w, http.StatusOK, map[string]any{"lines": []string{}})
			return
		}
		defer rc.Close()
		b, _ := io.ReadAll(io.LimitReader(rc, 4<<20))
		lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
		if len(lines) == 1 && lines[0] == "" {
			lines = []string{}
		}
		// 只回最后 3000 行：terraform 的完整日志没人从第一行读，
		// 而一次性把几 MB 推给浏览器会把页面卡死。
		truncated := false
		if len(lines) > 3000 {
			lines = lines[len(lines)-3000:]
			truncated = true
		}
		writeJSON(w, http.StatusOK, map[string]any{"lines": lines, "truncated": truncated})
	})(w, r)
}

func (s *Server) handleIACCancelRun(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IACPlan) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACPlan)
			return
		}
		runID := r.PathValue("id")
		run, err := s.iac.Run(r.Context(), runID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "运行不存在")
			return
		}
		ws, err := s.iac.Workspace(r.Context(), run.WorkspaceID)
		if err == nil {
			if ok, _ := s.iacCanSee(r, id, ws); !ok {
				writeErr(w, http.StatusForbidden, "无权操作该运行")
				return
			}
		}
		ok, err := s.iac.Cancel(r.Context(), runID)
		if err != nil {
			logx.Ctx(r.Context()).Error("取消运行失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "取消失败")
			return
		}
		if !ok {
			writeErr(w, http.StatusConflict, "该运行已经结束")
			return
		}
		s.audit.Record(r.Context(), id.DisplayName(), id.ID, "iac.run.cancel", "iac_run", runID, nil)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// ---------- 资源与漂移 ----------

func (s *Server) handleIACResources(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		global, teams, err := s.iacScope(r, id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		if !global && len(teams) == 0 {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACRead)
			return
		}
		rs, err := s.iac.Resources(r.Context(), r.URL.Query().Get("workspace_id"), teams, global)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询资源失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"resources": rs})
	})(w, r)
}

func (s *Server) handleIACDrift(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		global, teams, err := s.iacScope(r, id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		wsID := r.URL.Query().Get("workspace_id")
		if wsID != "" {
			ws, err := s.iac.Workspace(r.Context(), wsID)
			if err != nil {
				writeErr(w, http.StatusNotFound, "工作区不存在")
				return
			}
			if ok, _ := s.iacCanSee(r, id, ws); !ok {
				writeErr(w, http.StatusForbidden, "无权查看该工作区")
				return
			}
		} else if !global && len(teams) == 0 {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACRead)
			return
		}
		items, err := s.iac.DriftItems(r.Context(), wsID)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询漂移失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	})(w, r)
}

// ---------- 辅助 ----------

// iacScope 与资产域同一套语义：全局能力不按团队限制，否则只算被授予的团队。
func (s *Server) iacScope(r *http.Request, id *Identity) (bool, []string, error) {
	if id.Can(authz.IACRead) {
		return true, nil, nil
	}
	teams, err := s.visibleGroups(r, id, authz.IACRead)
	return false, teams, err
}

func (s *Server) iacCanSee(r *http.Request, id *Identity, ws iac.Workspace) (bool, error) {
	if id.Can(authz.IACRead) {
		return true, nil
	}
	teams, err := s.visibleGroups(r, id, authz.IACRead)
	if err != nil {
		return false, err
	}
	for _, t := range teams {
		if t == ws.OwnerTeam {
			return true, nil
		}
	}
	return false, nil
}

func isUniqueViolation(err error) bool {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23505"
	}
	return false
}

// handleIACDriftScan 供定时任务调用：挑一批工作区入队漂移检测。
//
// 它只入队 kind=drift 的运行，不生成 plan、更不会 apply —— 检测出来的计划
// 挂在列表里等人点「应用」。这条边界刻意用「没有 plan_run_id」来固化：
// 扫描接口没有能力发起 apply。
//
// 鉴权不用登录态：CronJob 没有会话。改用 Secret 里的共享令牌，
// 未配置令牌时直接 503，避免把接口裸露成「谁都能触发一轮全量 refresh」。
func (s *Server) handleIACDriftScan(w http.ResponseWriter, r *http.Request) {
	want := s.cfg.ScanToken
	if want == "" {
		writeErr(w, http.StatusServiceUnavailable, "未配置扫描令牌（IAC_SCAN_TOKEN）")
		return
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		writeErr(w, http.StatusUnauthorized, "令牌无效")
		return
	}

	var req struct {
		Limit         int `json:"limit"`
		MinAgeMinutes int `json:"min_age_minutes"`
	}
	_ = readJSON(r, &req) // 允许空 body
	if req.Limit <= 0 || req.Limit > 50 {
		req.Limit = 10
	}
	// 默认 30 分钟：手动释放一台机器后，最迟半小时就该被发现。
	// 6 小时是早期为了省 API 调用定的，代价是「改了云上却几小时没反应」，
	// 对这种系统来说比多几次 Describe 更糟。
	if req.MinAgeMinutes <= 0 {
		req.MinAgeMinutes = 30
	}

	cands, err := s.iac.DriftCandidates(r.Context(), time.Duration(req.MinAgeMinutes)*time.Minute, req.Limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "查询候选工作区失败")
		return
	}

	names := make([]string, 0, len(cands))
	for _, c := range cands {
		run := &iac.Run{
			WorkspaceID: c.ID,
			Kind:        iac.KindDrift,
			Trigger:     "schedule",
			RequestedBy: "scheduler",
			Reason:      "定时漂移检测",
		}
		if err := s.iac.CreateRun(r.Context(), run); err != nil {
			// 单个失败不影响其他工作区；定时任务下一轮会补上
			continue
		}
		names = append(names, c.Name)
	}
	writeJSON(w, http.StatusOK, map[string]any{"enqueued": len(names), "workspaces": names})
}

// handleIACRepairs 按地址修复漂移。
//
// 三个硬约束，都在服务端校验，不依赖前端传对：
//   - 地址必须来自当前 open 的漂移项（写错一个字符，terraform -target 会静默成功）；
//   - 必须显式给地址（空数组 = 全量 apply，那是部署，不是修复）；
//   - 走 KindRepair 而不是 KindApply：它基于 last_applied_sha，且永不推进基线。
func (s *Server) handleIACRepairs(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "不支持的方法")
			return
		}
		if !id.Can(authz.IACApply) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACApply)
			return
		}
		var req struct {
			WorkspaceID string   `json:"workspace_id"`
			Addresses   []string `json:"addresses"`
			Reason      string   `json:"reason"`
		}
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if len(req.Addresses) == 0 {
			writeErr(w, http.StatusBadRequest, "必须指定要修复的资源地址")
			return
		}
		ws, err := s.iac.Workspace(r.Context(), req.WorkspaceID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "工作区不存在")
			return
		}
		ok, err := s.iacCanSee(r, id, ws)
		if err != nil || !ok {
			writeErr(w, http.StatusForbidden, "无权操作该工作区")
			return
		}
		open, err := s.iac.OpenDriftAddresses(r.Context(), ws.ID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询漂移项失败")
			return
		}
		allowed := make(map[string]bool, len(open))
		for _, a := range open {
			allowed[a] = true
		}
		for _, a := range req.Addresses {
			if !allowed[a] {
				writeErr(w, http.StatusBadRequest, "地址不在当前漂移项里："+a)
				return
			}
		}

		run := iac.Run{
			WorkspaceID: ws.ID, Kind: iac.KindRepair, Trigger: "manual",
			Reason: req.Reason, Targets: req.Addresses,
			RequestedBy: id.DisplayName(), RequestedID: id.ID,
		}
		if err := s.iac.CreateRun(r.Context(), &run); err != nil {
			logx.Ctx(r.Context()).Error("创建修复失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "创建失败")
			return
		}
		s.audit.Record(r.Context(), id.DisplayName(), id.ID, "iac.repair", "iac_run", run.ID,
			map[string]any{"workspace": ws.Name, "targets": req.Addresses})
		writeJSON(w, http.StatusOK, map[string]any{"run": run})
	})(w, r)
}
