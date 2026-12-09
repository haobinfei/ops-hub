package core

// 证据孤儿单的自动吸收循环。
//
// 只做「找单 + 调用」：合并细节在 ticket.AbsorbEvidence 里（表操作留在
// ticket 包，跨包不读表）。每分钟一批、最多 20 张，避免一次把积压全并了——
// 万一判断有误，还能从时间线里看出是哪一批。
//
// 吸收是幂等的：merged_into 已写就不再处理，重复跑不会二次合并。

import (
	"context"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

func (s *Server) startOrphanAbsorb(ctx context.Context) {
	go func() {
		t := time.NewTicker(60 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.absorbOrphans(ctx)
		}
	}()
}

func (s *Server) absorbOrphans(ctx context.Context) {
	if s.faultTree == nil {
		return
	}
	rows, err := s.db.Query(ctx, `
		SELECT id::text FROM core_tickets
		WHERE source = 'alert_evidence'
		  AND merged_into IS NULL
		  AND status IN ('open', 'in_progress')
		ORDER BY created_at
		LIMIT 20`)
	if err != nil {
		logx.Error("吸收证据单：查询失败", "err", err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
	}
	rows.Close()

	for _, id := range ids {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		host, err := s.tickets.AbsorbEvidence(cctx, id)
		cancel()
		if err != nil {
			logx.Errorf("吸收证据单失败 orphan=%s: %v", id, err)
			continue
		}
		if host != "" {
			logx.Infof("证据单已并入宿主 orphan=%s host=%s", id, host)
		}
	}
}
