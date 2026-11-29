// Package approval 是 core 的审批域：跨域的待决策收件箱。
//
// 边界：这一包只管「一张审批单长什么样、怎么被批」，不关心作业/发布/资产
// 各自怎么执行 —— 那些域只负责把单子插进来，并在批准后收到回调。
package approval

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Param struct {
	K   string `json:"k"`
	V   string `json:"v"`
	Def string `json:"def"`
}

type Approval struct {
	ID          string    `json:"id"`
	Domain      string    `json:"d"`
	Title       string    `json:"t"`
	Requester   string    `json:"by"`
	RequesterID string    `json:"-"`
	Reason      string    `json:"reason"`
	Risk        string    `json:"risk"`
	Impact      string    `json:"impact"`
	Params      []Param   `json:"params"`
	Cap         string    `json:"cap"`
	Namespace   string    `json:"namespace"`
	SLAMinutes  int       `json:"sla"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"-"`
	WaitMinutes int       `json:"wait"`
}

var ErrNotFound = errors.New("审批单不存在")

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const cols = `id, domain, title, requester, coalesce(requester_id::text, ''), reason,
              risk, impact, params, cap, namespace, sla_minutes, status, created_at`

func scan(row pgx.Row) (*Approval, error) {
	var a Approval
	var raw []byte
	err := row.Scan(&a.ID, &a.Domain, &a.Title, &a.Requester, &a.RequesterID, &a.Reason,
		&a.Risk, &a.Impact, &raw, &a.Cap, &a.Namespace, &a.SLAMinutes, &a.Status, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a.Params); err != nil {
			return nil, err
		}
	}
	a.WaitMinutes = int(time.Since(a.CreatedAt).Minutes())
	return &a, nil
}

// ListPending 返回所有待决策的单子，按等待时长降序（等最久的先看）。
func (s *Store) ListPending(ctx context.Context) ([]*Approval, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+cols+` FROM core_approvals
		WHERE status = 'pending' ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*Approval, 0, 8)
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) Get(ctx context.Context, id string) (*Approval, error) {
	return scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM core_approvals WHERE id = $1`, id))
}

// Decide 用一条带条件的 UPDATE 完成状态迁移，避免并发下双批。
// 影响行数为 0 说明单子已经被别人处理过 —— 调用方要当作冲突处理。
func (s *Store) Decide(ctx context.Context, id, decision, by, comment string) (*Approval, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE core_approvals
		SET status = $2, decided_at = now(), decided_by = $3, comment = $4
		WHERE id = $1 AND status = 'pending'`, id, decision, by, comment)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrConflict
	}
	return s.Get(ctx, id)
}

var ErrConflict = errors.New("审批单已被处理")

// Create 给其他域用（作业/发布/资产发起审批时调用）。
func (s *Store) Create(ctx context.Context, a *Approval) (*Approval, error) {
	params, err := json.Marshal(a.Params)
	if err != nil {
		return nil, err
	}
	return scan(s.pool.QueryRow(ctx, `
		INSERT INTO core_approvals (domain, title, requester, reason, risk, impact, params, cap, namespace, sla_minutes)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING `+cols,
		a.Domain, a.Title, a.Requester, a.Reason, a.Risk, a.Impact, params, a.Cap, a.Namespace, a.SLAMinutes))
}

func (s *Store) Count(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM core_approvals`).Scan(&n)
	return n, err
}
