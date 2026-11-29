// Package ticket 是 core 的工单域。
//
// 数据从 portal 迁入（id 沿用原 UUID），此后只由本服务读写。
// 与 portal 的关系：迁完之后各写各的，不再有数据交集。
package ticket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Ticket struct {
	ID            string     `json:"id"`
	Code          string     `json:"code"`
	Title         string     `json:"title"`
	Description   string     `json:"description"`
	Status        string     `json:"status"`
	Severity      string     `json:"severity"`
	Source        string     `json:"source"`
	BusiGroupID   string     `json:"busi_group_id"`
	CreatorEmail  string     `json:"creator_email"`
	CreatorName   string     `json:"creator_name"`
	AssigneeEmail string     `json:"assignee_email"`
	AssigneeName  string     `json:"assignee_name"`
	RootCause     string     `json:"root_cause"`
	Resolution    string     `json:"resolution"`
	Review        string     `json:"review"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	AckedAt       *time.Time `json:"acknowledged_at,omitempty"`
	ResolvedAt    *time.Time `json:"resolved_at,omitempty"`
	ClosedAt      *time.Time `json:"closed_at,omitempty"`
}

var ErrNotFound = errors.New("工单不存在")

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const cols = `id::text, code, title, description, status, severity, source, busi_group_id,
              creator_email, creator_name, assignee_email, assignee_name,
              root_cause, resolution, review, created_at, updated_at,
              acknowledged_at, resolved_at, closed_at`

func scan(row pgx.Row) (*Ticket, error) {
	var t Ticket
	err := row.Scan(&t.ID, &t.Code, &t.Title, &t.Description, &t.Status, &t.Severity, &t.Source,
		&t.BusiGroupID, &t.CreatorEmail, &t.CreatorName, &t.AssigneeEmail, &t.AssigneeName,
		&t.RootCause, &t.Resolution, &t.Review, &t.CreatedAt, &t.UpdatedAt,
		&t.AckedAt, &t.ResolvedAt, &t.ClosedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// List 按业务组过滤。allowed 为空表示「什么组都不能看」。
// 过滤放在 SQL 里而不是查完再筛，是为了分页正确。
func (s *Store) List(ctx context.Context, allowed []string, status string, limit int) ([]*Ticket, error) {
	if len(allowed) == 0 {
		return []*Ticket{}, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT ` + cols + ` FROM core_tickets WHERE busi_group_id = ANY($1)`
	args := []any{allowed, limit}
	if status != "" {
		args = append(args, status)
		q += fmt.Sprintf(` AND status = $%d`, len(args))
	}
	q += ` ORDER BY created_at DESC LIMIT $2`

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*Ticket, 0, limit)
	for rows.Next() {
		t, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) Get(ctx context.Context, id string) (*Ticket, error) {
	return scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM core_tickets WHERE id = $1`, id))
}

func (s *Store) Count(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM core_tickets`).Scan(&n)
	return n, err
}
