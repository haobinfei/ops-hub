// Package approval 是 core 的审批域：跨域的待决策收件箱。
//
// 边界：这一包只管「一张审批单长什么样、怎么被批」，不关心作业/发布/资产
// 各自怎么执行 —— 那些域只负责把单子插进来，并在批准后收到回调。
//
// 支持两种审批强度（由发起方声明 required_approvals）：
//   1 人 —— 常规作业
//   2 人 —— 高风险（清缓存、重启服务）
// **同一个人不能占两个名额**：那是单人审批，不是双人。
// **一张驳回即终结**：不需要凑够两个人反对才有结论。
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

type Decision struct {
	By       string    `json:"by"`
	Decision string    `json:"decision"`
	Comment  string    `json:"comment"`
	At       time.Time `json:"at"`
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

	// Required 需要几个人批；Got 已经批了几个人。
	Required  int        `json:"required"`
	Got       int        `json:"got"`
	Decisions []Decision `json:"decisions"`
	// Ref 这张单对应的对象（作业就是 run id），批完由对应域据此启动。
	Ref string `json:"ref"`
}

var ErrNotFound = errors.New("审批单不存在")
var ErrConflict = errors.New("审批单已被处理")
var ErrAlreadyDecided = errors.New("你已经批过这张单了")

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const cols = `id, domain, title, requester, coalesce(requester_id::text, ''), reason,
              risk, impact, params, cap, namespace, sla_minutes, status, created_at,
              required_approvals, ref`

func scan(row pgx.Row) (*Approval, error) {
	var a Approval
	var raw []byte
	err := row.Scan(&a.ID, &a.Domain, &a.Title, &a.Requester, &a.RequesterID, &a.Reason,
		&a.Risk, &a.Impact, &raw, &a.Cap, &a.Namespace, &a.SLAMinutes, &a.Status, &a.CreatedAt,
		&a.Required, &a.Ref)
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
	if a.Required < 1 {
		a.Required = 1
	}
	a.Decisions = []Decision{}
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, a := range out {
		_ = s.fillProgress(ctx, a)
	}
	return out, nil
}

func (s *Store) Get(ctx context.Context, id string) (*Approval, error) {
	a, err := scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM core_approvals WHERE id = $1`, id))
	if err != nil {
		return nil, err
	}
	_ = s.fillProgress(ctx, a)
	return a, nil
}

// fillProgress 补上「已经几个人批了」以及每个人的批语。
func (s *Store) fillProgress(ctx context.Context, a *Approval) error {
	rows, err := s.pool.Query(ctx, `
		SELECT decided_by, decision, comment, at
		FROM core_approval_decisions WHERE approval_id = $1 ORDER BY at`, a.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	a.Got = 0
	for rows.Next() {
		var d Decision
		if err := rows.Scan(&d.By, &d.Decision, &d.Comment, &d.At); err != nil {
			return err
		}
		if d.Decision == "approve" {
			a.Got++
		}
		a.Decisions = append(a.Decisions, d)
	}
	return rows.Err()
}

// Decide 记一次决策。
//
// 语义（三个都必须成立，缺一个审批就形同虚设）：
//   - 一人一票：同一个人不能重复占名额
//   - 驳回即终结：不需要凑够 N 个反对
//   - 凑够 N 个同意才算 approved，否则仍是 pending
//
// 并发下靠唯一索引 + 条件 UPDATE 兜底：两个审批人同时点「通过」时，
// 一个成功写入决策，另一个撞唯一索引返回冲突，不会把票数算重。
func (s *Store) Decide(ctx context.Context, id, decision, by, byID, comment string) (*Approval, error) {
	cur, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if cur.Status != "pending" {
		return nil, ErrConflict
	}

	tag, err := s.pool.Exec(ctx, `
		INSERT INTO core_approval_decisions (approval_id, decided_by, decided_by_id, decision, comment)
		VALUES ($1, $2, nullif($3,'')::uuid, $4, $5)
		ON CONFLICT (approval_id, decided_by) DO NOTHING`,
		id, by, byID, decision, comment)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrAlreadyDecided
	}

	if decision == "reject" {
		if _, err := s.pool.Exec(ctx, `
			UPDATE core_approvals SET status='rejected', decided_at=now(), decided_by=$2, comment=$3
			WHERE id=$1 AND status='pending'`, id, by, comment); err != nil {
			return nil, err
		}
		return s.Get(ctx, id)
	}

	// 票数够了才放行。required 取自单子本身，不信任客户端。
	if _, err := s.pool.Exec(ctx, `
		UPDATE core_approvals a
		SET status='approved', decided_at=now(), decided_by=$2, comment=$3
		WHERE a.id=$1 AND a.status='pending'
		  AND (SELECT count(*) FROM core_approval_decisions d
		       WHERE d.approval_id=a.id AND d.decision='approve') >= a.required_approvals`,
		id, by, comment); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Create 给其他域用（作业/发布/资产发起审批时调用）。
func (s *Store) Create(ctx context.Context, a *Approval) (*Approval, error) {
	params, err := json.Marshal(a.Params)
	if err != nil {
		return nil, err
	}
	if a.Required < 1 {
		a.Required = 1
	}
	return scan(s.pool.QueryRow(ctx, `
		INSERT INTO core_approvals (domain, title, requester, requester_id, reason, risk, impact,
		                           params, cap, namespace, sla_minutes, required_approvals, ref)
		VALUES ($1,$2,$3,nullif($4,'')::uuid,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING `+cols,
		a.Domain, a.Title, a.Requester, a.RequesterID, a.Reason, a.Risk, a.Impact,
		params, a.Cap, a.Namespace, a.SLAMinutes, a.Required, a.Ref))
}

func (s *Store) Count(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM core_approvals`).Scan(&n)
	return n, err
}

// Reject 给发起方撤销用：作业被取消时，把挂着的审批单一并关掉，
// 否则审批人会在收件箱里看到一张永远不会生效的单子。
func (s *Store) Reject(ctx context.Context, id, by, comment string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE core_approvals SET status='rejected', decided_at=now(), decided_by=$2, comment=$3
		WHERE id=$1 AND status='pending'`, id, by, comment)
	return err
}
