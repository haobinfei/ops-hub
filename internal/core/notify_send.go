package core

// 通知发送的编排：把"发生了什么"翻成通知事件，交给分发器。
//
// 谁被叫、叫几次由 notify.Dispatcher 决定（见 E3 口径）；这里只负责：
//   ① 把 incident 的事实拼成 Event（含严重度、类别、受影响清单、详情链接）
//   ② 找出接收者（一线值班 = 一个 IM 群；研发 = 另一个群）
//   ③ 发送失败不能阻断建单 —— 通知是"锦上添花"，建单才是主流程
//
// 接收者用"群"而不是"人"：告警层没有团队概念后，一线只有一个值班面，
// 研发按升级通知。这不是简化，而是与 PRD §0 #9 一致的模型。

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/notify"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// onIncidentEvent 是 ticket 归属回调的实现（见 ticket.IncidentHook）。
//
// ADR 0002 Q3 取消「只发父、抑制子」：父与子各自按状态转换通知，
// 降噪靠把同一实例内的成员合并成一条通知，不靠不发。
//
// 五类必发：
//
//	首次触发  实例新建（Created）→ KindFiring
//	成员增加  并入既有实例（!Created）→ 不叫人（同轮内合并；锚点升级另发 AnchorUp）
//	全部恢复  由 sweep 按事实判定（见 notify_sweep.go）
//	恢复后复发 同键在时间窗内有过 resolved 的旧组 → 新建的一组 Recur=true，
//	           Round 已 +1 → 仍发 KindFiring，但文案注明「复发」
//	孤立告警  ParentIDs==0 && ChildIDs==0 照发（本来就是一条通知单位）
//
// 去重键带 Round（代际）：同一轮内重试幂等，跨轮必发（ADR 0001 障碍 1）。
func (s *Server) onIncidentEvent(ctx context.Context, e ticket.IncidentEvent) {
	// 代际：Round 来自 core_incidents.round（复发时新组 +1）。它进去重键。
	round := e.Round
	if round <= 0 {
		round = 1
	}
	if !e.Created {
		// 并入既有实例：不重复叫人（"10 个 app 只叫一次"靠的就是这一行）。
		// 唯一值得单独通知的是**锚点升级**（US-103/US-304）。
		if e.AnchorUp {
			s.noteAnchorUp(ctx, e)
		}
		// 说明：KindUpdate（成员增加）**不在这里发**，走独立的 sweep
		// （sweepScopeUpdates，见 notify_sweep.go）：这个钩子在建单之前触发，
		// 此刻新告警的工单还没落库，比「受影响应用」的差集永远比不出新增。
		// 节流基线在 core_incidents.last_notified_apps（0061）。
		return
	}
	// 新建实例（含复发）：一律叫人。子实例不再被父抑制（ADR 0002 Q3）。
	if !e.IsResource && len(e.ParentIDs) > 0 {
		// 留痕：它现在由自己通知，不再依赖父的聚合通知。
		logx.Ctx(ctx).Info("症状实例按 ADR 0002 Q3 单独通知（父子不再互相抑制）",
			"incident", e.IncidentID, "parents", len(e.ParentIDs), "rule_id", e.RuleID)
	}
	s.notifyFiringR(ctx, e.IncidentID, e.Title, e.RuleID, e.Severity, e.ChildIDs, round, e.Recur)
}

// noteAnchorUp 处理锚点升级：时间线留痕 + 通知当前值班面（US-103 / US-304）。
//
// PRD 02 的 US-304 原文是「锚点升级（换 owner）通知**新老双方**」。
// 但 §0 #9 已经把告警层的团队/owner 路由去掉了（一线只有一个值班面，
// owner 只用于展示），所以"新老双方各发一条"在模型里没有落点 ——
// 用户 2026-12-10 拍板的落地方式是：**通知当前值班面 + 留痕**，
// 通知正文里带"由 X 升为 Y"，让值班一眼看出负责人该找谁。
//
// 为什么不硬造一张 owner → 通知地址的表：那正是 §0 #9 否掉的东西
// （team 仅保留为展示与权限，不参与通知路由）。造出来会立刻产生第二套
// 路由判据，而两套判据一定漂移 —— 然后"为什么研发群和运维群收到的
// 负责人不一样"就成了没人能回答的问题。
func (s *Server) noteAnchorUp(ctx context.Context, e ticket.IncidentEvent) {
	from := s.ruleNameOrID(ctx, e.AnchorFrom)
	to := s.ruleNameOrID(ctx, e.AnchorTo)
	if from == "" {
		from = e.AnchorFrom
	}
	if to == "" {
		to = e.AnchorTo
	}

	// ① 时间线留痕。**先留痕再通知**：通知可能因为渠道没配而静默不发，
	// 而"锚点什么时候因为什么升的"是事后复盘的唯一依据（US-103 明确要求）。
	// 顺序反过来的话，没配渠道的环境里这条信息就永远不存在了。
	body := fmt.Sprintf("锚点由「%s」升级为「%s」。依据：该规则在规则级因果图上位于原锚点的上游，"+
		"且有同维度的下游症状在响（US-103）。锚点只上移不回落。", from, to)
	if err := s.tickets.IncidentSystemEvent(ctx, e.IncidentID, "comment", body); err != nil {
		logx.Ctx(ctx).Warn("锚点升级留痕失败", "err", err, "incident", e.IncidentID)
	}

	// ② 通知当前值班面。
	s.dispatchNotify(ctx, notify.Event{
		RootID: e.IncidentID, RootName: e.Title, Kind: notify.KindAnchorUp,
		Severity: e.Severity, Category: s.ruleNameOrID(ctx, e.RuleID), At: time.Now(),
		URL:  s.incidentURL(e.IncidentID),
		Note: "由「" + from + "」升级为「" + to + "」",
	})
}

// notifyFiringR 在新建故障实例后发通知，带代际号与「是否复发」。
//
// childIDs 只在共享资源实例（父）上有值：父自己可能一张工单都没有
// （DB 告警建的是资源实例，工的归属看告警分诊），所以它的受影响清单
// 必须从**子实例的工单**里来，而不是自己的。
//
// Round 进通知去重键（ADR 0001 障碍 1）：同一轮重试幂等、跨轮必发。
// Recur 决定文案：复发必须说「复发」，否则人以为是另一起新事故（ADR 0001 §2）。
func (s *Server) notifyFiringR(ctx context.Context, rootID, rootName, ruleID, severity string,
	childIDs []string, round int, recur bool) {
	if round <= 0 {
		round = 1
	}
	if severity == "" {
		severity = s.severityOfGroup(ctx, rootID)
	}
	ev := notify.Event{
		RootID: rootID, RootName: rootName, Kind: notify.KindFiring,
		Severity: severity, Category: s.ruleNameOrID(ctx, ruleID), At: time.Now(),
		URL: s.incidentURL(rootID), Round: round,
	}
	if recur {
		// 复发：新代际，文案必须区分「事情又回来了」与「新故障」。
		// Round 已 +1，去重键跨轮不同 → 一定会发出去。
		ev.RootName = "【复发】" + rootName
		ev.Note = fmt.Sprintf("该故障已恢复过、现在又复发（第 %d 轮）；上次没有真正修好。", round)
	}
	if apps := s.affectedAppsOf(ctx, childIDs); len(apps) > 0 {
		ev.Affected = apps
		ev.NewAffected = apps
	}
	s.dispatchNotify(ctx, ev)
}

// affectedAppsOf 取一组实例下的受影响应用（子实例的工单聚合）。
//
// 与 affectedApps 分开是因为入口不同：那个按单个实例查（升级通知用），
// 这个按一组实例查（父的 firing 通知用）。SQL 是同一条口径。
func (s *Server) affectedAppsOf(ctx context.Context, incidentIDs []string) []notify.Affected {
	if len(incidentIDs) == 0 || s.db == nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT COALESCE(NULLIF(t.app_service,''), NULLIF(t.app_id,''), '未知'),
		       COALESCE(t.app_owner, '')
		FROM core_tickets t
		WHERE t.incident_id = ANY($1::uuid[])
		ORDER BY 1`, incidentIDs)
	if err != nil {
		logx.Ctx(ctx).Warn("读取子实例受影响应用失败，通知将不带清单", "err", err,
			"children", len(incidentIDs))
		return nil
	}
	defer rows.Close()
	var out []notify.Affected
	for rows.Next() {
		var a notify.Affected
		if err := rows.Scan(&a.App, &a.Owner); err != nil {
			return out
		}
		out = append(out, a)
	}
	return out
}

// notifyEscalated 在运维超时未确认时发升级（研发介入）。
func (s *Server) notifyEscalated(ctx context.Context, rootID, rootName, ruleID string, affected []notify.Affected) {
	ev := notify.Event{
		RootID: rootID, RootName: rootName, Kind: notify.KindEscalated,
		Severity: s.severityOfGroup(ctx, ""), Category: s.ruleNameOrID(ctx, ruleID), At: time.Now(),
		URL: s.incidentURL(rootID), Affected: affected,
	}
	s.dispatchNotify(ctx, ev)
}

// notifyResolvedR 发恢复通知，带代际与「仍在告警的应用」两批。
//
// 由 sweepFactEnd 调用（实例**事实结束**时发，不挂在关闭上：现象消失 resolved 与
// 人收工 closed 是两个时刻，ADR 0001 全篇就是这个前提）。
// 父恢复而子仍在响（ADR 0001 §1.2）：Affected = 已随之恢复的、NewAffected =
// 仍在告警的 —— 让正文能分两批说清（dispatcher 的 KindResolved 分支读 NewAffected）。
func (s *Server) notifyResolvedR(ctx context.Context, rootID, rootName, ruleID string,
	round int, stillFiring []notify.Affected) {
	if round <= 0 {
		round = 1
	}
	all, _ := s.affectedApps(ctx, rootID)
	var recovered []notify.Affected
	for _, a := range all {
		still := false
		for _, f := range stillFiring {
			if f.App == a.App {
				still = true
				break
			}
		}
		if !still {
			recovered = append(recovered, a)
		}
	}
	ev := notify.Event{
		RootID: rootID, RootName: rootName, Kind: notify.KindResolved,
		Severity: s.severityOfGroup(ctx, rootID), Category: s.ruleNameOrID(ctx, ruleID), At: time.Now(),
		URL: s.incidentURL(rootID), Round: round,
		Affected: recovered, NewAffected: stillFiring,
	}
	s.dispatchNotify(ctx, ev)
}

// notifyClaimRequest 在订阅者「申请接手」时通知**当班运维**（US-302）。
//
// 这是唯一一条 研发 → 运维 的通知。它的接收面是 RoleOncall，
// 与其它事件相反 —— Dispatch 里 allowPhone=false（申请不是火警，不该打电话）。
//
// 收件人是工单而不是实例：申请针对的是一张具体的单，运维要处理的就是它，
// 所以 URL 直接指向工单（RootID 传工单 id，RootName 用工单号/标题）。
func (s *Server) notifyClaimRequest(ctx context.Context, ticketID, code, title, actor string) {
	name := strings.TrimSpace(title)
	if name == "" {
		name = "工单 " + code
	} else if code != "" {
		name = code + " " + name
	}
	ev := notify.Event{
		RootID: ticketID, RootName: name, Kind: notify.KindClaimRequest,
		Severity: s.severityOfTicket(ctx, ticketID), At: time.Now(),
		URL: s.ticketURL(ticketID), Actor: actor,
	}
	s.dispatchNotify(ctx, ev)
}

// severityOfTicket 取单张工单的严重度（申请接手消息用它着色）。
// 查不到就返回空 —— 通知按默认颜色发，不能因为"查不到严重度"就 panic 或漏发。
func (s *Server) severityOfTicket(ctx context.Context, ticketID string) string {
	if ticketID == "" || s.db == nil {
		return ""
	}
	var sev string
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(severity, '') FROM core_tickets WHERE id = $1::uuid`, ticketID).Scan(&sev); err != nil {
		return ""
	}
	return strings.TrimSpace(sev)
}

// dispatchNotify 是唯一出口。接收者 = 当班人（值班表）+ 群兜底。
//
// 为什么两套一起用：值班表告诉你"现在是谁在班"（问责对象、升级点名），
// 群 webhook 是**兜底** —— 值班表没排、排错了、或者某个人只有邮箱没有 IM 时，
// 群仍然收得到，不会出现"没人被叫"的静默失效。
//
// 去重键是 (incident, 接收者, 渠道, 事件类型)，接收者从"群 id"变成"人"之后
// 粒度更细：同一故障里当班人 A 收到邮件、群收到 IM，是两条，都该发。
// 但**同一时刻只有一个人当班**，所以次数不会随人数膨胀 —— 这正是值班表
// 不破坏"10 个 app 只叫一次"的原因（见 dispatcher_test 的次数断言）。
func (s *Server) dispatchNotify(ctx context.Context, ev notify.Event) {
	if _, err := s.dispatchNotifyResult(ctx, ev); err != nil {
		// 通知失败只记日志，不影响主流程 —— 建单/合并已经提交了。
		// 这里**不再**记一遍：dispatchNotifyResult 已经记过了。
		return
	}
}

// dispatchNotifyResult 与 dispatchNotify 同一条通路，但把分发结果交回调用方。
//
// 为什么需要这个变体：自愈终态通知要按"到底有没有人收到"决定是否落
// 幂等标记（remediation_notified_at）。渠道没配时 Sent=0/Skipped=0 ——
// 那种情况下落标记会把这条通知永久作废，而"渠道没配"是配置问题，
// 配上之后这些单本该还能被通知到。
//
// 不走这个变体的调用方（firing/update/escalated/resolved 等）不需要，
// 因为那些通知的"同一件事"还会被下一次事件重新触发（告警还在响、
// 实例状态还会再变），漏一条不影响闭环。
func (s *Server) dispatchNotifyResult(ctx context.Context, ev notify.Event) (notify.Result, error) {
	var zero notify.Result
	if s.notifier == nil {
		// 没有渠道实现（本地开发）：返回零值且不报错 —— 调用方据此
		// 走"没人收到"分支，这与真实情况的区别只是原因不同（一个是没配
		// 渠道、一个是没配实现），处置都是"别落标记"。
		return zero, nil
	}
	recips := s.notifyRecipients(ctx)
	res, err := s.notifier.Dispatch(ctx, ev, recips)
	if err != nil {
		logx.Ctx(ctx).Error("发送通知失败", "err", err, "root", ev.RootID, "kind", ev.Kind)
		return zero, err
	}
	logx.Ctx(ctx).Info("通知已处理", "root", ev.RootID, "kind", ev.Kind,
		"sent", res.Sent, "skipped", res.Skipped, "recipients", len(recips))
	return res, nil
}

// notifyRecipients 组装接收者：一线 = 当班人 + 运维群；研发升级 = 当班研发 + 研发群。
//
// 群始终在列表里（兜底）；当班人有独立地址时按人发一条。person 自己的渠道
// 优先用它配的 im_webhook，没配则退到群 webhook（Address 留空 = 用渠道默认）。
func (s *Server) notifyRecipients(ctx context.Context) []notify.Recipient {
	recips := []notify.Recipient{
		// 群兜底：无论有没有排班，群都收得到（避免"值班表还没排"时无人被叫）
		{ID: "ops-oncall", Role: notify.RoleOncall, Address: s.oncallWebhook,
			Channels: []notify.Channel{notify.ChannelIM, notify.ChannelEmail}},
		{ID: "dev-group", Role: notify.RoleDev, Address: s.devWebhook,
			Channels: []notify.Channel{notify.ChannelIM}},
	}
	// 当班人：从值班表取此刻在班的人。解析不到（没排班/库不可用）时为空，
	// 上面两个群兜底仍然生效。
	for _, role := range []notify.Role{notify.RoleOncall, notify.RoleDev} {
		for _, sh := range s.onDutyShifts(ctx, string(role)) {
			chans := make([]notify.Channel, 0, 3)
			if sh.IMWebhook != "" {
				chans = append(chans, notify.ChannelIM)
			}
			if sh.Email != "" {
				chans = append(chans, notify.ChannelEmail)
			}
			if sh.Phone != "" && role == notify.RoleOncall {
				// 电话只打一线值班（研发只收 IM，与 PRD E3 口径一致）
				chans = append(chans, notify.ChannelPhone)
			}
			if len(chans) == 0 {
				continue
			}
			// 人名进 ID：这是"叫到具体的人"的标识，也进去重键 —— 换班后
			// 新当班人会重新收到，而不是被上一位的去重记录挡掉。
			recips = append(recips, notify.Recipient{
				ID: "oncall:" + sh.Person, Role: role, Address: sh.IMWebhook,
				Channels: chans,
			})
		}
	}
	return recips
}

// incidentURL 拼故障实例详情页链接。没配 base URL 就返回空 ——
// 通知模板在 URL 为空时不放按钮（别给一个点不动的按钮）。
//
// ⚠️ 前端是 **hash 路由**（`createWebHashHistory`），而且实例列表页在
// `/alert/incidents` 子页下（实例详情的抽屉由页面打开，没有独立路由）。
// 所以路径必须是 `/#/alert/incidents?inc=<id>`：
//
//   - 少了 `#` 或写错段名（如 "/incidents/<id>"），nginx 的 try_files 会
//     回 index.html，Vue Router 拿到的路径匹配不上任何路由 → 落进
//     catch-all 重定向回「概览」。用户在飞书里点「查看故障实例」，
//     打开的是首页 —— 通知的入口等于没做。
//   - `?inc=` 让页面自动把那一条实例的抽屉打开；不带的话要人在列表里自己找。
func (s *Server) incidentURL(id string) string {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.NotifyBaseURL), "/")
	if base == "" || id == "" {
		return ""
	}
	return base + "/#/alert/incidents?inc=" + url.QueryEscape(id)
}

// ticketURL 拼工单详情页链接。同 incidentURL：没配 base 就返回空，
// 让模板决定不放按钮，而不是给一个 "/tickets/xxx" 在 IM 里点不开。
//
// 段名是 `/ticket/`（路由表里 `pattern: '/ticket/:id?'`），不是 `/tickets/`。
func (s *Server) ticketURL(id string) string {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.NotifyBaseURL), "/")
	if base == "" || id == "" {
		return ""
	}
	return base + "/#/ticket/" + url.PathEscape(id)
}

// severityOfGroup 取故障实例的严重度：取该实例下工单里最高的那个。
//
// 为什么看工单而不是看 incident：严重度是**工单的属性**（规则作者配的），
// incident 只聚合。取最高的理由：一次故障里有一条 S1 就该叫醒人，
// 不能被同实例里的 S3 平均掉。
func (s *Server) severityOfGroup(ctx context.Context, incidentID string) string {
	// db 为空（单测、或降级启动）时返回空 —— 通知按默认颜色发，
	// 不能因为"查不到严重度"就让通知流程 panic。
	if incidentID == "" || s.db == nil {
		return ""
	}
	var sev string
	err := s.db.QueryRow(ctx, `
		SELECT COALESCE(MIN(severity), '') FROM core_tickets
		WHERE incident_id = $1::uuid AND status IN ('open', 'in_progress')`, incidentID).Scan(&sev)
	if err != nil {
		return ""
	}
	// S1 < S2 < S3 字典序恰好等于严重度序（都是 "S"+数字），MIN 就是最高级。
	// 不这么写的代价是维护一张映射表，而它只在这里用一次。
	return strings.TrimSpace(sev)
}
