package core

// 自愈终态的通知循环。
//
// 为什么要有它：终态是**异步到达**的 —— 值班人按下「批准」时动作才刚开始跑，
// 几十秒到几分钟后才有结论（作业跑完 + 司命验收一段等待）。那个结论落在
// rcad 的 sweep 里，而 rcad 没有通知渠道（那是 cored 的装配，见
// internal/rca/remediation_sweep.go 里 escalateTicket 的注释）。
//
// 所以分工是：rcad 落终态（库里的事实），cored 扫到事实后通知人。
// 这与「谁持有通知渠道谁发」的纪律一致，也避免了两个进程各持一套渠道
// 各发一遍。
//
// 为什么不是 rcad 直接调 cored 的 HTTP 接口：那就把"通知"变成了 rcad 的
// 依赖项 —— cored 重启期间落下的终态会永久丢失（rcad 发不出去的请求没有
// 重试的地方）。走库里的事实 + 扫描，cored 重启后照样补发。
//
// 为什么单独一个 tick 而不是挂进升级扫描：这个集合绝大多数时候是空的
// （一条查询就能扫完），但与升级扫描的失败模式不同 ——
// 而升级扫描每 30 秒一轮、每轮要跑几条聚合子查询，混进去会让
// 「通知晚了几十秒」变成一个没有原因的偶发问题。

import (
	"context"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/notify"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
	"github.com/haobinfei/ops-hub/internal/rca"
)

// remediationNotifyTick 扫描间隔。
//
// 20 秒：终态落库到被人看到之间的延迟主要来自它。自愈本身已经花了几十秒到
// 几分钟（等作业 + 等司命），这里再迟 20 秒不改变任何人的动作；
// 而扫得更勤只是白查库（这个表的终态行几乎永远在落库后的下一次扫描里被清掉）。
const remediationNotifyTick = 20 * time.Second

func (s *Server) startRemediationNotifySweep(ctx context.Context) {
	if s.db == nil || s.rca == nil {
		return
	}
	go func() {
		t := time.NewTicker(remediationNotifyTick)
		defer t.Stop()
		// 启动先跑一轮：cored 重启期间落下的终态要补通知。
		// 不补的话，那些单会永远显示"还没通知过"（remediation_notified_at 为 NULL），
		// 而它们的通知再也不会来。
		s.sweepRemediationNotices(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.sweepRemediationNotices(ctx)
		}
	}()
}

// sweepRemediationNotices 发一轮自愈终态通知。
//
// 全程不返回错误：单条的发送失败只记日志，下一次扫描会重试它
// （remediation_notified_at 还没写，它仍在待通知集合里）。
func (s *Server) sweepRemediationNotices(ctx context.Context) {
	pend, err := s.rca.RemediationPendingNotices(ctx)
	if err != nil {
		logx.Ctx(ctx).Error("扫描自愈终态通知失败", "err", err)
		return
	}
	for _, n := range pend {
		// 单条给独立超时：通知渠道慢（IM webhook 5 秒超时、SMTP 更慢）时
		// 一条卡住不该拖住整轮，后面那些单还等着发。
		nctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		s.notifyRemediation(nctx, n)
		cancel()
	}
}

// notifyRemediation 发一条自愈终态通知，成功后落幂等标记。
//
// 顺序**必须**是先发后标：先标再发的话，发送失败这一轮就永远丢了 ——
// 标记已经写上，下一轮扫不到它，那个结论只在库里躺着。
// 与 quality_alert_sweep 的"先发后落库"是同一条纪律，理由也完全相同。
func (s *Server) notifyRemediation(ctx context.Context, n rca.RemediationNotice) {
	// 作用域分流：工单级提案指向工单（动作记录在那张单的 rca_remediate / 验收事件里）；
	// 实例级提案指向故障实例（结算写回的是整组，指向宿主单会让值班以为只改了那一单）。
	sev := s.severityOfTicket(ctx, n.TicketID)
	url := s.ticketURL(n.TicketID)
	if n.IncidentID != "" {
		sev = s.severityOfGroup(ctx, n.IncidentID)
		url = s.incidentURL(n.IncidentID)
	}
	ev := notify.Event{
		// RootID 传 **finding id** 而不是工单 id，这是刻意的：
		//
		//	① 一条工单可以有多条调查，每条调查各有一份提案 —— 用工单 id
		//	   做键会让同一张单上的第二次自愈被第一次的去重记录挡掉（
		//	   而它们是完全不同的事）。
		//	② 失败的提案可以重新批准（见 rca.ClaimRemediationApproval），
		//	   于是同一条 finding 会有两次 failed。Round 用落终态的时刻
		//	   把两次分开；而 finding id 保证了"另开一条调查"也发得出去。
		//
		// RootID 只进去重键、不进标题（标题用 RootName），所以这里传
		// 一个 UUID 不会印到值班眼前。
		RootID:   n.FindingID,
		RootName: s.remediationRootName(ctx, n),
		Kind:     remediationKind(n.Status),
		Severity: sev,
		At:       n.SettledAt,
		URL:      url,
		Note:     n.Note,
		Round:    remediationRound(n.SettledAt),
	}
	res, err := s.dispatchNotifyResult(ctx, ev)
	if err != nil {
		// 不落标记 → 下一轮重发。需求上宁可重复也不能丢：这条通知说的是
		// "你上次批准的动作没解决问题"，漏掉它等于没人接手。
		logx.Ctx(ctx).Warn("自愈终态通知发送失败，下一轮重试",
			"err", err, "finding", n.FindingID, "status", n.Status)
		return
	}
	// 没有任何接收者（渠道全没配）：**不落标记**。
	//
	// 落标记会把这条通知永久作废 —— 而"渠道没配"是个配置问题，
	// 配上之后这些单应该还能被通知到。与 notifyQuality 里
	// 「Sent=0 且 Skipped=0 视为失败」同一条口径。
	if res.Sent == 0 && res.Skipped == 0 {
		logx.Ctx(ctx).Warn("自愈终态通知没有匹配的接收者（渠道可能未配置），不落已通知标记",
			"finding", n.FindingID, "status", n.Status)
		return
	}
	if err := s.rca.MarkRemediationNotified(ctx, n.FindingID); err != nil {
		logx.Ctx(ctx).Error("落自愈通知标记失败（下一轮会重发）",
			"err", err, "finding", n.FindingID)
	}
}

// remediationKind 把生命周期终态翻成通知类型。
//
// 三个终态**必须**是三条通知、三种文案（见 notify 包里三个 Kind 的注释）：
// 收件人不同（escalated 叫研发）、线上状态不同（是否被动过）、
// 后续动作不同（重批 / 回滚 / 换人接手）。合成一条再带个状态字段的话，
// 这几件事就全部要挤进同一句话里。
//
// default 落到 failed 而不是"未知"：调用方的查询已经用终态白名单过滤过
// （rca.RemediationPendingNotices），走到 default 的只可能是
// 两处清单短暂分叉（比如新加了终态）。那种时候发一条"自愈未完成"
// 并附上原因，比因为认不出状态而**不发**好得多 —— 静默不发等于没人接手。
func remediationKind(status string) notify.Kind {
	switch status {
	case rca.RemediationRolledBack:
		return notify.KindRemediationRolledBack
	case rca.RemediationEscalated:
		return notify.KindRemediationEscalated
	default:
		return notify.KindRemediationFailed
	}
}

// remediationRound 用落终态的时刻做去重轮次。
//
// 为什么是时间戳而不是"第几轮"计数：同一条 finding 的第几次自愈
// 没有任何地方记着（重批只把状态从 failed 改回 approved，
// 不递增任何计数）。时间戳是这里唯一可用的身份，而且它天然满足
// 去重键的两个要求 —— 同一个终态重复扫描时不变（重试幂等）、
// 第二次失败时是新的（发得出去）。
//
// 秒级精度：两次失败之间必然隔着一次完整执行（作业 + 司命验收，
// 至少几十秒），不会撞到同一秒。真撞上了也只是少发一条通知，
// 比"每次扫描都重发"（轰炸）好得多。
func remediationRound(at time.Time) int {
	if at.IsZero() {
		// 落终态时刻缺失时不带轮次：去重键退化成"这条 finding 的这个终态
		// 发过一次"。宁可少发，也不要拼一个 0 进键 —— 那会与
		// 数据质量告警的 Round=0 语义（不带轮次）混在一起，
		// 让"为什么这条没发出去"变成一个需要跨功能推理的问题。
		return 0
	}
	return int(at.Unix())
}

// remediationRootName 通知标题里"这件事是什么"。
//
// 用工单号 + 标题，而不是工单 id：工单号（T-20261215-001）是值班
// 在页面上看到的那个标识，拿一个 UUID 当标题等于让人去对着 URL 猜。
// 查不到工单（被删了、库不可用）时退回"一张工单"——
// 通知仍然发得出去，只是标题不那么具体。绝不能因为查不到标题就不发：
// 这条通知讲的是"你批的动作没解决问题"，比标题重要得多。
func (s *Server) remediationRootName(ctx context.Context, n rca.RemediationNotice) string {
	if s.db == nil {
		return "一张工单"
	}
	// 实例级提案的标题用故障实例的显示名（类别 · 维度）而不是宿主单的号：
	// 一次覆盖整组的自愈在通知里写成「INC-20261221-001」会让人以为只动了那一张单。
	if n.IncidentID != "" {
		var class, anchor string
		var dimsRaw []byte
		if err := s.db.QueryRow(ctx, `
			SELECT COALESCE(anchor_rule_id, ''), COALESCE(anchor_level, ''), dims
			FROM core_incidents WHERE id = $1::uuid`, n.IncidentID).
			Scan(&class, &anchor, &dimsRaw); err != nil {
			logx.Ctx(ctx).Warn("读故障实例标题失败，通知改用通用标题",
				"err", err, "incident", n.IncidentID, "finding", n.FindingID)
			return "一次故障实例自愈"
		}
		if title := s.instanceTitle(ctx, class, anchor, decodeDims(dimsRaw)); title != "" {
			return title
		}
		return "一次故障实例自愈"
	}
	var code, title string
	if err := s.db.QueryRow(ctx,
		`SELECT COALESCE(code,''), COALESCE(title,'') FROM core_tickets WHERE id = $1::uuid`,
		n.TicketID).Scan(&code, &title); err != nil {
		logx.Ctx(ctx).Warn("读工单标题失败，通知改用通用标题",
			"err", err, "ticket", n.TicketID, "finding", n.FindingID)
		return "一张工单"
	}
	title, code = strings.TrimSpace(title), strings.TrimSpace(code)
	switch {
	case title == "" && code == "":
		return "一张工单"
	case title == "":
		return "工单 " + code
	case code == "":
		return title
	default:
		return code + " " + title
	}
}
