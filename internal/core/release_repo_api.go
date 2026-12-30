package core

// 发布域「连接仓库 / 读组件 / 落地检查 / 可用版本」接口（PRD §2A.3 / §5.1，slice 3）。
//
//	fmt: POST /api/v1/release-apps/repo-files → 连通性 + 候选生效文件（FilterRepoFiles）
//	      POST /api/v1/release-apps/scan       → 从生效文件 chartVersion 结构读组件
//	      POST /api/v1/release-apps/check      → 落地检查（9 项）
//	      GET  /api/v1/delivery/versions       → 版本发现器结果（release_versions）

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/release"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// releaseRepoTimeout 是连接仓库 + 解析的总超时（§11-15 定：15s）。
const releaseRepoTimeout = 15 * time.Second

// releaseRepoReq 是 repo-files / scan 的请求体。
type releaseRepoReq struct {
	AppID string       `json:"appId,omitempty"` // 用已保存凭据时给（解密 release_app_credentials）
	ID    string       `json:"id,omitempty"`    // 应用 id（scan 草稿用，可空）
	Repo  release.Repo `json:"repo"`
	File  string       `json:"file,omitempty"` // scan 用（也可写 repo.file）
}

// releaseRepoSecret 解析仓库凭据明文（只在内存里，用于本次 git 读）：
// 请求里带了一次性明文就用它；带 envRef 读环境变量；给了 appId 则解 release_app_credentials。
// 返回的 httpStatus 非 0 表示失败（400 凭据缺失 / 503 主密钥缺失或解不开）。
func (s *Server) releaseRepoSecret(ctx context.Context, appID string, auth release.RepoAuth) (string, int, string) {
	if auth.Secret != "" {
		return auth.Secret, 0, ""
	}
	envRef := strings.TrimSpace(auth.EnvRef)
	if envRef == "" && auth.Source == release.CredSourceEnv {
		return "", http.StatusBadRequest, "缺少环境变量引用名"
	}
	if envRef != "" {
		v := os.Getenv(envRef)
		if v == "" {
			return "", http.StatusBadRequest, "环境变量 " + envRef + " 为空"
		}
		return v, 0, ""
	}
	if appID != "" {
		cred, err := s.relStore.Credential(ctx, appID)
		if err == nil && cred != nil {
			if s.relKey == nil {
				return "", http.StatusServiceUnavailable, "凭据不可解密（主密钥缺失），请重填"
			}
			plain, err := release.OpenCredential(s.relKey, appID, cred.Cipher, cred.Nonce)
			if err != nil {
				return "", http.StatusServiceUnavailable, "凭据不可解密，请重填"
			}
			return string(plain), 0, ""
		}
		if err != nil && !errors.Is(err, release.ErrNotFound) {
			return "", http.StatusInternalServerError, "读取凭据失败"
		}
	}
	// 平台固定 key 兜底（v0.14）：应用没填凭据时用平台级一把 key（SSH 默认）。
	// ⚠️ 不能 TrimSpace 返回值：OpenSSH 私钥末尾换行被去掉会 error in libcrypto（2026-12-29 踩过）。
	if auth.Mode == release.AuthModeSSH || auth.Mode == "" {
		if k := s.cfg.ReleaseGitopsSSHKey; strings.TrimSpace(k) != "" {
			return k, 0, ""
		}
	} else if tok := s.cfg.ReleaseGitopsToken; strings.TrimSpace(tok) != "" {
		return tok, 0, ""
	}
	return "", http.StatusBadRequest, "缺少仓库凭据：填明文，或使用平台固定 key（RELEASE_GITOPS_SSH_KEY）"
}

// classifyRepoErr 把 git 报错归成 reason 词表（PRD §5.1 repo-files）。
func classifyRepoErr(err error) string {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "authentication") || strings.Contains(msg, "401") ||
		strings.Contains(msg, "permission denied") || strings.Contains(msg, "could not read username") ||
		strings.Contains(msg, "invalid username"):
		return "凭据无效(401)"
	case strings.Contains(msg, "couldn't find remote ref") || strings.Contains(msg, "remote branch") ||
		strings.Contains(msg, "no such ref"):
		return "分支不存在"
	case strings.Contains(msg, "repository not found") || strings.Contains(msg, "does not exist") ||
		strings.Contains(msg, "not found") || strings.Contains(msg, "no such remote"):
		return "仓库不存在"
	default:
		return "连接失败"
	}
}

func normalizeRepoPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	return strings.TrimPrefix(p, "/")
}

func (s *Server) handleReleaseRepoFiles(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:admin")
			return
		}
		var body releaseRepoReq
		if err := readJSON(r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不合法")
			return
		}
		if strings.TrimSpace(body.Repo.URL) == "" || strings.TrimSpace(body.Repo.Branch) == "" {
			writeErr(w, http.StatusBadRequest, "缺少 gitops 仓库地址或分支")
			return
		}
		if body.Repo.Auth.Mode == "" {
			body.Repo.Auth.Mode = release.AuthModeSSH
		}
		if !release.ValidAuthMode(body.Repo.Auth.Mode) {
			writeErr(w, http.StatusBadRequest, "认证方式只能是 ssh / token / basic")
			return
		}
		secret, status, msg := s.releaseRepoSecret(r.Context(), body.AppID, body.Repo.Auth)
		if status != 0 {
			writeErr(w, status, msg)
			return
		}
		repo := body.Repo
		repo.Auth.Secret = secret
		ctx, cancel := context.WithTimeout(r.Context(), releaseRepoTimeout)
		defer cancel()
		files, err := s.repoSource.ReadFiles(ctx, repo)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"connected": false, "reason": classifyRepoErr(err),
			})
			return
		}
		kept, skipped := release.FilterRepoFiles(files)
		writeJSON(w, http.StatusOK, map[string]any{
			"connected": true, "files": kept, "skipped": skipped, "defaultBranch": body.Repo.Branch,
		})
	})(w, r)
}

func (s *Server) handleReleaseScan(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:admin")
			return
		}
		var body releaseRepoReq
		if err := readJSON(r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不合法")
			return
		}
		if strings.TrimSpace(body.Repo.URL) == "" || strings.TrimSpace(body.Repo.Branch) == "" {
			writeErr(w, http.StatusBadRequest, "缺少 gitops 仓库地址或分支")
			return
		}
		target := strings.TrimSpace(body.File)
		if target == "" {
			target = strings.TrimSpace(body.Repo.File)
		}
		if target == "" {
			writeErr(w, http.StatusBadRequest, "缺少生效文件（先从仓库文件列表里选）")
			return
		}
		// 读组件必须带应用 id：扫描按 app id 过滤 chartVersion 结构；不带 id 会把文件里
		// 别的应用的组件（gitops values.yaml 只有 serving）返回给新应用（2026-12-30 用户反馈）。
		appID := strings.TrimSpace(body.ID)
		if appID == "" {
			writeErr(w, http.StatusBadRequest, "缺少应用 id：读组件按 app id 过滤 chartVersion 结构，请先填应用 id")
			return
		}
		target = normalizeRepoPath(target)
		if body.Repo.Auth.Mode == "" {
			body.Repo.Auth.Mode = release.AuthModeSSH
		}
		if !release.ValidAuthMode(body.Repo.Auth.Mode) {
			writeErr(w, http.StatusBadRequest, "认证方式只能是 ssh / token / basic")
			return
		}
		secret, status, msg := s.releaseRepoSecret(r.Context(), body.AppID, body.Repo.Auth)
		if status != 0 {
			writeErr(w, status, msg)
			return
		}
		repo := body.Repo
		repo.Auth.Secret = secret
		ctx, cancel := context.WithTimeout(r.Context(), releaseRepoTimeout)
		defer cancel()
		files, err := s.repoSource.ReadFiles(ctx, repo)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error": "读取仓库失败", "reason": classifyRepoErr(err),
			})
			return
		}
		// 生效文件必须来自候选列表（§2A.3 顺序硬约束：不手填路径）
		kept, _ := release.FilterRepoFiles(files)
		inList := false
		for _, p := range kept {
			if p == target {
				inList = true
				break
			}
		}
		if !inList {
			writeErr(w, http.StatusBadRequest, "生效文件不在仓库文件列表里："+target)
			return
		}
		var content []byte
		for _, f := range files {
			if normalizeRepoPath(f.Path) == target {
				content = f.Content
				break
			}
		}
		if content == nil {
			writeErr(w, http.StatusBadRequest, "生效文件读不到："+target)
			return
		}
		res, err := release.ScanComponents(content)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "生效文件解析失败")
			return
		}
		// 按 app id 过滤：生效文件里可能有别的应用的 chartVersion 结构（gitops values.yaml 里
		// 只有 serving），不能把它当成新建应用（如 authsphere）的组件返回。不匹配 → 400 说清楚。
		if len(res.Components) > 0 {
			filtered := release.FilterScannedByApp(res.Components, appID)
			if len(filtered) == 0 {
				ids := []string{}
				seen := map[string]bool{}
				for _, c := range res.Components {
					if id := release.ScannedAppID(c); id != "" && !seen[id] {
						seen[id] = true
						ids = append(ids, id)
					}
				}
				writeErr(w, http.StatusBadRequest, "生效文件里没有 app id 为 "+appID+" 的 chartVersion 结构（文件里发现的是："+strings.Join(ids, ", ")+"）")
				return
			}
			res.Components = filtered
		}
		writeJSON(w, http.StatusOK, res)
	})(w, r)
}

func (s *Server) handleCheckReleaseApp(w http.ResponseWriter, r *http.Request) {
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
		hasCred := strings.TrimSpace(body.Repo.Auth.Secret) != "" || strings.TrimSpace(body.Repo.Auth.EnvRef) != ""
		if !hasCred && strings.TrimSpace(body.ID) != "" {
			if _, err := s.relStore.Credential(r.Context(), strings.TrimSpace(body.ID)); err == nil {
				hasCred = true
			}
		}
		app := release.ReleaseApp{
			ID:          strings.TrimSpace(body.ID),
			Name:        strings.TrimSpace(body.Name),
			Owner:       strings.TrimSpace(body.Owner),
			VersionMode: body.VersionMode,
			Repo:        body.Repo,
			Components:  body.Components,
			Sides:       body.Sides,
			SideList:    body.ComponentSides,
		}
		checks := release.EvaluateAppChecks(app, hasCred)
		writeJSON(w, http.StatusOK, map[string]any{"checks": checks})
	})(w, r)
}

func (s *Server) handleListDeliveryVersions(w http.ResponseWriter, r *http.Request) {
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
			writeJSON(w, http.StatusOK, map[string]any{"app": "", "versions": []release.Version{}})
			return
		}
		vs, err := s.relStore.ListVersions(r.Context(), chosen)
		if err != nil {
			logx.Ctx(r.Context()).Error("读取发布版本失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"app": chosen, "versions": vs})
	})(w, r)
}

// handleListArgoApps 列出 Argo CD 里的 Application（GET /api/v1/delivery/argo-apps）。
// 发布应用向导「绑定 Argo CD 应用」下拉的数据源：从 Argo CD 现查后选择，不再手填。
// 背景（issue #5 演练，2026-12-30）：手填/猜名把 serving 的 argoApp 写成 serving / serving-next，
// 实际 Application 叫 test-serving / test-serving-next，直到 rollback 调 sync 才 403 暴露。
func (s *Server) handleListArgoApps(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseAdmin) {
			writeErr(w, http.StatusForbidden, "需要 release:admin")
			return
		}
		if s.argoClient == nil {
			writeErr(w, http.StatusServiceUnavailable, "Argo CD 未配置（ARGOCD_URL）")
			return
		}
		apps, err := s.argoClient.ListApps(r.Context())
		if err != nil {
			writeErr(w, http.StatusBadGateway, "读取 Argo CD 应用失败: "+err.Error())
			return
		}
		// 可选按注解 platform.io/release-unit 过滤（向导按应用 id 推荐同一发布单元的 Application）
		if ru := strings.TrimSpace(r.URL.Query().Get("releaseUnit")); ru != "" {
			filtered := make([]release.ArgoAppInfo, 0, len(apps))
			for _, a := range apps {
				if a.ReleaseUnit == ru {
					filtered = append(filtered, a)
				}
			}
			apps = filtered
		}
		writeJSON(w, http.StatusOK, map[string]any{"apps": apps})
	})(w, r)
}
