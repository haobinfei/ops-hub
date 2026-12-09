package core

// 资产域：应用清单 + 归属 + 健康状态。
//
// 与效能域的分工：
//   - 效能看「资源用得怎么样」（申请 vs 实际、浪费）
//   - 资产看「有哪些东西、归谁、现在有没有毛病」
//
// 数据拼装：
//   catalog 身份（app_id/owner/tier）  → VM 的 kube_deployment_labels（platform.io/* 标签）
//   团队归属                            → core_team_ns（namespace → team_name）
//   在响告警 / 未关闭工单                → core_alert_events / core_tickets
//
// 查不到 catalog 身份的对象不编造 —— 它们进「未纳管」计数，不能从页面上消失。

import (
	"context"
	"net/http"
	"sort"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// Asset 一个应用的资产视图。
type Asset struct {
	AppID      string   `json:"app_id"`
	Owner      string   `json:"owner"`
	Tier       string   `json:"tier"`
	Namespaces []string `json:"namespaces"`
	Teams      []string `json:"teams"`
	// Pods 是实际在跑的 Pod 数（来自 recording rule app:kube_pod_info:count，
	// 比 kube_deployment_status_replicas_available 可靠 —— 后者在 VM 里查不到）。
	// Desired 是期望副本数；为 0 表示指标缺失，前端就不显示对比。
	Pods         float64 `json:"pods"`
	Desired      float64 `json:"desired"`
	FiringAlerts int     `json:"firing_alerts"`
	OpenTickets  int     `json:"open_tickets"`
	// Cataloged 是否带 catalog 身份（没带的算「未纳管」）
	Cataloged bool `json:"cataloged"`
}

func (s *Server) handleListAssets(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		// 门禁不能只看 id.Can(asset:read)：那是**全局**能力。只被授予某个团队的
		// 人没有全局能力，用 id.Can 会把他们一律 403 —— 而他们要的正是"看自己团队"。
		// 所以先算可见范围，一个团队都没有才拒。（告警页也是这个写法）
		scope, err := s.assetScopeOf(r, id)
		if err != nil {
			logx.Ctx(r.Context()).Error("解析可见团队失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		if !scope.global && len(scope.teams) == 0 {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetRead)
			return
		}

		assets, err := s.collectAssets(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("查询资产失败", "err", err)
			writeErr(w, http.StatusBadGateway, "指标后端不可用: "+err.Error())
			return
		}

		// 团队隔离：只返回我有权看的团队的服务
		visible := make([]Asset, 0, len(assets))
		for _, a := range assets {
			if scope.scoped(a.Teams) {
				visible = append(visible, a)
			}
		}
		assets = visible

		// 团队选项：给前端做筛选，只列真实出现过的团队（也来自过滤后的列表，
		// 否则下拉里会露出我看不到的团队名）
		teamSet := map[string]bool{}
		for _, a := range assets {
			for _, t := range a.Teams {
				teamSet[t] = true
			}
		}
		teams := make([]string, 0, len(teamSet))
		for t := range teamSet {
			teams = append(teams, t)
		}
		sort.Strings(teams)

		writeJSON(w, http.StatusOK, map[string]any{
			"apps":  assets,
			"teams": teams,
		})
	})(w, r)
}

func (s *Server) collectAssets(ctx context.Context) ([]Asset, error) {
	byID := map[string]*Asset{}
	ensure := func(id string) *Asset {
		a, ok := byID[id]
		if !ok {
			a = &Asset{AppID: id}
			byID[id] = a
		}
		return a
	}

	// 1) catalog 身份 + namespace 分布
	// 只取打了 app-id 的 deployment：没打标签的不是"资产"，进未纳管
	ids, err := s.vm.query(ctx, `count by (label_platform_io_app_id, label_platform_io_owner, label_platform_io_tier, namespace) (kube_deployment_labels{label_platform_io_app_id!=""})`)
	if err != nil {
		return nil, err
	}
	for _, x := range ids {
		app := x.Metric["label_platform_io_app_id"]
		if app == "" {
			continue
		}
		a := ensure(app)
		a.Cataloged = true
		if o := x.Metric["label_platform_io_owner"]; o != "" {
			a.Owner = o
		}
		if t := x.Metric["label_platform_io_tier"]; t != "" {
			a.Tier = t
		}
		if ns := x.Metric["namespace"]; ns != "" {
			a.Namespaces = appendUnique(a.Namespaces, ns)
		}
	}

	if len(byID) == 0 {
		return []Asset{}, nil
	}

	// 2) 副本：期望 vs 可用
	if err := s.fillPods(ctx, byID); err != nil {
		logx.Error("查询副本状态失败（降级为空）", "err", err)
	}

	// 3) 团队归属：namespace → team
	nsTeam, err := s.namespaceTeams(ctx)
	if err != nil {
		logx.Error("查询 namespace 归属失败（降级为空）", "err", err)
	} else {
		for _, a := range byID {
			for _, ns := range a.Namespaces {
				if t, ok := nsTeam[ns]; ok {
					a.Teams = appendUnique(a.Teams, t)
				}
			}
		}
	}

	// 4) 在响告警 / 未关闭工单数
	if err := s.fillCounts(ctx, byID); err != nil {
		logx.Error("查询告警/工单数失败（降级为 0）", "err", err)
	}

	out := make([]Asset, 0, len(byID))
	for _, a := range byID {
		sort.Strings(a.Namespaces)
		sort.Strings(a.Teams)
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AppID < out[j].AppID })
	return out, nil
}

// fillPods 补齐实际 Pod 数与期望副本数。
//
// 实际 Pod 数用 recording rule（效能页也在用，已验证可靠）；
// kube_deployment_status_replicas_available 在 VM 里查不到，别用。
func (s *Server) fillPods(ctx context.Context, byID map[string]*Asset) error {
	pods, err := s.vm.query(ctx, `sum by (label_platform_io_app_id) (app:kube_pod_info:count)`)
	if err != nil {
		return err
	}
	for _, x := range pods {
		if a := byID[x.Metric["label_platform_io_app_id"]]; a != nil {
			a.Pods += x.Value
		}
	}

	// 期望副本：查不到不是错误（有些对象不是 Deployment），保持 0
	desired, err := s.vm.query(ctx, `sum by (label_platform_io_app_id) (kube_deployment_spec_replicas)`)
	if err != nil {
		return nil
	}
	for _, x := range desired {
		if a := byID[x.Metric["label_platform_io_app_id"]]; a != nil {
			a.Desired += x.Value
		}
	}
	return nil
}

// namespaceTeams 查 namespace → 团队名。
func (s *Server) namespaceTeams(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.Query(ctx, `SELECT namespace, team_name FROM core_team_ns`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var ns, team string
		if err := rows.Scan(&ns, &team); err != nil {
			return nil, err
		}
		out[ns] = team
	}
	return out, rows.Err()
}

// fillCounts 补在响告警数与未关闭工单数（都按 app_id 聚合）。
func (s *Server) fillCounts(ctx context.Context, byID map[string]*Asset) error {
	rows, err := s.db.Query(ctx, `
		SELECT app_id, count(*)
		FROM core_tickets
		WHERE status <> 'closed' AND app_id <> ''
		GROUP BY app_id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var app string
		var n int
		if err := rows.Scan(&app, &n); err != nil {
			rows.Close()
			return err
		}
		if a := byID[app]; a != nil {
			a.OpenTickets = n
		}
	}
	rows.Close()

	// 在响告警：取每个 app 最近一条事件的状态，firing 才计数。
	// 用 DISTINCT ON 拿最新状态，避免历史 firing 残留被重复计。
	// ⚠️ 顺序不能反：先取「每个 fingerprint 的最新一条」，再筛 firing。
	// 原来把 app_id <> '' 写在子查询里，等于先过滤再取最新 —— 如果最新那条
	// （比如 resolved 事件）的 app_id 为空就会被跳过，转而取到更早的 firing，
	// 统计数字虚高。告警页用的是正确顺序，两边因此对不上（服务页显示有告警、
	// 告警页一条都没有）。
	rows, err = s.db.Query(ctx, `
		SELECT app_id, count(*)
		FROM (
			SELECT DISTINCT ON (fingerprint) app_id, status
			FROM core_alert_events
			ORDER BY fingerprint, at DESC
		) latest
		WHERE status = 'firing' AND app_id <> ''
		GROUP BY app_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var app string
		var n int
		if err := rows.Scan(&app, &n); err != nil {
			return err
		}
		if a := byID[app]; a != nil {
			a.FiringAlerts = n
		}
	}
	return rows.Err()
}

func appendUnique(xs []string, v string) []string {
	for _, x := range xs {
		if x == v {
			return xs
		}
	}
	return append(xs, v)
}
