package ticket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrBadState = errors.New("当前状态不允许这个操作")
	ErrForbidden = errors.New("无权操作")
)

type Event struct {
	Kind       string    `json:"kind"`
	ActorEmail string    `json:"actor_email"`
	ActorName  string    `json:"actor_name"`
	Body       string    `json:"body"`
	FromStatus string    `json:"from_status"`
	ToStatus   string    `json:"to_status"`
	At         time.Time `json:"at"`
}

// NewTicket 是建单的入参。
type NewTicket struct {
	Title       string
	Description string
	BusiGroupID string
	Severity    string
	CreatorMail string
	CreatorName string
}

// Create 建一张手工工单，并写入 create 事件。
func (s *Store) Create(ctx context.Context, in NewTicket) (*Ticket, error) {
	if in.Severity == "" {
		in.Severity = "S3"
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO core_tickets (id, code, title, description, status, severity, source,
			busi_group_id, creator_email, creator_name)
		VALUES (gen_random_uuid(),
		        'INC-' || to_char(now(), 'YYYYMMDD') || '-' || lpad(nextval('core_ticket_code_seq')::text, 3, '0'),
		        $1, $2, 'open', $3, 'manual', $4, $5, $6)
		RETURNING id::text`,
		in.Title, in.Description, in.Severity, in.BusiGroupID, in.CreatorMail, in.CreatorName).Scan(&id)
	if err != nil {
		return nil, err
	}
	if err := addEvent(ctx, tx, id, "create", in.CreatorMail, in.CreatorName, "", "", "open"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// transition 是状态变更的公共骨架：带条件更新，防止并发下重复流转。
func (s *Store) transition(ctx context.Context, id, kind, actor, name, body string,
	from []string, to string, extraSet string, extraArgs ...any) (*Ticket, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur string
	err = tx.QueryRow(ctx, `SELECT status FROM core_tickets WHERE id = $1 FOR UPDATE`, id).Scan(&cur)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	ok := false
	for _, f := range from {
		if cur == f {
			ok = true
			break
		}
	}
	if !ok {
		return nil, fmt.Errorf("%w（当前 %s）", ErrBadState, cur)
	}

	q := `UPDATE core_tickets SET status = $2, updated_at = now()` + extraSet + ` WHERE id = $1`
	args := append([]any{id, to}, extraArgs...)
	if _, err := tx.Exec(ctx, q, args...); err != nil {
		return nil, err
	}
	if err := addEvent(ctx, tx, id, kind, actor, name, body, cur, to); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Claim 认领：open → in_progress，并把自己设为处理人。
func (s *Store) Claim(ctx context.Context, id, email, name string) (*Ticket, error) {
	return s.transition(ctx, id, "claim", email, name, "",
		[]string{"open"}, "in_progress",
		`, assignee_email = $3, assignee_name = $4, acknowledged_at = now()`, email, name)
}

// Resolve 解决：open/in_progress → resolved，记处理过程。
func (s *Store) Resolve(ctx context.Context, id, email, name, resolution string) (*Ticket, error) {
	if len([]rune(resolution)) < 4 {
		return nil, errors.New("处理过程至少写 4 个字")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur string
	if err := tx.QueryRow(ctx, `SELECT status FROM core_tickets WHERE id = $1 FOR UPDATE`, id).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if cur != "open" && cur != "in_progress" {
		return nil, fmt.Errorf("%w（当前 %s）", ErrBadState, cur)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE core_tickets SET status='resolved', resolution=$2, resolved_at=now(), updated_at=now()
		WHERE id=$1`, id, resolution); err != nil {
		return nil, err
	}
	if err := addEvent(ctx, tx, id, "resolve", email, name, resolution, cur, "resolved"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Close 关闭：resolved 才允许关；open/in_progress 直接关也接受，但记一笔。
func (s *Store) Close(ctx context.Context, id, email, name, note string) (*Ticket, error) {
	return s.transition(ctx, id, "close", email, name, note,
		[]string{"open", "in_progress", "resolved"}, "closed",
		`, closed_at = now()`)
}

// Comment 加一条评论，不改状态。
func (s *Store) Comment(ctx context.Context, id, email, name, body string) error {
	if len([]rune(body)) < 1 {
		return errors.New("评论不能为空")
	}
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
	if err := addEvent(ctx, tx, id, "comment", email, name, body, cur, cur); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Events 返回一张工单的活动流，按时间正序（详情页从上往下读）。
func (s *Store) Events(ctx context.Context, id string) ([]Event, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT kind, actor_email, actor_name, body, from_status, to_status, at
		FROM core_ticket_events WHERE ticket_id = $1 ORDER BY at`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Event, 0, 8)
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Kind, &e.ActorEmail, &e.ActorName, &e.Body, &e.FromStatus, &e.ToStatus, &e.At); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func addEvent(ctx context.Context, tx pgx.Tx, ticketID, kind, email, name, body, from, to string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO core_ticket_events (ticket_id, kind, actor_email, actor_name, body, from_status, to_status)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`, ticketID, kind, email, name, body, from, to)
	return err
}
