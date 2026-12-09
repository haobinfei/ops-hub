package core

import (
	"context"
	"net/http"
	"path"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/iac"
	"github.com/haobinfei/ops-hub/internal/iac/cloudauth"
	"github.com/haobinfei/ops-hub/internal/iac/discover"
	"github.com/haobinfei/ops-hub/internal/iac/inventory"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// cloudExchange 惰性构造：cored 只有在真正要采集清单时才需要云凭据，
// 没有配 OIDC 的部署（本地开发）不应该因为缺配置起不来。
func (s *Server) cloudExchange() *cloudauth.Exchange {
	s.exOnce.Do(func() {
		ts := cloudauth.NewTokenSource(s.cfg.OIDCTokenURL, s.cfg.OIDCClientID, s.cfg.OIDCClientSecret)
		s.exchange = cloudauth.NewExchange(ts, s.cfg.OIDCProviderARN)
		if s.exchange != nil {
			// 会话名让云审计能区分「平台采集」和「runner 执行」：
			// 两者用的是同一个角色，但来源必须可辨。
			s.exchange.WithSession("opshub-inventory")
		}
	})
	return s.exchange
}

// handleIACInventory 读清单 / 触发同步。
//
// GET  ?account_id=   列出已采集的云端资源
// POST /sync          按账号配置的类型采集一轮
func (s *Server) handleIACInventory(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		switch r.Method {
		case http.MethodGet:
			if !id.Can(authz.IACRead) {
				writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACRead)
				return
			}
			items, err := s.iac.Inventory(r.Context(), r.URL.Query().Get("account_id"))
			if err != nil {
				logx.Ctx(r.Context()).Error("查询清单失败", "err", err)
				writeErr(w, http.StatusInternalServerError, "查询失败")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"items": items})
		case http.MethodPost:
			s.syncInventory(w, r, id)
		default:
			writeErr(w, http.StatusMethodNotAllowed, "不支持的方法")
		}
	})(w, r)
}

func (s *Server) syncInventory(w http.ResponseWriter, r *http.Request, id *Identity) {
	if !id.Can(authz.IACPlan) {
		writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACPlan)
		return
	}
	var req struct {
		AccountID string   `json:"account_id"`
		Regions   []string `json:"regions"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	acct, err := s.iac.Account(r.Context(), req.AccountID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "云账号不存在")
		return
	}
	if acct.Provider != "aliyun" {
		writeErr(w, http.StatusBadRequest, "当前只实现了阿里云清单采集")
		return
	}

	ex := s.cloudExchange()
	if ex == nil {
		// 没配 OIDC 时不要假装成功：空清单会被误读成"账号里没有资源"
		writeErr(w, http.StatusServiceUnavailable, "未配置 OIDC 凭据，无法采集清单")
		return
	}
	creds, err := ex.AssumeRole(r.Context(), acct.RoleARN)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "换取云凭据失败："+err.Error())
		return
	}

	regions := req.Regions
	if len(regions) == 0 {
		regions = []string{acct.DefaultRegion}
	}
	types := inventory.Enabled(acct.InventoryTypes)
	client := inventory.NewClient(creds.AccessKeyID, creds.AccessKeySecret, creds.SecurityToken)

	// 一次采集可能跨多个 region、多类资源，给个总上限，避免请求挂住
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	var all []inventory.Item
	var errs []map[string]any
	for _, region := range regions {
		res := inventory.Collect(ctx, client, region, types)
		all = append(all, res.Items...)
		for _, e := range res.Errors {
			errs = append(errs, map[string]any{
				"region": region, "type": e.Type, "code": e.Code,
				"message": e.Message, "denied": e.Denied,
			})
		}
	}
	if err := s.iac.ReplaceInventory(r.Context(), acct.ID, acct.Provider, all); err != nil {
		logx.Ctx(r.Context()).Error("写入清单失败", "err", err)
		writeErr(w, http.StatusInternalServerError, "写入失败")
		return
	}

	// 按类型计数，界面直接显示"扫到什么"
	counts := map[string]int{}
	for _, it := range all {
		counts[it.Type]++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": counts, "total": len(all), "errors": errs, "regions": regions,
	})
}

// handleIACInventoryCatalog 返回支持的资源类型，供界面做勾选。
func (s *Server) handleIACInventoryCatalog(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IACRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACRead)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"types":    inventory.Catalog,
			"defaults": inventory.DefaultKeys(),
		})
	})(w, r)
}

// handleIACPatchAccount 修改账号配置。目前只开放「同步哪些资源类型」，
// 因为这一项直接决定清单和「未纳管」的口径。
func (s *Server) handleIACPatchAccount(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IACApply) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACApply)
			return
		}
		var req struct {
			InventoryTypes *[]string `json:"inventory_types"`
		}
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if req.InventoryTypes == nil {
			writeErr(w, http.StatusBadRequest, "没有要修改的字段")
			return
		}
		known := map[string]bool{}
		for _, k := range inventory.Keys() {
			known[k] = true
		}
		for _, k := range *req.InventoryTypes {
			if !known[k] {
				writeErr(w, http.StatusBadRequest, "不支持的资源类型："+k)
				return
			}
		}
		accID := r.PathValue("id")
		if err := s.iac.SetInventoryTypes(r.Context(), accID, *req.InventoryTypes); err != nil {
			logx.Ctx(r.Context()).Error("更新账号同步范围失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "更新失败")
			return
		}
		s.audit.Record(r.Context(), id.DisplayName(), id.ID, "iac.account.inventory", "iac_account", accID,
			map[string]any{"types": *req.InventoryTypes})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// handleIACTopology 返回某账号的节点与关系，带四象限状态。
//
// 拓扑不是画给好看的：它要能回答「哪些资源根本没纳管」「哪些已经和代码不一致」。
// 因此这里必须同时读三份数据 —— state 快照、云端清单、未处置漂移。
func (s *Server) handleIACTopology(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IACRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACRead)
			return
		}
		accID := r.URL.Query().Get("account_id")
		if accID == "" {
			writeErr(w, http.StatusBadRequest, "需要 account_id")
			return
		}
		nodes, edges, err := s.iac.Topology(r.Context(), accID)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询拓扑失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		sum := map[string]int{}
		for _, n := range nodes {
			sum[n.Status]++
		}
		writeJSON(w, http.StatusOK, map[string]any{"nodes": nodes, "edges": edges, "summary": sum})
	})(w, r)
}

// handleIACDriftCheck 立刻对这个账号下所有工作区做一轮检测。
//
// 与定时扫描的区别只有两点：不受「距上次检测」窗口限制，且来源记为 manual。
// 为什么需要它：手动在控制台删了资源，等定时窗口（30 分钟起步）太慢，
// 而「看不见变化」会让人怀疑系统没在工作。
func (s *Server) handleIACDriftCheck(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "不支持的方法")
			return
		}
		if !id.Can(authz.IACPlan) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACPlan)
			return
		}
		var req struct {
			AccountID string `json:"account_id"`
		}
		if err := readJSON(r, &req); err != nil || req.AccountID == "" {
			writeErr(w, http.StatusBadRequest, "需要 account_id")
			return
		}
		cands, err := s.iac.DriftCandidatesByAccount(r.Context(), req.AccountID, 0, 20)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询候选项失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		names := make([]string, 0, len(cands))
		for _, c := range cands {
			run := &iac.Run{
				WorkspaceID: c.ID, Kind: iac.KindDrift, Trigger: "manual",
				RequestedBy: id.DisplayName(), RequestedID: id.ID, Reason: "手动检测",
			}
			if err := s.iac.CreateRun(r.Context(), run); err != nil {
				continue
			}
			names = append(names, c.Name)
		}
		writeJSON(w, http.StatusOK, map[string]any{"enqueued": len(names), "workspaces": names})
	})(w, r)
}

// handleIACDiscover 扫描已知仓库，把新出现的 Terraform 根模块登记成工作区。
//
// 为什么要有它：工作区名决定 state 路径（provider/env/name），手输一个字符的偏差
// 就是另一份 state —— 平台读出来是空的，所有资源会被判成「未纳管」。
// 名字必须由规则推导，而不是由人记。
//
// 只扫「这个账号已经用什么仓库」：新仓库仍需先手工登记一次，扫不出凭空的仓库。
func (s *Server) handleIACDiscover(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IACManage) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IACManage)
			return
		}
		var req struct {
			AccountID string `json:"account_id"`
			RepoURL   string `json:"repo_url"`
		}
		if err := readJSON(r, &req); err != nil || req.AccountID == "" {
			writeErr(w, http.StatusBadRequest, "需要 account_id")
			return
		}
		acct, err := s.iac.Account(r.Context(), req.AccountID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "云账号不存在")
			return
		}
		if s.cfg.GitToken == "" {
			writeErr(w, http.StatusServiceUnavailable, "未配置仓库令牌（IAC_GIT_TOKEN），无法扫描")
			return
		}

		// 候选仓库：指定了就只扫它，否则扫这个账号下所有已登记的仓库
		repos := []string{}
		if req.RepoURL != "" {
			repos = append(repos, req.RepoURL)
		} else {
			list, err := s.iac.Workspaces(r.Context(), nil, true)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "查询工作区失败")
				return
			}
			seen := map[string]bool{}
			for _, w := range list {
				if w.AccountID == acct.ID && w.RepoURL != "" && !seen[w.RepoURL] {
					seen[w.RepoURL] = true
					repos = append(repos, w.RepoURL)
				}
			}
		}

		client := discover.NewClient(s.cfg.GitToken)
		type created struct {
			Path string `json:"path"`
			Name string `json:"name"`
			Env  string `json:"env"`
			Key  string `json:"backend_key"`
		}
		var added []created
		var problems []string

		for _, raw := range repos {
			repo, err := discover.ParseRepoURL(raw)
			if err != nil {
				problems = append(problems, err.Error())
				continue
			}
			mods, err := client.Scan(r.Context(), repo, "main")
			if err != nil {
				problems = append(problems, repo.Name+": "+err.Error())
				continue
			}
			known, err := s.iac.WorkspacePathsByRepo(r.Context(), acct.ID, raw)
			if err != nil {
				problems = append(problems, "查询已登记路径失败: "+err.Error())
				continue
			}
			for _, m := range mods {
				if m.Path == "" || known[m.Path] != "" {
					continue // 根目录或已登记
				}
				env, err := discover.EnvFromPath(m.Path)
				if err != nil {
					problems = append(problems, m.Path+": "+err.Error())
					continue
				}
				// 命名规则必须稳定：先 repo-basename，撞名再加 env。
				base := path.Base(m.Path)
				name := repo.Name + "-" + base
				if taken, _ := s.iac.WorkspaceNameTaken(r.Context(), acct.ID, name); taken {
					name = repo.Name + "-" + env + "-" + base
				}
				ws := iac.Workspace{
					Name: name, RepoURL: raw, Path: m.Path, DefaultRef: "main",
					AccountID: acct.ID, Env: env, TFVersion: "1.10",
					Enabled: true, CreatedBy: id.DisplayName(),
				}
				ws.BackendKey = iac.BackendKey(acct.Provider, env, name)
				if err := s.iac.CreateWorkspace(r.Context(), &ws); err != nil {
					problems = append(problems, m.Path+": 创建失败（可能是命名冲突）")
					continue
				}
				s.audit.Record(r.Context(), id.DisplayName(), id.ID, "iac.workspace.discover",
					"iac_workspace", ws.ID, map[string]any{"path": m.Path, "backend_key": ws.BackendKey})
				added = append(added, created{Path: m.Path, Name: name, Env: env, Key: ws.BackendKey})
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"created": added, "problems": problems, "repos": len(repos),
		})
	})(w, r)
}
