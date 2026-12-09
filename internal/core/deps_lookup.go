package core

// incident.DepLookup 的实现：把 core_app_dependencies 查出来的结果
// 交给合并引擎的证据门。
//
// 三个返回值要分清，否则会静默误判：
//
//	(served, true)  表可用，served 是近窗口内真实连过的 app（可能为空 = 确实没人连）
//	(nil, false)    查不到（表不存在 / 数据库不可用）→ 引擎降级放行
//
// 空列表与"查不到"必须分开：前者是证据（"没人用这个资源"），后者是缺证据。

import (
	"context"
	"net/http"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/incident"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

type depLookup struct{ s *Server }

func (l depLookup) ServedApps(ctx context.Context, dep string) ([]string, bool) {
	kind, id := incident.SplitDep(dep)
	if kind == "" {
		return nil, false
	}
	apps, err := l.s.depsOf(ctx, kind, id)
	if err != nil {
		// 拿不到就降级放行，但要把这件事说出来 —— 静默降级最危险
		logx.Ctx(ctx).Warn("依赖表不可用，证据门降级放行", "err", err, "dep", dep)
		return nil, false
	}
	return apps, true
}

var _ incident.DepLookup = depLookup{}

// handleListDependencies GET /api/v1/assets/dependencies
//
// 只在采集跑过之后才有数据；没配指标后端时返回空表 + 一句说明，
// 而不是让前端以为"没有任何依赖"。
func (s *Server) handleListDependencies(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetRead) {
			writeErr(w, http.StatusForbidden, "需要 asset:read")
			return
		}
		type depRow struct {
			AppID    string  `json:"app_id"`
			DepKind  string  `json:"dep_kind"`
			DepID    string  `json:"dep_id"`
			Source   string  `json:"source"`
			Conns    float64 `json:"conns"`
			LastSeen string  `json:"last_seen"`
			Fresh    bool    `json:"fresh"`
		}
		rows, err := s.db.Query(r.Context(), `
			SELECT app_id, dep_kind, dep_id, source, conns,
			       to_char(last_seen, 'YYYY-MM-DD HH24:MI'),
			       last_seen > now() - make_interval(secs => $1)
			FROM core_app_dependencies
			ORDER BY dep_kind, dep_id, conns DESC`,
			int(depFreshWindow.Seconds()))
		if err != nil {
			logx.Ctx(r.Context()).Error("查询依赖关系失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		defer rows.Close()
		out := make([]depRow, 0, 32)
		for rows.Next() {
			var d depRow
			if err := rows.Scan(&d.AppID, &d.DepKind, &d.DepID, &d.Source, &d.Conns,
				&d.LastSeen, &d.Fresh); err != nil {
				break
			}
			out = append(out, d)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"dependencies":         out,
			"fresh_window_seconds": int(depFreshWindow.Seconds()),
			"note": "fresh=false 表示该依赖已超出有效期，合并判定不再采信；" +
				"只在「近窗口内真实连接数 > 0」时才作为证据。",
		})
	})(w, r)
}
