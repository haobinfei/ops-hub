package core

// 自愈终态通知的源码级断言。
//
// 为什么需要这一层（与 quality_alert_contract_test.go 同一条理由）：
// 这个项目已经栽过多次「纯函数写了、handler 里根本没接上」——
// 编译通过、单测全绿、页面显示一切正常，而功能**从来没通电**。
//
// 自愈终态通知的接线点比数据质量告警更分散（跨两个进程）：
//
//	rcad 落终态（库里的事实） → cored 扫到 → 发通知 → 落幂等标记
//
// 任何一环断掉，症状都是"自愈失败之后没人知道"，而所有单测都是绿的。
// 本项目还没有真连库/真起 http 的测试，所以到这里为止：
// 断言"关键调用确实出现了"。

import (
	"strings"
	"testing"
)

// TestRemediationNotifySweepIsStarted 断言扫描循环真的挂在 Server.Start 上。
//
// 没有这条：startRemediationNotifySweep 写好了但没人调用 ——
// 编译通过、单测全绿、自愈本身也跑得好好的（终态会落库），
// 而**通知永远不会发**。rcad 那边看起来一切正常，cored 这边什么都不做。
func TestRemediationNotifySweepIsStarted(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "server.go"), "func (s *Server) Start(")
	if !strings.Contains(body, "s.startRemediationNotifySweep(ctx)") {
		t.Error("Server.Start 里必须调用 s.startRemediationNotifySweep(ctx)：\n" +
			"少了它，自愈终态只会静静写进库，值班人永远等不到那条「你批的动作没成」")
	}
}

// TestRemediationSweepReadsPendingFromRCA 断言待通知集合来自 rca 包的口径。
//
// 在 cored 里另写一副 SQL 去挑终态的话，就有了第二份判据 —— 而它必然
// 与 rca 的 RemediationSettled/终态清单漂移。漂移的后果是**静默的**：
// 某个终态在那份 SQL 里被漏掉，它的通知永远不发，而两处代码单看都对。
func TestRemediationSweepReadsPendingFromRCA(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "remediation_notify_sweep.go"),
		"func (s *Server) sweepRemediationNotices(")
	if !strings.Contains(body, "s.rca.RemediationPendingNotices(") {
		t.Error("待通知集合必须来自 s.rca.RemediationPendingNotices —— " +
			"在 cored 里另写一份 SQL 会让终态清单分叉，漏掉的那个终态永远不发通知")
	}
	if strings.Contains(body, "SELECT ") {
		t.Error("sweepRemediationNotices 里不该有裸 SQL：终态口径只能有一处")
	}
}

// TestRemediationNotifyMarksAfterSending 断言"先发后标"的顺序。
//
// 反过来（先标再发）一旦发送失败，这一轮就永远丢了：
// 标记已经写上，下一轮扫不到它，那个结论只在库里躺着。
// 这个 bug 在生产上的表现是"偶尔漏一条通知" —— 没有日志痕迹，查不出来。
func TestRemediationNotifyMarksAfterSending(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "remediation_notify_sweep.go"),
		"func (s *Server) notifyRemediation(")
	sendAt := strings.Index(body, "s.dispatchNotifyResult(")
	markAt := strings.Index(body, "MarkRemediationNotified(")
	if sendAt < 0 || markAt < 0 {
		t.Fatalf("找不到 dispatchNotifyResult(%d) / MarkRemediationNotified(%d)", sendAt, markAt)
	}
	if sendAt > markAt {
		t.Error("必须先发通知、成功后才落幂等标记：反过来一旦发送失败这一轮就永远丢了\n" +
			"（标记已写上，下一轮扫不到它）")
	}
}

// TestRemediationNotifyDoesNotMarkWhenNobodyReceived 断言"没有接收者时**不落标记**"。
//
// 渠道没配（本地/灰度期）时 Sent=0 且 Skipped=0。这种情况落标记会把这条
// 通知**永久作废** —— 而"渠道没配"是个配置问题，配上之后这些单本该还能
// 被通知到。与 notifyQuality 里「Sent=0 且 Skipped=0 视为失败」同一口径。
//
// 这条也是"看起来做完了"的典型：代码路径完整、日志也有，但
// 一旦在渠道配好之前跑过一轮，那些单就永远收不到通知了。
func TestRemediationNotifyDoesNotMarkWhenNobodyReceived(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "remediation_notify_sweep.go"),
		"func (s *Server) notifyRemediation(")
	// 必须同时判 Sent 与 Skipped 两个都为 0，且这个分支要在落标记之前 return。
	guard := strings.Index(body, "res.Sent == 0 && res.Skipped == 0")
	markAt := strings.Index(body, "MarkRemediationNotified(")
	if guard < 0 {
		t.Error("notifyRemediation 必须显式处理「没有任何接收者」的情况（Sent==0 && Skipped==0）：\n" +
			"否则渠道未配置时会把待通知的单永久作废")
	}
	if guard > markAt {
		t.Error("「没有接收者」的判断必须在落标记**之前**，否则那条单已经被作废了")
	}
}

// TestRemediationNotifyTargetsScopedPage 断言之三终态的通知入口按作用域指向正确页面。
//
// 工单级提案指向工单：动作记录、失败原因、验收证据、回滚说明全在那张单的处理记录里；
// 指向实例页的话，值班看到的是告警与症状，看不到「平台对我的单做了什么」。
// 实例级提案（n.IncidentID 非空）指向故障实例：结算写回的是整组，
// 指向宿主单会让人以为只有那一张单被改了。
func TestRemediationNotifyTargetsScopedPage(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "remediation_notify_sweep.go"),
		"func (s *Server) notifyRemediation(")
	if !strings.Contains(body, "s.ticketURL(") {
		t.Error("工单级自愈终态通知的链接必须指向工单（动作与验收记录都在那里）")
	}
	if !strings.Contains(body, "s.incidentURL(") || !strings.Contains(body, "n.IncidentID") {
		t.Error("实例级自愈终态通知必须按 n.IncidentID 分流指向故障实例页")
	}
}

// TestRemediationNotifyUsesFindingIDAsRootID 断言行号用 finding id 做去重根。
//
// 用工单 id 的话：
//
//	① 一条工单可以有多条调查，每条各有一份提案 —— 第二次自愈会被第一次的
//	   去重记录挡掉，而它们是完全不同的事；
//	② 失败的提案可以重新批准，同一条 finding 会有两次 failed，
//	   靠 Round（落终态时刻）把两次分开。
func TestRemediationNotifyUsesFindingIDAsRootID(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "remediation_notify_sweep.go"),
		"func (s *Server) notifyRemediation(")
	if !strings.Contains(body, "RootID:   n.FindingID") && !strings.Contains(body, "RootID: n.FindingID") {
		t.Error("RootID 必须是 finding id：用工单 id 会让同一张单上的第二次自愈" +
			"被第一个的去重记录挡掉")
	}
	if !strings.Contains(body, "Round:") {
		t.Error("必须带 Round（落终态时刻）：同一条 finding 可以被重批后再次失败，" +
			"两次都该通知，而它们之间只有时间戳是可用的身份")
	}
}

// TestRemediationRoundIsSecondPrecision 断言轮次用秒级时间戳而不是"第几次"。
//
// 没有任何地方记着"这是这条 finding 的第几次自愈"（重批只把状态从 failed
// 改回 approved，不递增计数）。用别的数（比如 0、1 常量）会让第二次失败
// 的键与第一次相同 → 被静默挡掉，而那正是"改了之后没有任何反应"的形态。
func TestRemediationRoundIsUnixTimestamp(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "remediation_notify_sweep.go"),
		"func remediationRound(")
	if !strings.Contains(body, "at.Unix()") {
		t.Error("轮次必须是落终态时刻的 unix 秒 —— 同一个终态重复扫描时不变（重试幂等）、" +
			"第二次失败时是新的（发得出去）")
	}
	if !strings.Contains(body, "at.IsZero()") {
		t.Error("落终态时刻缺失时必须显式返回 0（不带轮次），" +
			"不能拼一个假的时间戳进键")
	}
}
