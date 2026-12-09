package core

// 概览页的聚合数字。
//
// 之前 Home.vue 是硬编码的示例（「活跃告警 3 · 今日作业 12 · 灰度中 1」），
// 审批下线后还带着「待我处理」——页面上没有一个数字是真的。
//
// 这里一次返回三个域的真实计数。按能力分别返回：没有 alert:read 的人
// 拿不到告警数字（而不是拿到 0，0 会被读成「没有告警」而不是「无权看」）。
// 前端据此决定展示「无权限」还是数值。

import (
	"net/http"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		out := map[string]any{"generated_at": time.Now()}

		// 告警：正在 firing 的条数 + 涉及几个应用。
		if id.Can(authz.AlertRead) {
			allowed, err := s.visibleGroups(r, id, authz.AlertRead)
			if err != nil {
				logx.Ctx(r.Context()).Error("概览：计算可见团队失败", "err", err)
			} else if active, err := s.listActiveAlerts(r, allowed, id.Can(authz.AlertRead)); err != nil {
				logx.Ctx(r.Context()).Error("概览：查询活跃告警失败", "err", err)
			} else {
				apps := map[string]struct{}{}
				for _, a := range active {
					key := a.AppID
					if key == "" {
						key = a.AppService
					}
					if key == "" {
						key = a.Fingerprint // 没打 app 标签的规则，按告警本身算一个
					}
					apps[key] = struct{}{}
				}
				// 首页只放前 3 条，避免概览变成第二个告警页
				top := active
				if len(top) > 3 {
					top = top[:3]
				}
				out["alerts"] = map[string]any{
					"firing": len(active), "apps": len(apps), "active": top,
				}
			}
		}

		// 工单：待处理 / 处理中 / 分给我且未关闭。
		if id.Can(authz.TicketRead) {
			allowed, err := s.visibleGroups(r, id, authz.TicketRead)
			if err != nil {
				logx.Ctx(r.Context()).Error("概览：计算可见团队失败", "err", err)
			} else {
				open, e1 := s.tickets.CountVisible(r.Context(), allowed, "open")
				prog, e2 := s.tickets.CountVisible(r.Context(), allowed, "in_progress")
				mine, e3 := s.tickets.CountAssignedOpen(r.Context(), allowed, id.Email)
				if e1 != nil || e2 != nil || e3 != nil {
					logx.Ctx(r.Context()).Infof("概览：统计工单失败 open=%v prog=%v mine=%v", e1, e2, e3)
				} else {
					out["tickets"] = map[string]any{
						"open": open, "in_progress": prog, "assigned_to_me": mine,
					}
				}
			}
		}

		// 作业：今天发起多少、结果分布、还有多少在排队或执行。
		// 「今天」按东八区算：DB 默认 UTC，直接用 current_date 会把 8 点前
		// 的作业算到昨天。
		if id.Can(authz.JobRead) {
			var total, ok, failed, running int
			err := s.db.QueryRow(r.Context(), `
				SELECT count(*),
				       count(*) FILTER (WHERE state = 'succeeded'),
				       count(*) FILTER (WHERE state = 'failed'),
				       count(*) FILTER (WHERE state IN ('pending', 'pending_approval', 'running'))
				FROM core_job_runs
				WHERE created_at >= date_trunc('day', now() AT TIME ZONE 'Asia/Shanghai') AT TIME ZONE 'Asia/Shanghai'`).
				Scan(&total, &ok, &failed, &running)
			if err != nil {
				logx.Ctx(r.Context()).Error("概览：统计作业失败", "err", err)
			} else {
				out["jobs"] = map[string]any{
					"today": total, "succeeded": ok, "failed": failed, "active": running,
				}
			}
		}

		writeJSON(w, http.StatusOK, out)
	})(w, r)
}
