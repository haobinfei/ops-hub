package core

// 事实结束（fact-end）的独立 sweep（ADR 0001 §1 / ADR 0002 决定三）。
//
// 为什么是 sweep 而不是挂在 onResolved 上：一条实例的告警分散在多张工单上，
// onResolved 每次只处理一个指纹 —— 要么漏（别的指纹还在响），要么重
// （最后一个恢复时可能连发多次）。sweep 是单一事实源：按实例统计
// core_ticket_alerts.status='firing' 的数量，归零即事实结束。
//
// 与 ExpireStale 必须区分：
//   - ExpireStale 是账本收尾（4 小时无活动），**不发** KindResolved ——
//     它不知道故障是否真的结束了；
//   - 这里只认事实：还有一条告警在响就不算结束。

import (
	"context"
	"encoding/json"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/notify"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// factEndTick 扫描间隔。30s 与升级 sweep 同频：恢复通知的延迟上限就是一个 tick。
const factEndTick = 30 * time.Second

func (s *Server) startFactEndSweep(ctx context.Context) {
	if s.db == nil || s.incidents == nil {
		return
	}
	go func() {
		t := time.NewTicker(factEndTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.sweepFactEnd(ctx)
		}
	}()
}

// startScopeUpdateSweep 启动「成员增加」（KindUpdate）sweep。
// 与事实结束同频（30s）：两者都只是读库比对 + 条件发通知。
func (s *Server) startScopeUpdateSweep(ctx context.Context) {
	if s.db == nil || s.notifier == nil {
		return
	}
	go func() {
		t := time.NewTicker(factEndTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.sweepScopeUpdates(ctx)
		}
	}()
}

// factEndCandidate 是一个「一条告警都不在响了」的实例。
type factEndCandidate struct {
	ID          string
	RuleID      string
	AnchorLevel string
	Round       int
	Dims        map[string]string
}

// sweepFactEnd 找出事实结束的实例，标 resolved 并发 KindResolved。
//
// SQL 的两个条件缺一不可：
//
//	① 该实例**有过**告警（EXISTS core_ticket_alerts）—— 刚建好还没建单的实例
//	   也是 firing=0，不排除它就会在实例开张的下一秒被判"已恢复"；
//	② 当前 firing 数 = 0 —— 只要还有一条在响就不是结束。
func (s *Server) sweepFactEnd(ctx context.Context) {
	rows, err := s.db.Query(ctx, `
		SELECT i.id::text, i.anchor_rule_id, i.anchor_level, i.round, i.dims,
		       (SELECT count(*) FROM core_ticket_alerts a
		          JOIN core_tickets t ON t.id = a.ticket_id
		         WHERE t.incident_id = i.id AND a.status = 'firing') AS firing
		FROM core_incidents i
		WHERE i.status = 'open'
		  AND EXISTS (SELECT 1 FROM core_ticket_alerts a
		                JOIN core_tickets t ON t.id = a.ticket_id
		               WHERE t.incident_id = i.id)`)
	if err != nil {
		logx.Ctx(ctx).Error("查询事实结束实例失败", "err", err)
		return
	}
	var cands []factEndCandidate
	for rows.Next() {
		var c factEndCandidate
		var dims []byte
		var firing int
		if err := rows.Scan(&c.ID, &c.RuleID, &c.AnchorLevel, &c.Round, &dims, &firing); err != nil {
			continue
		}
		if firing > 0 {
			continue
		}
		c.Dims = decodeDims(dims)
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		logx.Ctx(ctx).Error("读取事实结束实例失败", "err", err)
		return
	}

	for _, c := range cands {
		// 先标 resolved 再发通知：标态失败（并发被别处改了）就不该发。
		if err := s.incidents.MarkResolved(ctx, c.ID); err != nil {
			logx.Ctx(ctx).Error("标记实例已恢复失败", "err", err, "incident", c.ID)
			continue
		}
		s.notifyResolvedR(ctx, c.ID, s.instanceTitle(ctx, c.RuleID, c.AnchorLevel, c.Dims),
			c.RuleID, c.Round, s.stillFiringApps(ctx, c.ID))
		logx.Ctx(ctx).Info("事实结束，已发恢复通知", "incident", c.ID, "rule_id", c.RuleID, "round", c.Round)
	}
}

// stillFiringApps 返回「该实例的子实例里仍在告警的应用」（ADR 0001 §1.2）。
//
// 父恢复而子仍在响时，父的恢复通知正文必须分两批 —— 说清"谁跟着好了、谁还在疼"。
// 这里按 core_incident_links 找子实例，取它们下仍在 firing 的工单的应用。
func (s *Server) stillFiringApps(ctx context.Context, incidentID string) []notify.Affected {
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT COALESCE(NULLIF(t.app_service,''), NULLIF(t.app_id,''), '未知'),
		       COALESCE(t.app_owner, '')
		FROM core_incident_links l
		JOIN core_tickets t ON t.incident_id = l.child_id
		JOIN core_ticket_alerts a ON a.ticket_id = t.id AND a.status = 'firing'
		WHERE l.parent_id = $1::uuid
		  AND t.status IN ('open','in_progress')
		ORDER BY 1`, incidentID)
	if err != nil {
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

// scopeUpdateTick 与事实结束同频。
//
// sweepScopeUpdates 处理「成员增加」（KindUpdate，ADR 0002 Q3 第二类）。
//
// 为什么走 sweep 而不是挂在 onIncidentEvent 的 !Created 分支：
// 那个钩子在**建单之前**触发（见 ingest.go：归属判定 → hook → onFiring），
// 此刻新告警的工单还没落库，算出来的受影响应用里不会有它 —— 在钩子里比
// 差集永远比不出「新增」。
//
// 节流基线 = core_incidents.last_notified_apps（0061）：
//   - NULL（还没记过）：只记基线不叫人 —— 第一条 firing 通知已经说过一次；
//   - 与当前集合相同：什么都不做；
//   - 出现新应用：发 KindUpdate（只列新增），成功后把基线推到当前集合。
//     发失败（渠道未配/无收件人）时不推基线，下一轮重试。
func (s *Server) sweepScopeUpdates(ctx context.Context) {
	if s.db == nil || s.notifier == nil {
		return
	}
	rows, err := s.db.Query(ctx, `
		SELECT i.id::text, i.anchor_rule_id, i.anchor_level, i.round, i.dims,
		       COALESCE((SELECT MIN(t.severity) FROM core_tickets t
		                 WHERE t.incident_id = i.id AND t.status IN ('open','in_progress')), ''),
		       i.last_notified_apps
		FROM core_incidents i
		WHERE i.status = 'open'`)
	if err != nil {
		logx.Ctx(ctx).Error("查询影响面变更实例失败", "err", err)
		return
	}
	type cand struct {
		id, ruleID, anchor, sev string
		round                   int
		dims                    map[string]string
		prev                    []byte
	}
	var cands []cand
	for rows.Next() {
		var c cand
		var dims, prev []byte
		if err := rows.Scan(&c.id, &c.ruleID, &c.anchor, &c.round, &dims, &c.sev, &prev); err != nil {
			continue
		}
		c.dims = decodeDims(dims)
		c.prev = prev // SQL NULL / jsonb null → nil（两层都表示「还没记过基线」）
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		logx.Ctx(ctx).Error("读取影响面变更实例失败", "err", err)
		return
	}

	for _, c := range cands {
		// 复用 affectedApps（incident_escalate.go）：「该实例及其子实例的工单去重
		// 应用」。不要在这里另写一条 SQL —— 通知与升级对「受影响」必须是同一口径。
		cur, err := s.affectedApps(ctx, c.id)
		if err != nil {
			logx.Ctx(ctx).Warn("读取实例受影响应用失败", "err", err, "incident", c.id)
			continue
		}
		curNames := appNames(cur)
		prevNames, haveBaseline := decodeAppNames(c.prev)
		if !haveBaseline {
			// 还没有基线：记下来，不叫人（第一条 firing 通知已经说过一次）。
			s.saveNotifiedApps(ctx, c.id, curNames)
			continue
		}
		seen := map[string]bool{}
		for _, n := range prevNames {
			seen[n] = true
		}
		var fresh []notify.Affected
		for _, a := range cur {
			if !seen[a.App] {
				fresh = append(fresh, a)
			}
		}
		if len(fresh) == 0 {
			continue
		}
		round := c.round
		if round <= 0 {
			round = 1
		}
		ev := notify.Event{
			RootID: c.id, RootName: s.instanceTitle(ctx, c.ruleID, c.anchor, c.dims),
			Kind: notify.KindUpdate, Severity: c.sev, Category: s.ruleNameOrID(ctx, c.ruleID), At: time.Now(),
			URL: s.incidentURL(c.id), Round: round,
			Affected: cur, NewAffected: fresh,
		}
		res, err := s.dispatchNotifyResult(ctx, ev)
		if err != nil || res.Sent+res.Skipped == 0 {
			// 没人可发 / 发送失败：不推基线，下一轮重试。
			continue
		}
		s.saveNotifiedApps(ctx, c.id, curNames)
	}
}

func appNames(as []notify.Affected) []string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.App)
	}
	return out
}

// decodeAppNames 解析 0061 的 last_notified_apps 基线。第二个返回值表示
// 「基线存在」—— 必须与「基线是空数组」区分开：空数组是「记过、当时 0 个应用」，
// 之后出现第一个应用就该算「新增」；而还在 NULL 的实例下轮还认不出新增。
func decodeAppNames(raw []byte) ([]string, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false
	}
	if out == nil {
		// jsonb 里的 null（不是 NULL 列值）：同样视为没有基线
		return nil, false
	}
	return out, true
}

func (s *Server) saveNotifiedApps(ctx context.Context, incidentID string, names []string) {
	b, err := json.Marshal(names)
	if err != nil {
		return
	}
	if _, err := s.db.Exec(ctx,
		`UPDATE core_incidents SET last_notified_apps = $2::jsonb WHERE id = $1::uuid`,
		incidentID, string(b)); err != nil {
		logx.Ctx(ctx).Warn("保存通知基线失败", "err", err, "incident", incidentID)
	}
}

// notifyClosed 在实例收口（工单全部 closed / 人工拆空）时发 KindClosed。
//
// 与 KindResolved 分开（ADR 0001 §4）：resolved 是「现象消失」，closed 是
// 「这件事结束了、可复盘」。发研发（RoleDev），不给电话。
func (s *Server) notifyClosed(ctx context.Context, incidentID, rootName, ruleID string) {
	if incidentID == "" {
		return
	}
	ev := notify.Event{
		RootID: incidentID, RootName: rootName, Kind: notify.KindClosed,
		Severity: s.severityOfGroup(ctx, incidentID), Category: s.ruleNameOrID(ctx, ruleID), At: time.Now(),
		URL: s.incidentURL(incidentID),
	}
	s.dispatchNotify(ctx, ev)
}

func decodeDims(raw []byte) map[string]string {
	out := map[string]string{}
	if len(raw) == 0 {
		return out
	}
	// 只取四个认识键，未知键忽略 —— 与 dimsOf 同一口径。
	var all map[string]any
	if err := json.Unmarshal(raw, &all); err != nil {
		return out
	}
	for _, k := range []string{"cluster", "node", "service", "namespace"} {
		if v, ok := all[k].(string); ok && v != "" {
			out[k] = v
		}
	}
	return out
}
