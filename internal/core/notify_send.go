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
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/notify"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// onIncidentEvent 是 ticket 归属回调的实现（见 ticket.IncidentHook）。
//
// 只对**新建**发通知：续报并入同一实例时不重复叫人 ——
// 这正是"10 个 app 依赖一个 DB、每个 app 再加两条规则"仍只叫一次的实现点。
func (s *Server) onIncidentEvent(ctx context.Context, e ticket.IncidentEvent) {
	if !e.Created {
		return
	}
	s.notifyFiring(ctx, e.IncidentID, e.Title, e.Class, e.Severity)
}

// notifyFiring 在新建故障实例后发通知。
func (s *Server) notifyFiring(ctx context.Context, rootID, rootName, class, severity string) {
	if severity == "" {
		severity = s.severityOfGroup(ctx, rootID)
	}
	ev := notify.Event{
		RootID: rootID, RootName: rootName, Kind: notify.KindFiring,
		Severity: severity, Category: class, At: time.Now(),
		URL: s.incidentURL(rootID),
	}
	// 受影响清单在新建这一刻还不知道（症状是陆续到的），
	// 先带空；后续新症状到达时由 update 事件补齐。
	s.dispatchNotify(ctx, ev)
}

// notifyAffected 在实例新增受影响方时发 update（只通知增量）。
func (s *Server) notifyAffected(ctx context.Context, rootID, rootName, class string, apps []notify.Affected) {
	if len(apps) == 0 {
		return
	}
	ev := notify.Event{
		RootID: rootID, RootName: rootName, Kind: notify.KindUpdate,
		Severity: s.severityOfGroup(ctx, ""), Category: class, At: time.Now(),
		URL: s.incidentURL(rootID), Affected: apps, NewAffected: apps,
	}
	s.dispatchNotify(ctx, ev)
}

// notifyEscalated 在运维超时未确认时发升级（研发介入）。
func (s *Server) notifyEscalated(ctx context.Context, rootID, rootName, class string, affected []notify.Affected) {
	ev := notify.Event{
		RootID: rootID, RootName: rootName, Kind: notify.KindEscalated,
		Severity: s.severityOfGroup(ctx, ""), Category: class, At: time.Now(),
		URL: s.incidentURL(rootID), Affected: affected,
	}
	s.dispatchNotify(ctx, ev)
}

// notifyResolved 在实例关闭时发恢复。
func (s *Server) notifyResolved(ctx context.Context, rootID, rootName, class string, affected []notify.Affected) {
	ev := notify.Event{
		RootID: rootID, RootName: rootName, Kind: notify.KindResolved,
		Severity: s.severityOfGroup(ctx, ""), Category: class, At: time.Now(),
		URL: s.incidentURL(rootID), Affected: affected,
	}
	s.dispatchNotify(ctx, ev)
}

// dispatchNotify 是唯一出口。接收者只有两个面：一线值班与研发。
func (s *Server) dispatchNotify(ctx context.Context, ev notify.Event) {
	if s.notifier == nil {
		return
	}
	// 两个面各有自己的群：升级消息必须发进研发群，发进运维群等于没发生。
	recips := []notify.Recipient{
		{ID: "ops-oncall", Role: notify.RoleOncall, Address: s.oncallWebhook,
			Channels: []notify.Channel{notify.ChannelIM, notify.ChannelEmail}},
		{ID: "dev-group", Role: notify.RoleDev, Address: s.devWebhook,
			Channels: []notify.Channel{notify.ChannelIM}},
	}
	res, err := s.notifier.Dispatch(ctx, ev, recips)
	if err != nil {
		// 通知失败只记日志，不影响主流程 —— 建单/合并已经提交了
		logx.Ctx(ctx).Error("发送通知失败", "err", err, "incident", ev.RootID, "kind", ev.Kind)
		return
	}
	logx.Ctx(ctx).Info("通知已处理", "incident", ev.RootID, "kind", ev.Kind,
		"sent", res.Sent, "skipped", res.Skipped)
}

// incidentURL 拼故障实例详情页链接。没配 base URL 就返回空 ——
// 通知模板在 URL 为空时不放按钮（别给一个点不动的按钮）。
func (s *Server) incidentURL(id string) string {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.NotifyBaseURL), "/")
	if base == "" || id == "" {
		return ""
	}
	return base + "/incidents/" + id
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
