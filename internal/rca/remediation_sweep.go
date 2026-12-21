package rca

// remediation_sweep.go 是自愈的**推进器**：等作业跑完 → 叫司命验收 → 按结论落地。
//
// 为什么由 rcad 而不是 cored 做这一步：验收里有一次最长几十秒的等待
// （司命要 sleep 后再查指标），而 cored 是 API 进程 —— 把这种等待放进去
// 就会占住一个请求协程，跟当初把 RCA 拆出 cored 的理由是同一个。
// cored 只负责「人审批」这个瞬间的动作（建作业、入队），后续推进全在 rcad。
//
// 每个中间态的超时兜底是**必须**的：司命不可用、作业的 agent 永远不回来、
// cored 建了作业但 run 被删掉 —— 这些都会让一条记录停在 executing 永不收口。
// 停在中间的后果比失败更糟：页面显示「执行中」，值班人会一直等一个
// 已经不会再发生的动作，而这期间没人去处理故障。

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// 三段等待的上限。分开定是因为三种「卡住」的原因完全不同：
//
//	approve→execute  建作业失败。这是本地逻辑，30 秒绰绰有余。
//	execute          作业跑完的时间。给它 15 分钟：滚动重启 + 逐台执行 +
//	                 agent 长轮询（≤25s）都算进去。超过就不是「慢」，
//	                 是 agent 掉线或作业卡死。
//	verify           司命自己的等待（默认 60s）+ 模型调用。给 5 分钟。
const (
	remediationStuckPending   = 30 * time.Second
	remediationStuckExecuting = 15 * time.Minute
	remediationStuckVerifying = 5 * time.Minute
)

// startRemediationSweep 启动自愈推进循环。
//
// Enabled() 为 false（未配服务地址）时直接返回：自愈提案本来就不会产生
// （没有引擎就没有神农），跑这个循环只是空转。
func (s *Service) startRemediationSweep(ctx context.Context) {
	if !s.Enabled() {
		return
	}
	go func() {
		t := time.NewTicker(remediationSweepTick)
		defer t.Stop()
		// 启动先跑一轮：重启期间到终态的作业要补上验收。
		// rcad 重启打断的正是「作业已经跑完、还在等验收」的那批 ——
		// 不补这一轮，那些单会一直显示「执行中」。
		s.sweepRemediation(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.sweepRemediation(ctx)
		}
	}()
}

// remediationSweepTick 扫描间隔。5 秒与主 worker 一致：作业到终态到验收
// 之间的延迟主要来自这个间隔，再长就会让「自愈完成」看起来比实际慢了一截。
const remediationSweepTick = 5 * time.Second

// sweepRemediation 推进一步所有中间态的自愈记录。全程不返回错误：
// 单条的失败写进它自己的记录，不该影响其它单。
func (s *Service) sweepRemediation(ctx context.Context) {
	cands, err := s.RemediationDue(ctx)
	if err != nil {
		logx.Ctx(ctx).Error("扫描自愈记录失败", "err", err)
		return
	}
	for _, c := range cands {
		// 每条给独立超时：一条记录卡在某个外部调用上不该拖住整轮。
		rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		s.advance(rctx, c)
		cancel()
	}
}

// advance 按状态推进一条记录。
func (s *Service) advance(ctx context.Context, c RemediationCandidate) {
	f := c.Finding
	switch c.Status {
	case RemediationApproved:
		// cored 建作业失败或在建的过程中崩了。approved 是个极短的中间态，
		// 超过 30 秒还在就只能是我们自己没收口 —— 收成 failed 让人能看到。
		if sinceApproved(f) > remediationStuckPending {
			s.settleFailed(ctx, f, "审批已通过但作业始终没有建起来"+
				"（cored 可能在入队后重启）。请在作业页确认没有遗留的运行，然后重新分析这张单")
		}
	case RemediationExecuting:
		s.advanceExecuting(ctx, c, f)
	case RemediationVerifying:
		if sinceApproved(f) > remediationStuckExecuting+remediationStuckVerifying {
			s.settleFailed(ctx, f, "自愈验收长时间没有回执（司命可能不可用）。"+
				"请人工确认当前指标状态，必要时按提案里的回滚说明处理")
		}
	}
}

// advanceExecuting 等作业终态，到了就转 verifying 并叫司命。
func (s *Service) advanceExecuting(ctx context.Context, c RemediationCandidate, f *Finding) {
	if len(c.JobIDs) == 0 {
		// approved 转 executing 时没带作业 id = cored 那一步出错了。
		s.settleFailed(ctx, f, "自愈作业没有记录（remediation_job_ids 为空）")
		return
	}
	jobs, err := s.RemediationJobs(ctx, c.JobIDs)
	if err != nil {
		logx.Ctx(ctx).Error("查询自愈作业状态失败", "err", err, "finding", f.ID)
		return
	}
	done, anyOK := RemediationAllTerminal(jobs, c.JobIDs)
	if !done {
		// 还没跑完。超时兜底：作业可能因为 agent 掉线永远不结束。
		if sinceApproved(f) > remediationStuckExecuting {
			s.settleFailed(ctx, f, fmt.Sprintf("自愈作业超过 %s 仍未结束"+
				"（agent 可能已离线，作业会停在排队）。请在作业页查看 run 状态",
				remediationStuckExecuting))
		}
		return
	}
	if !anyOK {
		// 全部失败/取消：没有东西可验收。硬着头皮去叫司命的话，
		// 它会基于一坨「动作没生效」的事实编出一个结论，而那个结论
		// 看起来跟真实验收没有区别 —— 这是最危险的一种假信号。
		s.settleFailed(ctx, f, "自愈作业全部失败或取消，没有可验收的动作。"+
			"请查看作业日志与提案里的 precheck 说明")
		return
	}
	s.runVerify(ctx, c, f)
}

// runVerify 叫司命验收并落地结论。
//
// 验收前先把状态转 verifying：这是「作业跑完、等指标反映」的可见化。
// 不转的话，验收期间页面还显示「执行中」，值班人会以为还在跑动作。
func (s *Service) runVerify(ctx context.Context, c RemediationCandidate, f *Finding) {
	if tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding SET remediation_status = $2
		WHERE id = $1 AND remediation_status = $3`,
		f.ID, RemediationVerifying, RemediationExecuting); err != nil {
		logx.Ctx(ctx).Error("转验收态失败", "err", err, "finding", f.ID)
		return
	} else if tag.RowsAffected() == 0 {
		// 别处已经推进过了（多副本），不重复验收。
		return
	}

	ask, err := s.RemediationOriginalAsk(ctx, f.ID)
	if err != nil {
		logx.Ctx(ctx).Warn("读原事实包失败，司命将只看动作清单", "err", err, "finding", f.ID)
	}
	// 拿**实际批准并下发**的动作，不是提案原文：提案里没批的步骤根本没执行，
	// 让它进 executed_actions 等于对模型撒谎（司命会去查那些目标的指标，
	// 查不到就得出一个关于「动作失败」的结论）。
	// 实例级提案的 f.TicketID 是宿主单 —— 但司命（v1/verify）只用 executed_actions
	// 的 target 与 original_ask 做验收，ticket_id 只作留痕，传宿主单即可
	// （Python 侧 VerifyRequest.ticket_id 必填，传空会让请求 422）。
	vr, err := s.Verify(ctx, VerifyRequest{
		RequestID:       f.ID,
		TicketID:        f.TicketID,
		FindingID:       f.ID,
		ExecutedActions: c.Actions,
		OriginalAsk:     ask,
	})
	if err != nil {
		// 验收服务不可用**不能**当成「没验收通过」。这两件事的后续动作不同：
		// 服务不可用该让人去人工确认；没通过该按回滚说明处理。
		// 所以这里不落 rolled_back，也不落 succeeded，只记错误等下一轮重试；
		// 重试到超过超时上限才由 advance 的兜底转 failed。
		logx.Ctx(ctx).Warn("调用自愈验收失败，等下一轮重试", "err", err, "finding", f.ID)
		return
	}
	s.settleVerified(ctx, f, vr)
}

// settleVerified 按司命的决策落地。
//
// 作用域分流（ADR 0002 Q6 自愈整组化）：f.IncidentID 非空表示这条提案来自
// 一次**覆盖整组**的实例级调查 —— 写出结果时必须写回整组（整组写 root_cause、
// 整组 resolve / 提级、整组留痕），否则就退化成「批一次只改了宿主单」的
// 静默缩窄。工单级提案仍只改那一张单（原有路径不变）。
//
// 三种决策对应三种**不同**的后续动作，且都不是「改状态就完事」：
//
//	close_ticket  → 写根因与处理过程并置 resolved。之所以要写根因：
//	               自愈成功之后工单也要有结论，否则复盘的是一张没写原因的单。
//	               之所以只到 resolved、不自动 closed：关闭是人的收口动作
//	               （见 ticket.Close 的注释），自愈不该替人按下那个按钮。
//	rollback      → **不执行回滚**。回滚本身也是改系统的动作，必须再走一次审批。
//	               这里只把状态与指引落下来，让人看到「该回滚了、怎么回」。
//	               自动回滚等于让一个已经被判定「做错了」的动作再自动做一次新的动作 ——
//	               而新动作同样可能错，且此时故障正在恶化。
//	escalate_s1   → 提级 + 通知研发。提级是这里唯一「系统自己改工单」的动作，
//	               所以它必须同时留下时间线事件与审计。
func (s *Service) settleVerified(ctx context.Context, f *Finding, vr *VerifyResponse) {
	switch vr.Decision {
	case "close_ticket":
		if f.IncidentID != "" {
			// 实例级：一次事务写整组（root_cause + resolve + 每单一条 rca_remediated 事件）
			if _, err := s.tickets.SettleRemediationByIncident(ctx, f.IncidentID, "自愈执行器",
				remediationRootCause(f, vr), remediationResolution(f, vr), vr.Summary); err != nil {
				logx.Ctx(ctx).Warn("整组写回自愈结论失败", "err", err,
					"incident", f.IncidentID, "finding", f.ID)
			}
		} else {
			if err := s.tickets.SetRootCause(ctx, f.TicketID, "", "自愈执行器",
				remediationRootCause(f, vr)); err != nil {
				logx.Ctx(ctx).Warn("写入自愈根因失败", "err", err, "ticket", f.TicketID)
			}
			// Resolve 只接受 open / in_progress。已经是 resolved 的单再调会报 ErrBadState，
			// 那种情况不该当成失败：结论已经在了，只是状态早走一步。
			if _, err := s.tickets.Resolve(ctx, f.TicketID, "", "自愈执行器",
				remediationRootCause(f, vr), remediationResolution(f, vr)); err != nil {
				logx.Ctx(ctx).Info("自愈验收通过但工单状态不允许解决（可能已被人处理）",
					"err", err, "ticket", f.TicketID)
			}
			_ = s.tickets.SystemEvent(ctx, f.TicketID, "rca_remediated",
				"自愈验收通过："+vr.Summary)
		}
		if err := s.SettleRemediation(ctx, f.ID, RemediationSucceeded, vr, ""); err != nil {
			logx.Ctx(ctx).Error("落自愈成功状态失败", "err", err, "finding", f.ID)
		}

	case "rollback":
		body := "自愈验收未通过，需要回滚：\n" + vr.Summary + "\n\n回滚说明："
		for _, a := range f.RemediationApprovedActions {
			body += fmt.Sprintf("\n- 第 %d 步 %s（%s）：%s", a.Step, a.Action, a.Target, a.Rollback)
		}
		body += "\n\n※ 平台不会自动回滚：回滚同样会改线上系统，需要另行审批。"
		s.scopeNote(ctx, f, "rca_rollback_required", body)
		if err := s.SettleRemediation(ctx, f.ID, RemediationRolledBack, vr, vr.Summary); err != nil {
			logx.Ctx(ctx).Error("落自愈回滚状态失败", "err", err, "finding", f.ID)
		}

	default: // escalate_s1
		s.escalateTicket(ctx, f, vr)
		if err := s.SettleRemediation(ctx, f.ID, RemediationEscalated, vr, vr.Summary); err != nil {
			logx.Ctx(ctx).Error("落自愈升级状态失败", "err", err, "finding", f.ID)
		}
	}
	// 日志的作用域字段：实例级打 incident（宿主单可能只是组里某一单）
	scopeKey, scopeVal := "ticket", f.TicketID
	if f.IncidentID != "" {
		scopeKey, scopeVal = "incident", f.IncidentID
	}
	logx.Ctx(ctx).Info("自愈闭环结束", "finding", f.ID, scopeKey, scopeVal,
		"decision", vr.Decision, "recovered", vr.Recovered)
}

// scopeNote 往正确的作用域写一条系统时间线事件。
//
// 实例级提案写整组未关闭工单的时间线（IncidentSystemEventAs），工单级写那一张。
// 写错作用域的后果不是报错，而是「成员工单上看不到这次自愈做了什么」。
func (s *Service) scopeNote(ctx context.Context, f *Finding, kind, body string) {
	if f.IncidentID != "" {
		_ = s.tickets.IncidentSystemEventAs(ctx, f.IncidentID, kind, "自愈执行器", body)
		return
	}
	_ = s.tickets.SystemEvent(ctx, f.TicketID, kind, body)
}

// escalateTicket 把工单提级到 S1 并留痕。
//
// 实例级提案提的是**整组**未关闭工单（EscalateByIncident），不是宿主单：
// 一次覆盖整组的自愈没救回来，说明这一组故障都压不住，只提一张单会让
// 其余单看起来仍然「平静」。
//
// 为什么不直接调 cored 的通知：rcad 没有通知渠道（那是 cored 的装配）。
// 落一条**事件**就够了 —— cored 的升级扫描只看「未确认 + 未升级 + 还开着的实例」，
// 提级会改变它的严重度输入；而「自愈没救回来」这件事由时间线事件与页面卡片承载。
// 这是刻意的分工：避免两个进程各持一套通知渠道、各自发一遍。
func (s *Service) escalateTicket(ctx context.Context, f *Finding, vr *VerifyResponse) {
	if f.IncidentID != "" {
		n, err := s.tickets.EscalateByIncident(ctx, f.IncidentID, "自愈执行器", vr.Summary)
		if err != nil {
			logx.Ctx(ctx).Error("整组提级失败", "err", err, "incident", f.IncidentID)
			return
		}
		if n == 0 {
			s.scopeNote(ctx, f, "rca_escalate",
				"自愈验收未通过，本组工单均已是最高级别："+vr.Summary)
		}
		return
	}
	cur, err := s.tickets.Get(ctx, f.TicketID)
	if err != nil {
		logx.Ctx(ctx).Warn("读工单失败，跳过提级", "err", err, "ticket", f.TicketID)
		return
	}
	// 已经是 S1 就不动：重复提级会产生一条「已提级到 S1」的事件，而它没改任何东西。
	if severityRankOf(cur.Severity) <= 1 {
		_ = s.tickets.SystemEvent(ctx, f.TicketID, "rca_escalate",
			"自愈验收未通过，且该单已是最高级别："+vr.Summary)
		return
	}
	if tag, err := s.db.Exec(ctx, `
		UPDATE core_tickets SET severity = 'S1', updated_at = now()
		WHERE id = $1::uuid AND severity <> 'S1'`, f.TicketID); err != nil {
		logx.Ctx(ctx).Error("提级失败", "err", err, "ticket", f.TicketID)
		return
	} else if tag.RowsAffected() > 0 {
		_ = s.tickets.SystemEvent(ctx, f.TicketID, "rca_escalate",
			fmt.Sprintf("自愈验收未通过，已从 %s 提级为 S1：%s",
				cur.Severity, vr.Summary))
	}
}

// severityRankOf 严重度排序（小 = 更严重）。与 ticket 包的 severityRank 同口径，
// 但这里只需要「是不是已到最高级」，所以只处理 S1~S5 这几个已知值，
// 未知值一律当「不是最高级」—— 拼错的级别（如 P0）不该被当成 S1 而跳过提级。
func severityRankOf(sev string) int {
	switch sev {
	case "S1":
		return 1
	case "S2":
		return 2
	case "S3":
		return 3
	case "S4":
		return 4
	case "S5":
		return 5
	}
	return 9
}

func (s *Service) settleFailed(ctx context.Context, f *Finding, reason string) {
	// 实例级失败写整组时间线：宿主单之外的单也要能看到「这次自愈没成」
	s.scopeNote(ctx, f, "rca_remediation_failed", "自愈未完成："+reason)
	if err := s.MarkRemediationFailed(ctx, f.ID, reason); err != nil {
		logx.Ctx(ctx).Warn("落自愈失败状态失败", "err", err, "finding", f.ID)
	}
	scopeKey, scopeVal := "ticket", f.TicketID
	if f.IncidentID != "" {
		scopeKey, scopeVal = "incident", f.IncidentID
	}
	logx.Ctx(ctx).Info("自愈收口为失败", "finding", f.ID, scopeKey, scopeVal, "reason", reason)
}

// sinceApproved 距离审批通过过了多久。没有审批时刻（理论上不该发生）时返回 0，
// 即「不判超时」—— 宁可多等一轮，也不要因为一个缺失的时间戳把一条
// 正在正常推进的记录判成失败。
func sinceApproved(f *Finding) time.Duration {
	if f.RemediationApprovedAt == nil {
		return 0
	}
	return time.Since(*f.RemediationApprovedAt)
}

// remediationRootCause 自愈成功后写进 root_cause 的那句话。
//
// 优先用司命的验收结论：它含恢复前后的指标对比，是这单最有价值的一句。
// 空时退回提案摘要 —— 绝不能因为司命没写 summary 就写一句「自愈成功」，
// 那对复盘毫无信息量。
func remediationRootCause(f *Finding, vr *VerifyResponse) string {
	if summaryRunes(vr.Summary) >= 4 {
		return "自愈执行后症状消除：" + strings.TrimSpace(vr.Summary)
	}
	if f.Remediation != nil && summaryRunes(f.Remediation.Summary) >= 4 {
		return "自愈执行后症状消除（提案目标：" + strings.TrimSpace(f.Remediation.Summary) + "）"
	}
	// Resolve 要求根因至少 4 个字，兜底也要够长。
	return "自愈执行后症状消除（司命未给出验收摘要）"
}

// remediationResolution 处理过程。列出**实际执行**的动作，
// 而不是提案里的全部 —— 「做了什么」只能写真的做过的。
func remediationResolution(f *Finding, vr *VerifyResponse) string {
	if len(f.RemediationApprovedActions) == 0 {
		return "平台自动自愈：动作列表缺失（详见根因分析记录）"
	}
	out := "平台自动自愈，按批准的动作依次执行："
	for _, a := range f.RemediationApprovedActions {
		out += fmt.Sprintf("\n- 第 %d 步 %s → %s", a.Step, a.Action, a.Target)
	}
	out += fmt.Sprintf("\n验收依据：%d 条指标复查", len(vr.Evidence))
	return out
}

// summaryRunes 返回摘要去掉首尾空白后的字数（rune 计数）。
//
// 用 rune 而不是 len()：中文一个字是 3 个字节，用 len 判「≥4 个字」
// 会让「好了」这种两个字的中文通过校验，而 ticket.Resolve 那边的
// 校验是按 rune 算的（见 write.go）。两边口径必须一致，
// 否则这里放过了、那边报「至少写 4 个字」，用户看到的是一个
// 自己没填过的字段在报错。
func summaryRunes(s string) int {
	return utf8.RuneCountInString(strings.TrimSpace(s))
}
