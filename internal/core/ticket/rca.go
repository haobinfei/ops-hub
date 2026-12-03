package ticket

// 根因分析（RCA）需要工单侧提供两个写动作：把分析结果记进时间线，
// 以及把人工采纳的候选根因写回结论字段。
//
// 为什么收在 ticket 包里而不是让 rca 直接 UPDATE core_tickets：
// 这一层的约定是「跨包不读表」，写更不该跨包。rca 只调方法，表结构变了
// 也只改这里。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// SystemEvent 以「根因分析」的名义往工单时间线写一条事件。
//
// 调查完成 / 失败都要留痕：只写库不写时间线的话，用户在页面上只看到
// 「调查中」一直不结束，不知道后台其实已经失败了。
func (s *Store) SystemEvent(ctx context.Context, id, kind, body string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur string
	if err := tx.QueryRow(ctx, `SELECT status FROM core_tickets WHERE id = $1`, id).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := addEvent(ctx, tx, id, kind, "", "根因分析", body, cur, cur); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SetRootCause 把候选根因采纳为工单结论。
//
// 不区分工单状态：解决前采纳是「按这个方向处理」，解决后采纳是「结论修正」，
// 两种都合理，事件里能看出来是谁在什么时候改的。
//
// 只写 root_cause，不动 status —— 采纳结论不等于问题解决，
// 状态仍然由人显式推进（与告警恢复同一条原则）。
func (s *Store) SetRootCause(ctx context.Context, id, email, name, rootCause string) error {
	rootCause = strings.TrimSpace(rootCause)
	if rootCause == "" {
		return errors.New("根因不能为空")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur string
	if err := tx.QueryRow(ctx, `SELECT status FROM core_tickets WHERE id = $1 FOR UPDATE`, id).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE core_tickets SET root_cause = $2, updated_at = now() WHERE id = $1`,
		id, rootCause); err != nil {
		return err
	}
	body := fmt.Sprintf("采纳 AI 候选根因为根因结论：\n%s", rootCause)
	if err := addEvent(ctx, tx, id, "rca_accepted", email, name, body, cur, cur); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
