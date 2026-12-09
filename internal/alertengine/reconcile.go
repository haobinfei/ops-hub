package alertengine

// Redis 状态 ↔ core_alert_events 的对账。
//
// 页面上的告警状态完全由 core_alert_events 的最新一条决定，而状态机在 Redis。
// 两边一旦不一致，页面就会说谎，而且是静默的：
//
//	DB 有 firing、Redis 没状态 → 引擎不认得它，resolved 永远发不出来 → 幽灵告警
//	Redis 在 firing、DB 没记录 → 引擎以为已经报过，不再发事件 → 漏报
//
// 会出现的场景：Redis 丢数据（重启无持久化/淘汰/手动清/TTL 24h）、
// 写库失败（firing 漏报 / resolved 幽灵）、更早版本删规则不清理留下的孤儿。
//
// 所以既要启动时跑一次，也要定时跑 —— 运行期间同样会漂。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// ReconcileStats 一次对账修了什么。
type ReconcileStats struct {
	// Resolved DB 有 firing、引擎已无状态 → 补 resolved 摘掉（幽灵告警）
	Resolved int
	// Reset 引擎在 firing、DB 没有记录 → 重置状态，下一轮重走 for（防止漏报）
	Reset int
}

func (s ReconcileStats) Fixed() int { return s.Resolved + s.Reset }

const (
	staleAfter = 2 * time.Minute
)

// staleAfter 状态多久没被评估过，才认定它确实丢了记录。
//
// 反向对账要跳过刚触发的 series：状态先写、事件后投（同一轮里差几毫秒），
// 对账如果正好卡在这个缝里，会把一条刚发出的告警又重置一遍。

// Reconcile 双向对账。只处理本副本负责的规则（分片），避免多副本重复修。
func Reconcile(ctx context.Context, db *pgxpool.Pool, st *StateStore, sink Sink, shard Shard) (ReconcileStats, error) {
	var stats ReconcileStats

	// ── 1. 取库里当前的 firing（每个 fingerprint 只看最新一条）──
	rows, err := db.Query(ctx, `
		SELECT fingerprint, rule_id, rule_name, team_name
		FROM (
			SELECT DISTINCT ON (fingerprint)
			       fingerprint, rule_id, rule_name, team_name, status
			FROM core_alert_events
			ORDER BY fingerprint, at DESC
		) latest
		WHERE status = 'firing'`)
	if err != nil {
		return stats, fmt.Errorf("读取 firing 记录失败: %w", err)
	}
	type firingRec struct{ ruleID, ruleName, team string }
	// key 用**裸指纹**：库里存的是 ticketFingerprint 拼好的 ruleID/fp，
	// 而 Redis 的状态 key 和 Sink 入参用的都是裸 fp。直接拿库里的值去查状态
	// 永远查不到，交给 Sink 还会被再拼一次 ruleID（ruleID/ruleID/fp），
	// 补出来的 resolved 写到别的键上——幽灵照样修不掉。
	dbFiring := map[string]firingRec{}
	for rows.Next() {
		var fullFP string
		var rec firingRec
		if err := rows.Scan(&fullFP, &rec.ruleID, &rec.ruleName, &rec.team); err != nil {
			rows.Close()
			return stats, err
		}
		bare := strings.TrimPrefix(fullFP, rec.ruleID+"/")
		dbFiring[bare] = rec
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return stats, err
	}

	// ── 2. 正向：库里有、引擎没了 → 补 resolved ──
	for fp, rec := range dbFiring {
		if shard.Total > 1 && !shard.Owns(rec.ruleID) {
			continue
		}
		exists, err := st.Exists(ctx, rec.ruleID, fp)
		if err != nil {
			logx.Errorf("对账：读状态失败 %s/%s: %v", rec.ruleID, fp, err)
			continue
		}
		if exists {
			continue
		}
		ev := Event{
			Rule:        Rule{ID: rec.ruleID, Name: rec.ruleName, TeamName: rec.team},
			Fingerprint: fp,
			At:          time.Now(),
		}
		if err := sink.Resolve(ctx, ev); err != nil {
			logx.Errorf("对账：补发 resolved 失败 %s/%s: %v", rec.ruleID, fp, err)
			continue
		}
		stats.Resolved++
	}

	// ── 3. 反向：引擎在 firing、库里没有 → 重置状态重新走一遍 ──
	//
	// 不直接补发 firing：状态里没有原始 labels，补出来的事件没有 app_id、
	// 聚不到应用上，等于造了一条没法归因的记录。重置更干净 —— 下一轮评估
	// 条件若仍满足，会带着完整标签重新触发；若已恢复，自然 inactive。
	states, err := st.ActiveStates(ctx, 0)
	if err != nil {
		return stats, fmt.Errorf("读取活跃状态失败: %w", err)
	}
	for _, s := range states {
		if s.State != "firing" {
			continue
		}
		if shard.Total > 1 && !shard.Owns(s.RuleID) {
			continue
		}
		if _, ok := dbFiring[s.Fingerprint]; ok {
			continue
		}
		if !s.LastEval.IsZero() && time.Since(s.LastEval) < staleAfter {
			continue // 刚触发的，事件可能还在路上
		}
		if err := st.Reset(ctx, s.RuleID, s.Fingerprint); err != nil {
			logx.Errorf("对账：重置状态失败 %s/%s: %v", s.RuleID, s.Fingerprint, err)
			continue
		}
		stats.Reset++
	}

	return stats, nil
}
