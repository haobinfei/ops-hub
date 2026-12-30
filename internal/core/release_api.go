package core

// 发布域 HTTP API（PRD docs/prd/07-Kargo发布集成-PRD.md v0.13 / issue #5）。
//
// 只做「发布应用登记 + 发布单读写 + 免执行器的状态跃迁」这一段（slice 2）；
// 执行器相关动作（start / release / rollback / retry / judge / retry sync）在后续 slice 接。
//
// 约定：
//   - 响应里永不含凭据明文/密文：ReleaseApp 的 Repo.Auth.Secret 在入参校验时即被清掉，
//     只保留 hasCredential 布尔；
//   - 凭据明文只在「新建/编辑/改凭据」请求里出现一次，用主密钥（RELEASE_SECRET_KEY）加密后
//     写 release_app_credentials（ADR 0006）；主密钥缺失时禁用「明文加密入库」路径（503），
//     环境变量引用（source=env + envRef）仍可用；
//   - 编辑时明文框留空 = 不改凭据（cred == nil）；不存在「留空 = 删除凭据」；
//   - ?app= 不传或未知 → 当前用户第一个可见应用（按 release_apps.id 排序）；无可见应用 → 空态。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/release"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// releaseStore 是发布域存储接口（handler 只依赖它；测试注入内存 fake）。
type releaseStore interface {
	ListApps(ctx context.Context) ([]release.ReleaseApp, error)
	GetApp(ctx context.Context, id string) (*release.ReleaseApp, error)
	CreateApp(ctx context.Context, app release.ReleaseApp, cred *release.CredentialWrite) error
	UpdateApp(ctx context.Context, app release.ReleaseApp, cred *release.CredentialWrite, updatedBy string) error
	SaveCredential(ctx context.Context, appID string, c release.CredentialWrite, updatedBy string) error
	Credential(ctx context.Context, appID string) (*release.CredentialRow, error)
	ArchiveApp(ctx context.Context, id string) error
	ListVersions(ctx context.Context, appID string) ([]release.Version, error)
	UpsertVersions(ctx context.Context, appID, component string, vs []release.Version) (int, error)
	HasRunningOrder(ctx context.Context, appID string) (bool, error)
	ListOrders(ctx context.Context, appID, state string) ([]release.Order, error)
	// ListStaleRunningOrders 返回占并发锁的运行态（promoting_next/promoting_main/rolling_back）
	// 且 updated_at 早于 cutoff 的单（僵死单兜底扫描用）。
	ListStaleRunningOrders(ctx context.Context, cutoff time.Time) ([]release.Order, error)
	GetOrder(ctx context.Context, id, appID string) (*release.Order, error)
	CreateOrder(ctx context.Context, o release.Order) error
	TransitionOrder(ctx context.Context, t release.OrderTransition) error
	AddExecution(ctx context.Context, x release.Execution) (int64, error)
	FinishExecution(ctx context.Context, id int64, status, message, argoRevision, argoHealth string) error
	AppendEvent(ctx context.Context, ev release.Event) error
	ListEvents(ctx context.Context, orderID string) ([]release.Event, error)
	ListExecutions(ctx context.Context, orderID string) ([]release.Execution, error)
}

// releaseSeesAll 报告该身份能否看到全部发布应用（全局审批 / 管理能力）。
func releaseSeesAll(id *Identity) bool {
	return id.Can(authz.ReleaseAdmin) || id.Can(authz.ReleaseApprove) || id.Can(authz.Wildcard)
}

// releaseVisible 应用可见性：全局审批/管理可见全部；owner 为空 = 所有有 release:read 的人可见；
// 否则要求 owner 在 id.Groups（扫团队名）里。
func releaseVisible(id *Identity, app *release.ReleaseApp) bool {
	if releaseSeesAll(id) {
		return true
	}
	if app.Owner == "" {
		return id.Can(authz.ReleaseRead)
	}
	for _, g := range id.Groups {
		if g == app.Owner {
			return true
		}
	}
	return false
}

// resolveReleaseApp 解析 ?app=：不传 / 未知 → 当前用户第一个可见应用（按 id 升序）。
// 返回选中的应用 id 与可见列表；没有可见应用时 id 为空串（页面走空态）。
func resolveReleaseApp(id *Identity, apps []release.ReleaseApp, want string) (string, []release.ReleaseApp) {
	vis := make([]release.ReleaseApp, 0, len(apps))
	for i := range apps {
		if releaseVisible(id, &apps[i]) {
			vis = append(vis, apps[i])
		}
	}
	// ListApps 已按 id 排序；这里再保一遍（fake 实现不一定排）
	sortReleaseApps(vis)
	if want != "" {
		for _, a := range vis {
			if a.ID == want {
				return want, vis
			}
		}
	}
	if len(vis) > 0 {
		return vis[0].ID, vis
	}
	return "", vis
}

func sortReleaseApps(apps []release.ReleaseApp) {
	for i := 1; i < len(apps); i++ {
		for j := i; j > 0 && apps[j].ID < apps[j-1].ID; j-- {
			apps[j], apps[j-1] = apps[j-1], apps[j]
		}
	}
}

// releaseAppBody 是新建/编辑发布应用的请求体（与 ReleaseApp 同形，但 Created/Updated 由服务端填）。
type releaseAppBody struct {
	ID             string                  `json:"id"`
	Name           string                  `json:"name"`
	Owner          string                  `json:"owner"`
	VersionMode    string                  `json:"versionMode"`
	Repo           release.Repo            `json:"repo"`
	Components     []release.Component     `json:"components"`
	Sides          release.Sides           `json:"sides"`
	ComponentSides []release.ComponentSide `json:"componentSides"`
	Checks         release.AppChecks       `json:"checks"`
}

// buildReleaseApp 校验草稿 → 生成 ReleaseApp + 待加密凭据（nil = 不带新明文）。
// 返回的 httpStatus 非 0 表示校验失败，errMsg 是给用户看的原因。
func (s *Server) buildReleaseApp(in releaseAppBody, existing *release.ReleaseApp, actor string) (app release.ReleaseApp, cred *release.CredentialWrite, httpStatus int, errMsg string) {
	app = release.ReleaseApp{
		ID:          strings.TrimSpace(in.ID),
		Name:        strings.TrimSpace(in.Name),
		Owner:       strings.TrimSpace(in.Owner),
		VersionMode: in.VersionMode,
		Repo:        in.Repo,
		Components:  in.Components,
		Sides:       in.Sides,
		SideList:    in.ComponentSides,
		Checks:      in.Checks,
		Enabled:     true,
		CreatedBy:   actor,
	}
	if existing != nil {
		// id 不可改；保留服务端字段
		app.ID = existing.ID
		app.CreatedBy = existing.CreatedBy
		app.Enabled = existing.Enabled
	}
	if !release.ValidAppID(app.ID) {
		return app, nil, http.StatusBadRequest, "应用 id 不合法（只允许小写字母/数字/中划线）"
	}
	if app.Name == "" {
		return app, nil, http.StatusBadRequest, "缺少显示名"
	}
	if !release.ValidVersionMode(app.VersionMode) {
		return app, nil, http.StatusBadRequest, "versionMode 只能是 locked 或 independent"
	}
	if strings.TrimSpace(app.Repo.URL) == "" || strings.TrimSpace(app.Repo.Branch) == "" {
		return app, nil, http.StatusBadRequest, "缺少 gitops 仓库地址或分支"
	}
	if len(app.Components) == 0 {
		return app, nil, http.StatusBadRequest, "缺少组件：先从仓库读取组件"
	}
	for _, c := range app.Components {
		if strings.TrimSpace(c.ID) == "" {
			return app, nil, http.StatusBadRequest, "组件 id 不能为空"
		}
	}
	auth := &app.Repo.Auth
	if auth.Mode == "" {
		auth.Mode = release.AuthModeSSH // v0.10：SSH 是默认方式
	}
	if !release.ValidAuthMode(auth.Mode) {
		return app, nil, http.StatusBadRequest, "仓库凭据认证方式只能是 ssh / token / basic"
	}
	secret := auth.Secret
	auth.Secret = "" // 明文永远不往后传、不落库、不回显
	envRef := strings.TrimSpace(auth.EnvRef)
	hasExistingCred := existing != nil && existing.HasCredential
	platformOK := s.platformCredAvailable(auth.Mode)
	switch {
	case secret != "":
		auth.Source = release.CredSourceDB
	case envRef != "":
		auth.Source = release.CredSourceEnv
	case hasExistingCred:
		auth.Source = existing.Repo.Auth.Source
		if auth.Source == "" {
			auth.Source = release.CredSourceDB
		}
	case platformOK:
		// v0.14：不填凭据 → 走平台固定 key（RELEASE_GITOPS_SSH_KEY 兜底），向导不用填环境变量引用
		auth.Source = release.CredSourcePlatform
	default:
		auth.Source = release.CredSourceDB
	}

	switch {
	case secret != "":
		if s.relKey == nil {
			return app, nil, http.StatusServiceUnavailable, "主密钥未配置（RELEASE_SECRET_KEY），不能保存明文凭据；只能使用环境变量引用"
		}
		ct, nonce, err := release.SealCredential(s.relKey, app.ID, []byte(secret))
		if err != nil {
			return app, nil, http.StatusInternalServerError, "凭据加密失败"
		}
		cred = &release.CredentialWrite{Mode: auth.Mode, Cipher: ct, Nonce: nonce, KeyVersion: s.relKey.Version}
	case existing == nil:
		// 新建：没有明文就必须有环境变量引用或平台固定 key
		if envRef == "" && !platformOK {
			return app, nil, http.StatusBadRequest, "缺少仓库凭据：填明文（保存时加密入库），或使用平台固定 key（未配置 RELEASE_GITOPS_SSH_KEY）"
		}
	}
	// 编辑时 secret 为空 → cred == nil（明文留空 = 不改凭据，不是删除）
	return app, cred, 0, ""
}

// platformCredAvailable 报告平台固定 key 是否可兜底该认证方式。
func (s *Server) platformCredAvailable(mode string) bool {
	if mode == release.AuthModeSSH || mode == "" {
		return strings.TrimSpace(s.cfg.ReleaseGitopsSSHKey) != ""
	}
	return strings.TrimSpace(s.cfg.ReleaseGitopsToken) != ""
}

func (s *Server) handleListReleaseApps(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseRead) && !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:read")
			return
		}
		apps, err := s.relStore.ListApps(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("读取发布应用失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		vis := make([]release.ReleaseApp, 0, len(apps))
		for i := range apps {
			if releaseVisible(id, &apps[i]) {
				vis = append(vis, apps[i])
			}
		}
		sortReleaseApps(vis)
		writeJSON(w, http.StatusOK, map[string]any{"apps": vis})
	})(w, r)
}

func (s *Server) handleGetReleaseApp(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseRead) && !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:read")
			return
		}
		app, err := s.relStore.GetApp(r.Context(), r.PathValue("id"))
		if errors.Is(err, release.ErrNotFound) || (err == nil && !releaseVisible(id, app)) {
			writeErr(w, http.StatusNotFound, "发布应用不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		writeJSON(w, http.StatusOK, app)
	})(w, r)
}

func (s *Server) handleCreateReleaseApp(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:admin")
			return
		}
		var body releaseAppBody
		if err := readJSON(r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不合法")
			return
		}
		app, cred, status, msg := s.buildReleaseApp(body, nil, id.Email)
		if status != 0 {
			writeErr(w, status, msg)
			return
		}
		if existing, err := s.relStore.GetApp(r.Context(), app.ID); err == nil && existing != nil {
			writeErr(w, http.StatusConflict, "发布应用已存在")
			return
		} else if err != nil && !errors.Is(err, release.ErrNotFound) {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		if err := s.relStore.CreateApp(r.Context(), app, cred); err != nil {
			logx.Ctx(r.Context()).Error("新建发布应用失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		app.HasCredential = cred != nil || app.Repo.Auth.Source == release.CredSourceEnv
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "release.app.create", "release_app", app.ID, map[string]any{
			"versionMode": app.VersionMode, "repo": app.Repo.URL, "branch": app.Repo.Branch,
			"authMode": app.Repo.Auth.Mode, "source": app.Repo.Auth.Source,
		})
		writeJSON(w, http.StatusCreated, app)
	})(w, r)
}

func (s *Server) handleUpdateReleaseApp(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:admin")
			return
		}
		existing, err := s.relStore.GetApp(r.Context(), r.PathValue("id"))
		if errors.Is(err, release.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "发布应用不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		var body releaseAppBody
		if err := readJSON(r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不合法")
			return
		}
		if strings.TrimSpace(body.ID) != "" && strings.TrimSpace(body.ID) != existing.ID {
			writeErr(w, http.StatusBadRequest, "应用 id 不可改")
			return
		}
		if running, err := s.relStore.HasRunningOrder(r.Context(), existing.ID); err == nil && running {
			writeErr(w, http.StatusConflict, "该应用有进行中的发布单，结束后再改定义")
			return
		}
		app, cred, status, msg := s.buildReleaseApp(body, existing, id.Email)
		if status != 0 {
			writeErr(w, status, msg)
			return
		}
		if err := s.relStore.UpdateApp(r.Context(), app, cred, id.Email); err != nil {
			if errors.Is(err, release.ErrNotFound) {
				writeErr(w, http.StatusNotFound, "发布应用不存在")
				return
			}
			logx.Ctx(r.Context()).Error("更新发布应用失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		app.HasCredential = existing.HasCredential || cred != nil || app.Repo.Auth.Source == release.CredSourceEnv
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "release.app.update", "release_app", app.ID, map[string]any{
			"versionMode": app.VersionMode, "credentialUpdated": cred != nil,
		})
		writeJSON(w, http.StatusOK, app)
	})(w, r)
}

// releaseCredentialBody 是 PUT /release-apps/{id}/credential 的请求体（明文一次性）。
type releaseCredentialBody struct {
	Mode     string `json:"mode"`
	Username string `json:"username"`
	Secret   string `json:"secret"`
}

func (s *Server) handlePutReleaseCredential(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:admin")
			return
		}
		existing, err := s.relStore.GetApp(r.Context(), r.PathValue("id"))
		if errors.Is(err, release.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "发布应用不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		var body releaseCredentialBody
		if err := readJSON(r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不合法")
			return
		}
		mode := body.Mode
		if mode == "" {
			mode = existing.Repo.Auth.Mode
		}
		if !release.ValidAuthMode(mode) {
			writeErr(w, http.StatusBadRequest, "认证方式只能是 ssh / token / basic")
			return
		}
		if body.Secret == "" {
			writeErr(w, http.StatusBadRequest, "缺少凭据明文（改凭据必须重新填一次）")
			return
		}
		if s.relKey == nil {
			writeErr(w, http.StatusServiceUnavailable, "主密钥未配置（RELEASE_SECRET_KEY），不能保存明文凭据；只能使用环境变量引用")
			return
		}
		ct, nonce, err := release.SealCredential(s.relKey, existing.ID, []byte(body.Secret))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "凭据加密失败")
			return
		}
		cred := &release.CredentialWrite{Mode: mode, Cipher: ct, Nonce: nonce, KeyVersion: s.relKey.Version}
		existing.Repo.Auth.Mode = mode
		existing.Repo.Auth.Username = body.Username
		existing.Repo.Auth.Source = release.CredSourceDB
		existing.Repo.Auth.EnvRef = ""
		if err := s.relStore.UpdateApp(r.Context(), *existing, cred, id.Email); err != nil {
			if errors.Is(err, release.ErrNotFound) {
				writeErr(w, http.StatusNotFound, "发布应用不存在")
				return
			}
			logx.Ctx(r.Context()).Error("更新凭据失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		// 审计不记明文
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "release.app.credential", "release_app", existing.ID, map[string]any{
			"mode": mode,
		})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hasCredential": true, "mode": mode})
	})(w, r)
}

func (s *Server) handleArchiveReleaseApp(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:admin")
			return
		}
		app, err := s.relStore.GetApp(r.Context(), r.PathValue("id"))
		if errors.Is(err, release.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "发布应用不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		if running, err := s.relStore.HasRunningOrder(r.Context(), app.ID); err == nil && running {
			writeErr(w, http.StatusConflict, "该应用有进行中的发布单，不能归档")
			return
		}
		if err := s.relStore.ArchiveApp(r.Context(), app.ID); err != nil {
			writeErr(w, http.StatusInternalServerError, "归档失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "release.app.archive", "release_app", app.ID, nil)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// ---------- 发布单 ----------

func (s *Server) handleListReleases(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseRead) && !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:read")
			return
		}
		apps, err := s.relStore.ListApps(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		chosen, _ := resolveReleaseApp(id, apps, r.URL.Query().Get("app"))
		if chosen == "" {
			writeJSON(w, http.StatusOK, map[string]any{"app": "", "orders": []release.Order{}})
			return
		}
		orders, err := s.relStore.ListOrders(r.Context(), chosen, r.URL.Query().Get("state"))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"app": chosen, "orders": orders})
	})(w, r)
}

type createReleaseBody struct {
	App        string `json:"app"`
	Components []struct {
		Component string `json:"component"`
		Version   string `json:"version"`
	} `json:"components"`
	Comment string `json:"comment"`
}

func (s *Server) handleCreateRelease(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseCreate) {
			writeErr(w, http.StatusForbidden, "需要 release:create")
			return
		}
		var body createReleaseBody
		if err := readJSON(r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不合法")
			return
		}
		appID := strings.TrimSpace(body.App)
		if appID == "" {
			writeErr(w, http.StatusBadRequest, "缺少应用 id")
			return
		}
		app, err := s.relStore.GetApp(r.Context(), appID)
		if errors.Is(err, release.ErrNotFound) || (err == nil && (!app.Enabled || !releaseVisible(id, app))) {
			writeErr(w, http.StatusNotFound, "发布应用不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		if len(body.Components) == 0 {
			writeErr(w, http.StatusBadRequest, "缺少组件版本")
			return
		}
		known := map[string]bool{}
		for _, c := range app.Components {
			known[c.ID] = true
		}
		// 版本只允许选「版本发现器已发现的」（PRD §2A.5：逐组件选版本，默认最新、可选历史）。
		// 手填一个 chart 仓库里不存在的版本，start 会把 gitops key 写成它，Argo CD sync
		// 永远收敛不了，发布单卡死在 promoting_next（issue #5 演练暴露，2026-12-30）。
		versions, err := s.relStore.ListVersions(r.Context(), app.ID)
		if err != nil {
			logx.Ctx(r.Context()).Error("读取可用版本失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "读取可用版本失败")
			return
		}
		avail := make(map[string]string, len(versions)) // component+\x00+version → digest
		for _, v := range versions {
			avail[v.Component+"\x00"+v.Version] = v.Digest
		}
		comps := make([]release.OrderComponent, 0, len(body.Components))
		for _, c := range body.Components {
			cid := strings.TrimSpace(c.Component)
			ver := strings.TrimSpace(c.Version)
			if cid == "" || ver == "" {
				writeErr(w, http.StatusBadRequest, "组件 id 与版本都不能为空")
				return
			}
			if len(known) > 0 && !known[cid] {
				writeErr(w, http.StatusBadRequest, "组件不在该发布应用里："+cid)
				return
			}
			digest, ok := avail[cid+"\x00"+ver]
			if !ok {
				writeErr(w, http.StatusBadRequest, "组件 "+cid+" 的版本 "+ver+" 不在可用版本里（只能选版本发现器已发现的版本，到「可用版本」页点「立即检查」）")
				return
			}
			comps = append(comps, release.OrderComponent{Component: cid, Version: ver, Digest: digest})
		}
		label := comps[0].Version
		if len(comps) > 1 {
			label = "整组锁版"
		}
		order := release.Order{
			ID:           s.nextOrderID(),
			AppID:        app.ID,
			VersionMode:  app.VersionMode,
			Components:   comps,
			VersionLabel: label,
			State:        release.StateDraft,
			CreatedBy:    id.Email,
		}
		if err := s.relStore.CreateOrder(r.Context(), order); err != nil {
			logx.Ctx(r.Context()).Error("建发布单失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "建单失败")
			return
		}
		_ = s.relStore.AppendEvent(r.Context(), release.Event{
			OrderID: order.ID, Action: "create", Actor: id.Email, Comment: body.Comment,
		})
		writeJSON(w, http.StatusCreated, order)
	})(w, r)
}

func (s *Server) handleGetRelease(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseRead) && !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:read")
			return
		}
		order, app, ok := s.loadReleaseForIdentity(r.Context(), id, r.PathValue("id"))
		if !ok {
			writeErr(w, http.StatusNotFound, "发布单不存在")
			return
		}
		events, _ := s.relStore.ListEvents(r.Context(), order.ID)
		execs, _ := s.relStore.ListExecutions(r.Context(), order.ID)
		writeJSON(w, http.StatusOK, map[string]any{
			"order": order, "app": app, "events": events, "executions": execs,
		})
	})(w, r)
}

func (s *Server) handleReleaseEvents(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseRead) && !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:read")
			return
		}
		order, _, ok := s.loadReleaseForIdentity(r.Context(), id, r.PathValue("id"))
		if !ok {
			writeErr(w, http.StatusNotFound, "发布单不存在")
			return
		}
		events, err := s.relStore.ListEvents(r.Context(), order.ID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": events})
	})(w, r)
}

// loadReleaseForIdentity 按 id 取单并校验可见性；不可见按不存在处理（不泄露存在性）。
func (s *Server) loadReleaseForIdentity(ctx context.Context, id *Identity, orderID string) (*release.Order, *release.ReleaseApp, bool) {
	if strings.TrimSpace(orderID) == "" {
		return nil, nil, false
	}
	order, err := s.relStore.GetOrder(ctx, orderID, "")
	if err != nil {
		return nil, nil, false
	}
	app, err := s.relStore.GetApp(ctx, order.AppID)
	if err != nil || !releaseVisible(id, app) {
		return nil, nil, false
	}
	return order, app, true
}

// handleReleaseAction 处理免执行器的发布单跃迁：submit / approve / reject / cancel。
func (s *Server) handleReleaseAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
			need := authz.ReleaseCreate
			switch action {
			case release.ActionApprove, release.ActionReject:
				need = authz.ReleaseApprove
			}
			if !id.Can(need) {
				writeErr(w, http.StatusForbidden, "需要 "+need)
				return
			}
			order, _, ok := s.loadReleaseForIdentity(r.Context(), id, r.PathValue("id"))
			if !ok {
				writeErr(w, http.StatusNotFound, "发布单不存在")
				return
			}
			to, ok := release.NextState(order.State, action)
			if !ok {
				writeErr(w, http.StatusConflict, "当前状态 "+order.State+" 不允许 "+action)
				return
			}
			tr := release.OrderTransition{
				OrderID: order.ID, AppID: order.AppID, From: order.State, To: to,
				Action: action, Actor: id.Email,
			}
			if action == release.ActionApprove {
				tr.ApprovedBy = id.DisplayName()
			}
			if err := s.relStore.TransitionOrder(r.Context(), tr); err != nil {
				if errors.Is(err, release.ErrStateConflict) {
					writeErr(w, http.StatusConflict, "状态已变化，请刷新")
					return
				}
				logx.Ctx(r.Context()).Error("发布单跃迁失败", "err", err)
				writeErr(w, http.StatusInternalServerError, "操作失败")
				return
			}
			_ = s.audit.Record(r.Context(), id.Email, id.ID, "release.order."+action, "release_order", order.ID, map[string]any{
				"from": order.State, "to": to,
			})
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": to})
		})(w, r)
	}
}

// defaultOrderID 生成短单号（R- + 3 字节 hex 大写，如 R-A1B2C3）。
func defaultOrderID() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return "R-" + strings.ToUpper(hex.EncodeToString(b[:]))
}
