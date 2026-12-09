package ticket

// 证据孤儿单的自动吸收。
//
// evidence 告警先落孤儿单（source=alert_evidence）是因为建单那一刻宿主还没出现。
// 宿主出现后如果一直不吸收，页面上就会同时挂着「证据暂存」和真正的故障单，
// 值班人得自己对时间线。
//
// 这里刻意做得保守：**只有候选宿主恰好一个时才并**。同团队里同时有两张
// 相关单（比如 node + dependency 都在响）时无法判断该挂谁，留给人工——
// 并错单比不并更难发现。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// AbsorbEvidence 尝试把一张孤儿单并入唯一宿主。返回宿主 id；没有唯一宿主
// 时返回空串（保持原样，等宿主出现或多候选人工消歧）。
func (s *Store) AbsorbEvidence(ctx context.Context, orphanID string) (string, error) {
	if s.faultTree == nil {
		return "", nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var team, class, code, rule, status, cluster string
	err = tx.QueryRow(ctx, `
		SELECT team_name, COALESCE(fault_class, ''), code, rule_name, status,
		       COALESCE(alert_labels->>'cluster', '')
		FROM core_tickets
		WHERE id = $1 AND source = 'alert_evidence' AND merged_into IS NULL
		FOR UPDATE`, orphanID).Scan(&team, &class, &code, &rule, &status, &cluster)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// 人工已经处理过（解决/关闭）的孤儿单不再自动并——那可能是他判断
	// 这条证据本身不值得跟。
	if status != "open" && status != "in_progress" {
		return "", nil
	}

	causes := s.faultTree.CauseOf(ctx, class)
	if len(causes) == 0 {
		return "", nil
	}
	hosts, err := absorbHosts(ctx, tx, team, cluster, causes, orphanID, s.absorbScopeMode())
	if err != nil {
		return "", err
	}
	if len(hosts) != 1 {
		return "", nil // 0 个：宿主还没出现；多个：无法判断，留人工
	}
	host := hosts[0]

	// 搬告警：孤儿单里通常只有一条，但按集合搬，将来多条也不会漏。
	if _, err := tx.Exec(ctx, `
		INSERT INTO core_ticket_alerts (
			ticket_id, fingerprint, rule_id, rule_name, app_id, app_service,
			status, value, fault_class, role, severity, target, labels,
			fired_at, recovered_at, rule_for_seconds, rule_note, first_seen, last_seen)
		SELECT $1, fingerprint, rule_id, rule_name, app_id, app_service,
		       status, value, fault_class, role, severity, target, labels,
		       fired_at, recovered_at, rule_for_seconds, rule_note, first_seen, last_seen
		FROM core_ticket_alerts WHERE ticket_id = $2
		ON CONFLICT (ticket_id, fingerprint) DO UPDATE
		SET status = EXCLUDED.status, value = EXCLUDED.value, last_seen = now(),
		    fault_class = EXCLUDED.fault_class, role = EXCLUDED.role,
		    labels = EXCLUDED.labels, recovered_at = EXCLUDED.recovered_at`,
		host, orphanID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM core_ticket_alerts WHERE ticket_id = $1`, orphanID); err != nil {
		return "", err
	}

	// 宿主多了规则 → 类别要重算。
	if _, err := tx.Exec(ctx, `
		UPDATE core_tickets
		SET fault_class = '', needs_eval = true, needs_eval_at = now(), updated_at = now()
		WHERE id = $1`, host); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE core_tickets
		SET status = 'closed', closed_at = now(), merged_into = $2, merged_at = now(), updated_at = now()
		WHERE id = $1`, orphanID, host); err != nil {
		return "", err
	}

	if err := addEvent(ctx, tx, host, "comment", "", "告警系统",
		fmt.Sprintf("吸收证据单 %s（规则 %s）：该告警原先找不到宿主，现并入本单作为证据。", code, rule),
		"", ""); err != nil {
		return "", err
	}
	if err := addEvent(ctx, tx, orphanID, "close", "", "告警系统",
		fmt.Sprintf("宿主工单已出现，本证据单自动并入（宿主 id=%s），关闭。", host),
		status, "closed"); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return host, nil
}

// absorbHosts 找候选宿主，最多取 2 个——调用方只需要知道「是否唯一」。
//
// 未关闭、上游类别还在 firing、6 小时内有活动的单；
// 不走 source='alert_evidence' 的孤儿单，避免证据单互相吸收成链。
//
// scopeMode 与 findHost 同一口径（0=同团队 / 1=按 cluster / 2=无团队），
// 保证"吸收"与"找宿主"两处不会一个按团队、一个按集群（那会让同一张孤儿单
// 在吸收阶段挂到与建单阶段不同的宿主上）。
func absorbHosts(ctx context.Context, tx pgx.Tx, team, cluster string, causes []string, orphanID string, scopeMode int) ([]string, error) {
	args := []any{team, orphanID, causes}
	scope := "t.team_name = $1"
	switch {
	case scopeMode >= 2: // 告警层无团队
		if strings.TrimSpace(cluster) != "" {
			args = append(args, cluster)
			scope = fmt.Sprintf("a.labels->>'cluster' = $%d", len(args))
		} else {
			scope = "true"
		}
	case scopeMode == 1 && strings.TrimSpace(cluster) != "":
		args = append(args, cluster)
		scope = fmt.Sprintf("a.labels->>'cluster' = $%d", len(args))
	}
	rows, err := tx.Query(ctx, fmt.Sprintf(`
		SELECT DISTINCT t.id::text
		FROM core_tickets t
		JOIN core_ticket_alerts a ON a.ticket_id = t.id
		WHERE %s
		  AND t.status IN ('open', 'in_progress')
		  AND t.source <> 'alert_evidence'
		  AND t.id <> $2::uuid
		  AND a.status = 'firing'
		  AND a.fault_class = ANY($3::text[])
		  AND a.last_seen > now() - interval '6 hours'
		LIMIT 2`, scope), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
