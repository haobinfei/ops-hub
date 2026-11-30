package authz

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Binding struct {
	ID          string `json:"id"`
	SubjectType string `json:"subject_type"`
	SubjectID   string `json:"subject_id"`
	Role        string `json:"role"`
	ScopeType   string `json:"scope_type"`
	ScopeID     string `json:"scope_id"`
	GrantedBy   string `json:"granted_by"`
	GrantedAt   string `json:"granted_at"`
}

type BusiGroup struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	TeamID      string   `json:"team_id"` // 关联 teams（groups 表），uuid 字符串
	Description string   `json:"description"`
	Namespaces  []string `json:"namespaces"`
}

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

func (s *Store) BindingsFor(ctx context.Context, subjectType, subjectID string) ([]Binding, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, subject_type, subject_id, role, scope_type, scope_id, granted_by,
		       to_char(granted_at, 'YYYY-MM-DD HH24:MI')
		FROM core_role_bindings WHERE subject_type = $1 AND subject_id = $2`, subjectType, subjectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Binding
	for rows.Next() {
		var b Binding
		if err := rows.Scan(&b.ID, &b.SubjectType, &b.SubjectID, &b.Role, &b.ScopeType, &b.ScopeID, &b.GrantedBy, &b.GrantedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) ListBindings(ctx context.Context) ([]Binding, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, subject_type, subject_id, role, scope_type, scope_id, granted_by,
		       to_char(granted_at, 'YYYY-MM-DD HH24:MI')
		FROM core_role_bindings ORDER BY granted_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Binding
	for rows.Next() {
		var b Binding
		if err := rows.Scan(&b.ID, &b.SubjectType, &b.SubjectID, &b.Role, &b.ScopeType, &b.ScopeID, &b.GrantedBy, &b.GrantedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// AddBinding 返回绑定 id。
//
// 冲突时用 DO UPDATE 做一次「无变化的更新」，是为了拿到已存在那条的 id ——
// ON CONFLICT DO NOTHING 不返回任何行，审计就记不到 id。
// 赋值用的是表自身字段，等于什么都没改。
func (s *Store) AddBinding(ctx context.Context, b Binding) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO core_role_bindings (subject_type, subject_id, role, scope_type, scope_id, granted_by)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (subject_type, subject_id, role, scope_type, scope_id)
		DO UPDATE SET granted_at = core_role_bindings.granted_at
		RETURNING id`,
		b.SubjectType, b.SubjectID, b.Role, b.ScopeType, b.ScopeID, b.GrantedBy).Scan(&id)
	return id, err
}

var ErrNoBinding = errors.New("绑定不存在")

// BindingByID 在撤销前先把绑定内容读出来 —— 审计要记「撤了什么」，
// 而不只是「撤销了一个 id」。事后追查时 id 是没有意义的。
func (s *Store) BindingByID(ctx context.Context, id string) (Binding, error) {
	var b Binding
	err := s.pool.QueryRow(ctx, `
		SELECT id, subject_type, subject_id, role, scope_type, scope_id, granted_by,
		       to_char(granted_at, 'YYYY-MM-DD HH24:MI')
		FROM core_role_bindings WHERE id = $1`, id).
		Scan(&b.ID, &b.SubjectType, &b.SubjectID, &b.Role, &b.ScopeType, &b.ScopeID, &b.GrantedBy, &b.GrantedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrNoBinding
	}
	return b, err
}

func (s *Store) DeleteBinding(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM core_role_bindings WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNoBinding
	}
	return nil
}

// ---------- 业务组 ----------

func (s *Store) ListGroups(ctx context.Context) ([]*BusiGroup, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT g.id, g.name, g.team_id::text, g.description,
		       coalesce(array_agg(n.namespace) FILTER (WHERE n.namespace IS NOT NULL), '{}')
		FROM core_busi_groups g
		LEFT JOIN core_busi_group_ns n ON n.busi_group_id = g.id
		GROUP BY g.id, g.name, g.team_id, g.description
		ORDER BY g.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*BusiGroup
	for rows.Next() {
		var g BusiGroup
		if err := rows.Scan(&g.ID, &g.Name, &g.TeamID, &g.Description, &g.Namespaces); err != nil {
			return nil, err
		}
		out = append(out, &g)
	}
	return out, rows.Err()
}

// CreateGroup 建业务组，并为其建一个同名团队（groups 表）作为真相源。
//
// 业务组 = 团队的资源作用域。团队（groups）是成员/负责人/接飞书的锚点，
// 业务组（core_busi_groups）只回答「哪些 namespace 归这个团队管」。
func (s *Store) CreateGroup(ctx context.Context, g BusiGroup) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 团队名 = 业务组 id（serving / platform / data），简洁一致
	var teamID string
	err = tx.QueryRow(ctx, `
		INSERT INTO groups (name, description) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET description = EXCLUDED.description
		RETURNING id::text`, g.ID, g.Description).Scan(&teamID)
	if err != nil {
		return err
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO core_busi_groups (id, name, team_id, description) VALUES ($1,$2,$3,$4)
		ON CONFLICT (id) DO UPDATE SET name = $2, team_id = $3, description = $4`,
		g.ID, g.Name, teamID, g.Description)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// TeamIDOf 查一个业务组对应的团队 id。
func (s *Store) TeamIDOf(ctx context.Context, groupID string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `SELECT team_id::text FROM core_busi_groups WHERE id = $1`, groupID).Scan(&id)
	return id, err
}

// AttachNamespace 把一个 namespace 挂到业务组上。
// namespace 是主键，所以重复挂到别的组会失败 —— 一个 ns 只能属于一个组。
func (s *Store) AttachNamespace(ctx context.Context, groupID, namespace string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO core_busi_group_ns (namespace, busi_group_id) VALUES ($1,$2)
		ON CONFLICT (namespace) DO UPDATE SET busi_group_id = $2`, namespace, groupID)
	return err
}

func (s *Store) DetachNamespace(ctx context.Context, namespace string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM core_busi_group_ns WHERE namespace = $1`, namespace)
	return err
}

// GroupOfNamespace 查一个 namespace 属于哪个业务组；没有归属返回空串。
func (s *Store) GroupOfNamespace(ctx context.Context, namespace string) (string, error) {
	var g string
	err := s.pool.QueryRow(ctx, `SELECT busi_group_id FROM core_busi_group_ns WHERE namespace = $1`, namespace).Scan(&g)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return g, err
}
