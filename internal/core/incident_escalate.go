package core

// 升级调度（PRD 02 · E3 / US-304）。
//
// 场景：一线接到告警但没"确认"（没点确认接手）。可能是没看到，也可能是
// 看到了但觉得搞不定 —— 两种情况都该把研发叫进来。所以判据是
// **未确认**（acknowledged_at 为空）而不是"未解决"：解决一次故障通常几十分钟，
// 用未解决会变成"人人都在升级"，那就没人当回事了。
//
// 时长按严重级别分档（core_escalation_policy，页面可配）：
//
//	S1  5 分钟（IM + 电话）—— 入口 5xx、核心库不可用，研发同步进场
//	S2  15 分钟（IM）      —— 单服务降级
//	S3  0（不升级）        —— 只进运维群
//
// 粒度是**故障实例**而不是工单：一次故障可能带多张单，但研发要知道的是
// "哪个故障需要介入"，而且升级通知里要带完整的受影响清单。
//
// 只升一次：core_incidents.escalated_at 落库。升过之后不再升 ——
// 否则每 30 秒扫一次就会每 30 秒叫一次研发。

import (
	"context"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/notify"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// escalationTick 扫描间隔。比最短升级时长（S1 的 5 分钟）小一个量级：
// 太粗会让 S1 实际等 5 分钟以上，太细只是白查库。
const escalationTick = 30 * time.Second

func (s *Server) startEscalationSweep(ctx context.Context) {
	if s.notifier == nil {
		return
	}
	go func() {
		t := time.NewTicker(escalationTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.sweepEscalations(ctx)
		}
	}()
}

// escalationCandidate 是一个待判定的实例。
type escalationCandidate struct {
	ID          string
	RuleID      string
	Title       string
	OpenedAt    time.Time
	Severity    string
	AckedAt     *time.Time
	EscalatedAt *time.Time
	// AnchorLevel / Dims：升级通知的标题用 InstanceTitle(Class, AnchorLevel, Dims)。
	// 以前取「该实例第一张工单的标题」—— 同一个实例在不同阶段会有不同标题，
	// 升级与 firing 说的是同一件事却长得不一样（同一份判据只能有一处实现）。
	AnchorLevel string
	Dims        map[string]string
}

func (s *Server) sweepEscalations(ctx context.Context) {
	policies, err := s.escalationPolicies(ctx)
	if err != nil {
		logx.Ctx(ctx).Error("读取升级策略失败", "err", err)
		return
	}
	cands, err := s.escalationCandidates(ctx)
	if err != nil {
		logx.Ctx(ctx).Error("查询待升级实例失败", "err", err)
		return
	}
	now := time.Now()
	for _, c := range cands {
		// For 对空/未知严重度已按 S2 兜底（15 分钟）—— 比不升级安全
		p := policies.For(c.Severity)
		if c.EscalatedAt != nil {
			continue // 已经升过，不再打扰
		}
		var ack time.Time
		if c.AckedAt != nil {
			ack = *c.AckedAt
		}
		if !p.Due(c.OpenedAt, ack, now) {
			continue
		}
		s.escalate(ctx, c)
	}
}

// escalate 发升级通知并落库标记。
//
// 先发后标记：发失败就不标记，下一轮会重试 —— 反之会永远丢掉这次升级。
// 风险是可能重复发（发成功但标记失败），由 notify 的去重兜住。
func (s *Server) escalate(ctx context.Context, c escalationCandidate) {
	apps, err := s.affectedApps(ctx, c.ID)
	if err != nil {
		logx.Ctx(ctx).Warn("读取受影响应用失败，升级通知将不带清单", "err", err, "incident", c.ID)
	}
	// 标题用 InstanceTitle，与 firing / 恢复 / 收口同源；c.Title 仅作缺维度时的兜底
	// （历史实例可能还没落 dims，InstanceTitle 仍能给出「类别（锚点无维度）」）。
	title := s.instanceTitle(ctx, c.RuleID, c.AnchorLevel, c.Dims)
	if strings.TrimSpace(title) == "" || c.RuleID == "" {
		title = c.Title
	}
	s.notifyEscalated(ctx, c.ID, title, c.RuleID, apps)

	if err := s.markEscalated(ctx, c.ID); err != nil {
		logx.Ctx(ctx).Error("标记升级失败（下轮会重复发，去重会兜住）", "err", err, "incident", c.ID)
		return
	}
	logx.Ctx(ctx).Info("已升级到研发", "incident", c.ID, "severity", c.Severity,
		"waited_min", int(time.Since(c.OpenedAt).Minutes()), "apps", len(apps))
}

// escalationCandidates 找出未确认、未升级、还开着的实例。
//
// 严重度取该实例下**最高**的一张单（S1 不能被 S3 平均掉）；
// 确认状态取该实例下**任一**工单已确认即视为已确认 ——
// 运维已经在处理这个故障了，不该再叫研发。
//
// 父子模型：ADR 0002 Q3 取消了**通知**侧的父子抑制（父与子各自按五类必发），
// 但**升级这一路保留抑制**（本函数末尾的 NOT EXISTS）—— 这是 ADR 0002 Q3 里
// 明写的例外，有它自己的理由：一条共享资源故障开的是 1 个父 + N 个症状实例，
// 通知侧已经各自发过一条，升级侧若也各叫一次就是 N 条「研发介入」给同一个动作
// （去看那个 DB）。升级通知本身带完整受影响清单（affectedApps 会并子实例），
// 所以研发只收父那一条也知道波及了谁。症状实例在页面上照旧可见、订阅视图照旧收。
//
// 父一旦收尾（resolved/closed），子就恢复正常升级 —— 条件写成
// "存在 status='open' 的父"，不是"曾经有过父"。否则父恢复之后，
// 还开着的症状实例会永远不升级，那是静默失效。
func (s *Server) escalationCandidates(ctx context.Context) ([]escalationCandidate, error) {
	rows, err := s.db.Query(ctx, `
		SELECT i.id::text, i.anchor_rule_id, i.anchor_level, i.dims, i.opened_at,
		       COALESCE(
		           (SELECT MIN(t.severity) FROM core_tickets t
		            WHERE t.incident_id = i.id AND t.status IN ('open','in_progress')),
		           '') AS severity,
		       (SELECT MAX(t.acknowledged_at) FROM core_tickets t
		        WHERE t.incident_id = i.id AND t.status IN ('open','in_progress')) AS acked_at,
		       i.escalated_at,
		       COALESCE(
		           (SELECT t.title FROM core_tickets t
		            WHERE t.incident_id = i.id ORDER BY t.created_at LIMIT 1),
		           i.anchor_rule_id) AS title
		FROM core_incidents i
		WHERE i.status = 'open'
		  AND i.escalated_at IS NULL
		  AND i.opened_at < now() - interval '1 minute'
		  AND NOT EXISTS (
		      SELECT 1 FROM core_incident_links l
		      JOIN core_incidents p ON p.id = l.parent_id
		      WHERE l.child_id = i.id AND p.status = 'open'
		  )`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []escalationCandidate
	for rows.Next() {
		var c escalationCandidate
		var dims []byte
		if err := rows.Scan(&c.ID, &c.RuleID, &c.AnchorLevel, &dims, &c.OpenedAt, &c.Severity,
			&c.AckedAt, &c.EscalatedAt, &c.Title); err != nil {
			return nil, err
		}
		c.Dims = decodeDims(dims)
		out = append(out, c)
	}
	return out, rows.Err()
}

// affectedApps 取实例下的受影响应用（升级通知要给研发看"影响了谁、找谁"）。
//
// 必须把**子实例**的工单也算上（PRD 05 §#2）：共享资源实例自己是父，
// 它的"受影响"全在子实例身上 —— 只看自己的工单会得出空清单，
// 于是升级通知里写着"受影响应用：无"，而实际上有 10 个业务在疼。
// 这正是研发拿到通知后最需要的那条信息（找谁）。
func (s *Server) affectedApps(ctx context.Context, incidentID string) ([]notify.Affected, error) {
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT COALESCE(NULLIF(t.app_service,''), NULLIF(t.app_id,''), '未知'),
		       COALESCE(t.app_owner, '')
		FROM core_tickets t
		WHERE t.incident_id = $1
		   OR t.incident_id IN (SELECT l.child_id FROM core_incident_links l
		                        WHERE l.parent_id = $1::uuid)
		ORDER BY 1`, incidentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []notify.Affected
	for rows.Next() {
		var a notify.Affected
		if err := rows.Scan(&a.App, &a.Owner); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// markEscalated 落库升级标记（只升一次的依据）。
func (s *Server) markEscalated(ctx context.Context, incidentID string) error {
	_, err := s.db.Exec(ctx,
		`UPDATE core_incidents SET escalated_at = now() WHERE id = $1 AND escalated_at IS NULL`, incidentID)
	return err
}

// escalationPolicies 从 core_escalation_policy 读策略（页面可配）。
// 读不到时用代码里的默认值 —— 配置表坏了不该让升级停掉。
func (s *Server) escalationPolicies(ctx context.Context) (notify.PolicySet, error) {
	if s.db == nil {
		return notify.DefaultPolicies(), nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT severity, after_seconds, channels FROM core_escalation_policy`)
	if err != nil {
		return notify.DefaultPolicies(), err
	}
	defer rows.Close()
	out := notify.PolicySet{}
	for rows.Next() {
		var sev string
		var secs int
		var chans []string
		if err := rows.Scan(&sev, &secs, &chans); err != nil {
			return notify.DefaultPolicies(), err
		}
		p := notify.Policy{Severity: sev, After: time.Duration(secs) * time.Second}
		for _, c := range chans {
			p.Channels = append(p.Channels, notify.Channel(c))
		}
		out[sev] = p
	}
	if len(out) == 0 {
		return notify.DefaultPolicies(), nil
	}
	return out, rows.Err()
}
