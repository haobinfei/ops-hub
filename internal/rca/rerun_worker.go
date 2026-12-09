package rca

// RCA 重跑的执行侧（实施计划 #10，接 rerun.go 的纯函数决策）。
//
// ── 为什么不做成「合并时回调」 ────────────────────────────────────────
//
// 直觉上「合并了 → 触发重跑」应该写成一个回调。但这个项目里合并发生在
// **alertd** 进程（ticket.Ingest → incident.Resolve），而模型调用只能发生在
// **rcad**（HA 拆分见 README：长任务不能占 API/建单进程）。alertd 里根本没有
// rca.Service —— 在那边写回调，代码能编过、测试能过，线上一次都不会触发。
//
// 这正是本仓库反复栽过的「纯函数写了但没接线 / 接线了但空转」。所以这里
// 沿用 rcad 既有的模式（同 enqueueNew / runDue）：**不传事件，看状态**。
// worker 每轮扫一遍库，找出「证据变了但结论没跟上」的单。
//
// 好处：
//   - 天然幂等：条件基于库里的状态，重复扫不会重复跑（有 stale / 预算双重闸）
//   - rcad 重启不丢：没有内存里的待办队列
//   - 不需要 alertd 知道 RCA 的任何策略（它只管建单/合并，本来就是对的）
//
// ── 「证据变了」怎么判定 ────────────────────────────────────────────
//
// 用两个可靠且便宜的信号（都有列、都有索引）：
//
//	① core_ticket_alerts.last_seen 晚于最近一次调查的 started_at
//	   合并/吸收新告警时 linkAlert 会刷新它 —— 这就是「并进来了新证据」
//	② core_incidents.anchor_up_count 比上次调查时记的值大
//	   锚点升级改了根因类别，结论的前提变了（US-404 的关键分支）
//
// 为什么把 anchor_up_count 与本次调查绑定：它必须和「上次调查看到的是什么」
// 比，而不是和全局比。所以记在 rca_finding.anchor_up_seen 上（见迁移 0046）。
//
// 合并与锚点升级的区别只在**已采纳**时体现：普通合并对已采纳结论不动，
// 锚点升级才标「待复核」。所以扫描要能区分二者 —— 这靠 rerun_reason。

import (
	"context"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// rerunScan 每轮最多处理的工单数。去抖窗口通常会把一批合并归并成一两次，
// 这个上限是防「首次上线时历史单被一次性全部重跑」（同 enqueueNew 的 LIMIT 20 的考虑）。
const rerunScan = 20

// 候选：证据变了、需要重新决策的工单。
type rerunCandidate struct {
	TicketID string
	// LastFindingID 最近一次调查（可能是 pending/running/done/failed）。
	// 空串 = 从来没有过调查记录（老单，enqueueNew 没覆盖到的）。
	LastFindingID string
	LastStatus    string
	LastAccepted  bool
	// LastStartedAt / LastAnchorUp 是「上次调查时的基准」，
	// 与当前值比对才知道变没变。
	LastStartedAt time.Time
	LastAnchorUp  int
	// CurAnchorUp 是实例现在的锚点升级次数。
	CurAnchorUp int
	// MaxAlertSeen 是这张单所有告警的 last_seen 最大值。
	MaxAlertSeen time.Time
	// IncidentID 非空表示这单挂在故障实例上。
	IncidentID string
}

// scanRerunCandidates 找出自上次调查以来证据变多了、且当前没有活跃调查的工单。
//
// 「当前没有活跃调查」由 SQL 保证（NOT EXISTS status IN ('pending','running')）：
// 有活跃调查的走 stale 分支，由 markStale 单独处理 —— 两条路分开，
// 因为它们的动作完全不同（一个新建、一个只标记）。
//
// 时间窗：只看最近 6 小时动过的单。老单证据不会再变，扫它们纯属浪费；
// 6 小时也覆盖了跨班次的长时间故障。
func (s *Service) scanRerunCandidates(ctx context.Context) []rerunCandidate {
	rows, err := s.db.Query(ctx, `
		WITH last_finding AS (
			SELECT DISTINCT ON (ticket_id)
			       ticket_id, id, status, (accepted_at IS NOT NULL) AS accepted,
			       started_at, COALESCE(anchor_up_seen, 0) AS anchor_up_seen
			FROM rca_finding
			ORDER BY ticket_id, started_at DESC, id DESC
		)
		SELECT t.id::text,
		       COALESCE(f.id::text, ''), COALESCE(f.status, ''), COALESCE(f.accepted, false),
		       COALESCE(f.started_at, to_timestamp(0)), COALESCE(f.anchor_up_seen, 0),
		       COALESCE(i.anchor_up_count, 0),
		       COALESCE(a.max_seen, to_timestamp(0)),
		       COALESCE(t.incident_id::text, '')
		FROM core_tickets t
		-- 只处理告警建的、还活着的单：手工单没有指标可查，关掉的单没人看
		JOIN LATERAL (
			SELECT max(last_seen) AS max_seen FROM core_ticket_alerts WHERE ticket_id = t.id
		) a ON true
		LEFT JOIN last_finding f ON f.ticket_id = t.id
		LEFT JOIN core_incidents i ON i.id = t.incident_id
		WHERE t.source = 'alert'
		  AND t.status <> 'closed'
		  -- 当前没有活跃调查：有的话走 stale 分支
		  AND NOT EXISTS (
			SELECT 1 FROM rca_finding x
			WHERE x.ticket_id = t.id AND x.status IN ('pending', 'running')
		  )
		  AND t.created_at > now() - interval '6 hours'
		  -- 证据确实变了：告警最后活动时间晚于上次调查开始时间。
		  -- 没有过调查（f.started_at 为 epoch）时恒真 —— 但那种单由
		  -- enqueueNew 负责，这里的 LIMIT/顺序保证不会抢它的活。
		  AND (f.started_at IS NULL OR a.max_seen > f.started_at)
		ORDER BY a.max_seen DESC, t.created_at DESC
		LIMIT $1`, rerunScan)
	if err != nil {
		logx.Error("扫描 RCA 重跑候选失败", "err", err)
		return nil
	}
	defer rows.Close()

	var out []rerunCandidate
	for rows.Next() {
		var c rerunCandidate
		if err := rows.Scan(&c.TicketID, &c.LastFindingID, &c.LastStatus, &c.LastAccepted,
			&c.LastStartedAt, &c.LastAnchorUp, &c.CurAnchorUp, &c.MaxAlertSeen,
			&c.IncidentID); err != nil {
			logx.Error("读取 RCA 重跑候选失败", "err", err)
			continue
		}
		out = append(out, c)
	}
	return out
}

// rerunDue 是每轮调用的入口：扫候选 → 逐个决策 → 落动作。
func (s *Service) rerunDue(ctx context.Context) {
	if !s.Enabled() {
		return
	}
	// 先标 stale：正在跑的单，证据变了不能打断，但要记下来跑完补。
	// 必须在扫候选之前 —— 这样本轮的 stale 能赶在这一轮 runDue 之前落库。
	s.markRunningStale(ctx)
	cands := s.scanRerunCandidates(ctx)
	if len(cands) == 0 {
		return
	}
	budget := s.budget()
	for _, c := range cands {
		s.decideRerun(ctx, c, budget)
	}
}

// markRunningStale 给「正在调查、但证据又变了」的单标 stale（场景 C）。
//
// 为什么不打断：模型调用可能已经跑了几分钟、烧掉不少 token，打断它
// 什么都拿不到。标一下，run() 写完结论后立刻补一次（见 makeUpIfStale）。
//
// 判定同 scanRerunCandidates：告警的 last_seen 晚于本次调查的 started_at。
// 幂等：WHERE stale = false，重复扫不会反复刷（时间戳稳定，便于判断
// 「这轮 stale 是从什么时候开始的」）。
func (s *Service) markRunningStale(ctx context.Context) {
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding f
		SET stale = true, rerun_reason = 'merge'
		WHERE f.status = 'running'
		  AND f.stale = false
		  AND EXISTS (
			SELECT 1 FROM core_ticket_alerts a
			WHERE a.ticket_id = f.ticket_id AND a.last_seen > f.started_at
		  )`)
	if err != nil {
		logx.Error("标记运行中调查为 stale 失败", "err", err)
		return
	}
	if n := tag.RowsAffected(); n > 0 {
		logx.Infof("标记 %d 条运行中的调查为 stale（证据已变化）", n)
	}
}

// decideRerun 对单个工单应用 rerun.go 的决策。
//
// 顺序很重要：
//  1. 先算 reason（锚点升级优先于普通合并 —— 它决定了已采纳场景走 review 还是 skip）
//  2. 再问 RerunActionFor「这种情况该做什么」
//  3. 最后过预算（review/skip 不消耗模型，不占配额）
func (s *Service) decideRerun(ctx context.Context, c rerunCandidate, b Budget) {
	anchorUp := c.CurAnchorUp > c.LastAnchorUp
	reason := ReasonMerge
	if anchorUp {
		reason = ReasonAnchorUp
	}
	// 老单（从无调查）由 enqueueNew 负责，这里不重复处理：
	// 两条路都建 pending 会撞 rca_active_uniq，虽然不致命但会让日志充满冲突噪音。
	if c.LastStatus == "" {
		return
	}

	action := RerunActionFor(LatestState{
		Status:    c.LastStatus,
		Accepted:  c.LastAccepted,
		StartedAt: c.LastStartedAt,
	}, RerunTrigger{Reason: reason, AnchorUp: anchorUp, At: time.Now()})

	switch action {
	case RerunSkip:
		return

	case RerunReview:
		// 已采纳 + 锚点升级：标待复核，绝不自动重跑（US-404）。
		// 幂等：已经标过的不再刷时间戳，否则页面上「何时开始待复核」会一直变。
		if _, err := s.db.Exec(ctx, `
			UPDATE rca_finding SET needs_review = true, rerun_reason = $2
			WHERE id = $1 AND needs_review = false`, c.LastFindingID, reason); err != nil {
			logx.Error("标记结论待复核失败", "err", err, "finding", c.LastFindingID)
		}
		_ = s.tickets.SystemEvent(ctx, c.TicketID, "comment",
			"锚点已升级，已采纳的根因结论待复核（未自动覆盖）")
		return

	case RerunReuse:
		// 有 pending 不该走到这里（SQL 已排除活跃调查），但多副本下
		// 「这轮开始时没活跃、决策时有人插了一条」是可能的。复用刷新，
		// 不新建 —— 新建会撞唯一索引。
		if _, err := s.db.Exec(ctx, `
			UPDATE rca_finding SET not_before = now(), rerun_reason = $2
			WHERE id = $1 AND status = 'pending'`, c.LastFindingID, reason); err != nil {
			logx.Error("刷新排队中的调查失败", "err", err, "finding", c.LastFindingID)
		}
		return

	case RerunMarkStale:
		// 同 RerunReuse 的竞态说明：SQL 排除了 running，但保守处理。
		if _, err := s.db.Exec(ctx, `
			UPDATE rca_finding SET stale = true, rerun_reason = $2
			WHERE id = $1 AND status = 'running'`, c.LastFindingID, reason); err != nil {
			logx.Error("标记调查 stale 失败", "err", err, "finding", c.LastFindingID)
		}
		return

	case RerunEnqueue:
		if ok, why := RerunBudget(time.Now(), s.recentAutoRuns(ctx, c.TicketID), b); !ok {
			// 超预算转人工：**不静默丢弃**。落到时间线里，值班人看得到
			// 「证据变了但系统没重跑」，可以自己点一次。
			logx.Warnf("RCA 重跑被预算拦下 ticket=%s: %s", c.TicketID, why)
			return
		}
		s.enqueueRerun(ctx, c, reason)
	}
}

// enqueueRerun 插一条新的 pending 调查，并把它挂到上一次调查上（供快照对比）。
//
// 幂等兜底：ON CONFLICT DO NOTHING 靠 rca_active_uniq（同单同时只允许一条
// 活跃调查）。多副本同时决策时只有一个能插进去。
func (s *Service) enqueueRerun(ctx context.Context, c rerunCandidate, reason string) {
	var newID string
	err := s.db.QueryRow(ctx, `
		INSERT INTO rca_finding
			(ticket_id, trigger, model, status, not_before, started_at,
			 rerun_reason, rerun_of, anchor_up_seen)
		VALUES ($1, 'auto', $2, 'pending', now(), now(), $3, $4, $5)
		ON CONFLICT DO NOTHING
		RETURNING id::text`,
		c.TicketID, s.cfg.Model, reason, nullableUUID(c.LastFindingID), c.CurAnchorUp).Scan(&newID)
	if err != nil {
		// 没有 RETURNING 行 = 冲突（已有活跃调查），不是错误
		if err.Error() != "no rows in result set" {
			logx.Error("重跑入队失败", "err", err, "ticket", c.TicketID)
		}
		return
	}
	logx.Infof("RCA 重跑入队 ticket=%s finding=%s 原因=%s", c.TicketID, newID, reason)
	_ = s.tickets.SystemEvent(ctx, c.TicketID, "comment",
		"证据变化触发根因分析重跑（"+ReasonLabel(reason)+"）")
}

// recentAutoRuns 取这张单在统计窗口内已发生的自动重跑时间点（供预算判断）。
//
// 只算自动的：人工触发不受配额限制 —— 值班人点按钮就是在说「我知道在花钱，
// 现在就要」。把它算进配额会导致「人点过一次之后系统再也不自动补」。
func (s *Service) recentAutoRuns(ctx context.Context, ticketID string) []time.Time {
	rows, err := s.db.Query(ctx, `
		SELECT started_at FROM rca_finding
		WHERE ticket_id = $1 AND trigger = 'auto'
		  AND rerun_reason <> ''
		  AND started_at > now() - make_interval(secs => $2)`,
		ticketID, int(s.budget().Window.Seconds()))
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var t time.Time
		if err := rows.Scan(&t); err == nil {
			out = append(out, t)
		}
	}
	return out
}

// budget 重跑配额，可用环境变量覆盖（defaults 见 rerun.go）。
//
// 为什么允许覆盖：去抖窗口的合适值取决于告警到达的密度，各环境的
// 「一次级联」时长不一样；配额取决于模型预算。写死会造成「要么太松
// 烧钱、要么太紧漏跑」。
func (s *Service) budget() Budget {
	b := DefaultBudget()
	if s.cfg.RerunDebounce > 0 {
		b.Debounce = s.cfg.RerunDebounce
	}
	if s.cfg.RerunWindow > 0 {
		b.Window = s.cfg.RerunWindow
	}
	if s.cfg.RerunMaxPerWindow > 0 {
		b.MaxPerWindow = s.cfg.RerunMaxPerWindow
	}
	return b
}

// nullableUUID 空串转 NULL：rerun_of 是 uuid 外键，插 '' 会报错。
func nullableUUID(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// makeUpStale 在一条调查跑完之后处理 stale 补偿（场景 C 的下半段 + F）。
//
// 幂等靠一次原子 UPDATE：WHERE stale = true 且把它置回 false，
// 只有抢到这次更新的那次才补跑。多副本 / 重启重入都不会重复补。
//
// 返回是否补了。accepted 由调用方从刚落库的结果读（跑完的瞬间人可能
// 已经采纳了这份结论 —— 那种情况补跑等于推翻人的决定，转标待复核）。
func (s *Service) makeUpStale(ctx context.Context, findingID, ticketID string, accepted bool) bool {
	var fresh bool
	// 原子占位：只有把 stale 从 true 改成 false 的那个调用拿到 RETURNING 行
	err := s.db.QueryRow(ctx, `
		UPDATE rca_finding SET stale = false
		WHERE id = $1 AND stale = true
		RETURNING true`, findingID).Scan(&fresh)
	if err != nil || !fresh {
		return false // 没有 stale，或已被别的副本处理过
	}

	makeUp, review := ShouldMakeUpAfterRun(true, accepted)
	if review {
		// 跑完的瞬间已被采纳 → 不自动覆盖，转人工复核
		_, _ = s.db.Exec(ctx, `
			UPDATE rca_finding SET needs_review = true, rerun_reason = $2 WHERE id = $1`,
			findingID, ReasonStaleMakeup)
		_ = s.tickets.SystemEvent(ctx, ticketID, "comment",
			"结论采纳后证据仍在变化，标记为待复核（未自动覆盖）")
		return false
	}
	if !makeUp {
		return false
	}

	// 补一次：新的 pending，挂到这条刚跑完的调查上
	var newID string
	err = s.db.QueryRow(ctx, `
		INSERT INTO rca_finding
			(ticket_id, trigger, model, status, not_before, started_at, rerun_reason, rerun_of)
		VALUES ($1, 'auto', $2, 'pending', now(), now(), $3, $4)
		ON CONFLICT DO NOTHING
		RETURNING id::text`,
		ticketID, s.cfg.Model, ReasonStaleMakeup, findingID).Scan(&newID)
	if err != nil {
		return false
	}
	logx.Infof("stale 补偿入队 ticket=%s finding=%s", ticketID, newID)
	_ = s.tickets.SystemEvent(ctx, ticketID, "comment",
		"调查期间证据有变化，已自动补跑一次")
	return true
}
