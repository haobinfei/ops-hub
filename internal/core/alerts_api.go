package core

import (
	"net/http"
	"sort"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// AlertView 是一条「当前告警」：同一 fingerprint 的最近一次事件，
// 加上它对应工单的信息（有就带上，方便直接点进去）。
type AlertView struct {
	Fingerprint  string            `json:"fingerprint"`
	RuleName     string            `json:"rule_name"`
	RuleID       string            `json:"rule_id"`
	TeamName     string            `json:"team_name"`
	Value        float64           `json:"value"`
	Target       string            `json:"target"`
	Labels       map[string]string `json:"labels"`
	AppID        string            `json:"app_id"`
	AppService   string            `json:"app_service"`
	AppOwner     string            `json:"app_owner"`
	AppTier      string            `json:"app_tier"`
	FiringSince  string            `json:"firing_since"`
	TicketCode   string            `json:"ticket_code,omitempty"`
	TicketID     string            `json:"ticket_id,omitempty"`
	TicketStatus string            `json:"ticket_status,omitempty"`
}

// AlertEventView 是事件流，用于「最近触发」列表。
type AlertEventView struct {
	Fingerprint string  `json:"fingerprint"`
	RuleName    string  `json:"rule_name"`
	RuleID      string  `json:"rule_id"`
	TeamName    string  `json:"team_name"`
	Status      string  `json:"status"`
	Value       float64 `json:"value"`
	Target      string  `json:"target"`
	AppID       string  `json:"app_id"`
	AppService  string  `json:"app_service"`
	At          string  `json:"at"`
}

// AppRollup 是「一个应用现在有几条告警」的聚合视图。
// 告警页的主视角是这个，而不是逐条 fingerprint。
type AppRollup struct {
	AppID    string   `json:"app_id"`
	Owner    string   `json:"app_owner"`
	Tier     string   `json:"app_tier"`
	Services []string `json:"services"`
	Firing   int      `json:"firing"`
	Tickets  []string `json:"tickets"`
}

func (s *Server) handleListAlerts(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		allowed, err := s.visibleGroups(r, id, authz.AlertRead)
		if err != nil {
			logx.Ctx(r.Context()).Error("计算可见团队失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "判定失败")
			return
		}

		// 全局权限（含 admin）不按团队过滤：告警的 team_name 来自规则配置，
		// 一旦配成 groups 表里不存在的值（比如空、或写了不存在的团队），
		// team_name = ANY(allowed) 就永远匹配不上 —— 服务页的统计（不过滤）
		// 会显示「有 2 条在响」，告警页却一条都没有，而且没有任何提示。
		//
		// 告警层无团队（ALERT_TEAMLESS=true）时同样不过滤：一线只有一个值班面，
		// 按团队切会让值班看不到别的团队在响的告警，而合并却是跨团队的。
		global := id.Can(authz.AlertRead) || s.cfg.TeamlessAlerts
		active, err := s.listActiveAlerts(r, allowed, global)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询活跃告警失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		recent, err := s.listRecentEvents(r, allowed, global)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询事件流失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"apps":     rollup(active),
			"active":   active,
			"recent":   recent,
			"groups":   allowed,
			"teamless": s.cfg.TeamlessAlerts,
			// global_view：这个人的告警视图是否**真的**没被团队收窄。
			//
			// PRD 05 #13 把前端的团队筛选去掉了（团队不再是路由单位），但
			// 「去掉筛选 UI」不等于「看到的就是全部」：没有全局 alert:read 的人
			// 仍然只按可见团队过滤。前端若一律写「单值班面 · 不看团队」，
			// 对他就是一句谎 —— 他以为在看全部，实际只看了一个团队。
			//
			// 所以把服务端的结论直接下发，前端照着显示，别自己猜。
			"global_view": global,
		})
	})(w, r)
}

// listActiveAlerts 取每个 fingerprint 的最新一条事件，只保留还是 firing 的。
// DISTINCT ON 是 Postgres 的写法：按 fingerprint 分组、组内按时间倒序取第一条。
func (s *Server) listActiveAlerts(r *http.Request, allowed []string, global bool) ([]AlertView, error) {
	// 没有全局权限、又没有任何可见团队时直接返回空（否则下面的 ANY($1) 会全表匹配）
	if !global && len(allowed) == 0 {
		return []AlertView{}, nil
	}
	// 全局权限不加团队条件 —— 见 handleListAlerts 里的注释
	filter := "WHERE team_name = ANY($1)"
	args := []any{allowed}
	if global {
		filter = ""
		args = nil
	}
	rows, err := s.pool().Query(r.Context(), `
		SELECT fingerprint, rule_name, team_name, value, target, labels, at,
		       app_id, app_service, app_owner, app_tier, rule_id
		FROM (
			SELECT DISTINCT ON (fingerprint)
			       fingerprint, rule_name, team_name, status, value, coalesce(target,'') AS target,
			       labels, to_char(at, 'YYYY-MM-DD HH24:MI:SS') AS at,
			       app_id, app_service, app_owner, app_tier, rule_id
			FROM core_alert_events
			`+filter+`
			ORDER BY fingerprint, at DESC
		) latest
		WHERE status = 'firing'
		ORDER BY at DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AlertView, 0, 8)
	for rows.Next() {
		var a AlertView
		if err := rows.Scan(&a.Fingerprint, &a.RuleName, &a.TeamName, &a.Value, &a.Target, &a.Labels, &a.FiringSince,
			&a.AppID, &a.AppService, &a.AppOwner, &a.AppTier, &a.RuleID); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 补上对应工单：同一个 fingerprint 只可能有一张未关闭的单
	for i := range out {
		_ = s.pool().QueryRow(r.Context(), `
			SELECT id::text, code, status FROM core_tickets
			WHERE alert_fingerprint = $1 AND status <> 'closed' LIMIT 1`, out[i].Fingerprint).
			Scan(&out[i].TicketID, &out[i].TicketCode, &out[i].TicketStatus)
	}
	return out, nil
}

func (s *Server) listRecentEvents(r *http.Request, allowed []string, global bool) ([]AlertEventView, error) {
	if !global && len(allowed) == 0 {
		return []AlertEventView{}, nil
	}
	filter := "WHERE team_name = ANY($1)"
	var args []any = []any{allowed}
	if global {
		filter = ""
		args = nil
	}
	rows, err := s.pool().Query(r.Context(), `
		SELECT fingerprint, rule_name, rule_id, team_name, status, value, coalesce(target,''),
		       to_char(at, 'YYYY-MM-DD HH24:MI:SS'), app_id, app_service
		FROM core_alert_events
		`+filter+`
		ORDER BY at DESC LIMIT 50`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AlertEventView, 0, 16)
	for rows.Next() {
		var e AlertEventView
		if err := rows.Scan(&e.Fingerprint, &e.RuleName, &e.RuleID, &e.TeamName, &e.Status, &e.Value, &e.Target, &e.At,
			&e.AppID, &e.AppService); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// rollup 把逐条告警按应用聚合。没有 app 标签的（老规则、非 K8s 对象）
// 归到 app_id="" 的桶里，页面上显示为「未标记应用」——不隐藏，因为
// 那本身就是需要补标签的信号。
func rollup(active []AlertView) []AppRollup {
	byApp := map[string]*AppRollup{}
	seenSvc := map[string]map[string]bool{}
	seenTk := map[string]map[string]bool{}

	for _, a := range active {
		r, ok := byApp[a.AppID]
		if !ok {
			r = &AppRollup{AppID: a.AppID, Owner: a.AppOwner, Tier: a.AppTier}
			byApp[a.AppID] = r
			seenSvc[a.AppID] = map[string]bool{}
			seenTk[a.AppID] = map[string]bool{}
		}
		r.Firing++
		if a.AppService != "" && !seenSvc[a.AppID][a.AppService] {
			seenSvc[a.AppID][a.AppService] = true
			r.Services = append(r.Services, a.AppService)
		}
		if a.TicketCode != "" && !seenTk[a.AppID][a.TicketCode] {
			seenTk[a.AppID][a.TicketCode] = true
			r.Tickets = append(r.Tickets, a.TicketCode)
		}
	}

	out := make([]AppRollup, 0, len(byApp))
	for _, r := range byApp {
		// 空切片而不是 nil：JSON 里必须是 []，前端会直接读 .length
		if r.Services == nil {
			r.Services = []string{}
		}
		if r.Tickets == nil {
			r.Tickets = []string{}
		}
		out = append(out, *r)
	}
	// 告警多的排前面；同数量时按 app_id 稳定排序
	sort.Slice(out, func(i, j int) bool {
		if out[i].Firing != out[j].Firing {
			return out[i].Firing > out[j].Firing
		}
		return out[i].AppID < out[j].AppID
	})
	return out
}
