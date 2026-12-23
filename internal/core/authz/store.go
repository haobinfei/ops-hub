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

// TeamNamespace 团队的资源作用域：某个集群下的某个 namespace。
// Cluster 为 "*" 表示通配所有集群（存量数据迁移而来，也用于跨集群统一管理的资源）。
type TeamNamespace struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
}

// Team 团队。团队概念已消掉：团队（groups 表）是唯一身份，
// 它既管成员（group_members）又管资源作用域（core_team_ns）。
type Team struct {
	ID          string          `json:"id"`   // groups.id 的 uuid 字符串
	Name        string          `json:"name"` // groups.name，如 serving/platform
	Description string          `json:"description"`
	Source      string          `json:"source"` // manual / feishu / ldap
	Namespaces  []TeamNamespace `json:"namespaces"`
	Members     []TeamMember    `json:"members"`
}

// TeamMember 团队成员（负责人是 role=owner 的成员）。
type TeamMember struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Name   string `json:"name"`
	Role   string `json:"role"`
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

	out := []Binding{}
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

	out := []Binding{}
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

// ---------- 团队 ----------

func (s *Store) ListTeams(ctx context.Context) ([]*Team, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, name, description, coalesce(source,'manual')
		FROM groups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []*Team{}
	for rows.Next() {
		var g Team
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &g.Source); err != nil {
			return nil, err
		}
		g.Members = []TeamMember{}
		g.Namespaces = []TeamNamespace{}
		out = append(out, &g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, t := range out {
		if err := s.teamMembers(ctx, t); err != nil {
			return nil, err
		}
		if err := s.teamNamespaces(ctx, t); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) teamNamespaces(ctx context.Context, t *Team) error {
	rows, err := s.pool.Query(ctx, `
		SELECT cluster, namespace FROM core_team_ns
		WHERE team_name = $1 ORDER BY cluster, namespace`, t.Name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sc TeamNamespace
		if err := rows.Scan(&sc.Cluster, &sc.Namespace); err != nil {
			return err
		}
		t.Namespaces = append(t.Namespaces, sc)
	}
	return rows.Err()
}

func (s *Store) teamMembers(ctx context.Context, t *Team) error {
	rows, err := s.pool.Query(ctx, `
		SELECT m.user_id::text, u.email, u.name, m.role
		FROM group_members m
		JOIN users u ON u.id = m.user_id
		WHERE m.group_id = $1
		ORDER BY (m.role = 'owner') DESC, u.name`, t.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var m TeamMember
		if err := rows.Scan(&m.UserID, &m.Email, &m.Name, &m.Role); err != nil {
			return err
		}
		t.Members = append(t.Members, m)
	}
	return rows.Err()
}

// ErrTeamExists 团队已存在（CreateTeam 的严格创建语义：重名不覆盖）。
var ErrTeamExists = errors.New("团队已存在")

// CreateTeam 建团队。团队是唯一身份，直接写 groups 表。
// name 就是团队的标识（serving/platform），也是工单/告警/权限里的归属值。
//
// 严格创建：重名返回 ErrTeamExists（不覆盖已有团队，也不改它的描述）。
// 需要「没有就建、有就更新描述」的幂等语义请用 EnsureTeam（seed 用）。
func (s *Store) CreateTeam(ctx context.Context, t Team) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO groups (name, description) VALUES ($1, $2)`,
		t.Name, t.Description)
	if err != nil {
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "23505" {
			return ErrTeamExists
		}
		return err
	}
	return nil
}

// EnsureTeam 幂等确保团队存在（seed 用）：同名已存在时只更新 description。
func (s *Store) EnsureTeam(ctx context.Context, t Team) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO groups (name, description) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET description = EXCLUDED.description`,
		t.Name, t.Description)
	return err
}

// TeamByName 查团队（含 namespace 列表）。
func (s *Store) TeamByName(ctx context.Context, name string) (*Team, error) {
	var t Team
	err := s.pool.QueryRow(ctx, `
		SELECT g.id::text, g.name, g.description, coalesce(g.source,'manual')
		FROM groups g WHERE g.name = $1`, name).
		Scan(&t.ID, &t.Name, &t.Description, &t.Source)
	if err != nil {
		return nil, err
	}
	t.Namespaces = []TeamNamespace{}
	if err := s.teamNamespaces(ctx, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// AttachNamespace 把一个 (集群, namespace) 挂到团队上。
// (cluster, namespace) 是主键：同一集群的同名 namespace 只能属于一个团队；
// 不同集群的同名 namespace 可以归不同团队；cluster='*' 表示通配所有集群。
func (s *Store) AttachNamespace(ctx context.Context, teamName, cluster, namespace string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO core_team_ns (cluster, namespace, team_name) VALUES ($1,$2,$3)
		ON CONFLICT (cluster, namespace) DO UPDATE SET team_name = EXCLUDED.team_name`,
		cluster, namespace, teamName)
	return err
}

func (s *Store) DetachNamespace(ctx context.Context, cluster, namespace string) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM core_team_ns WHERE cluster = $1 AND namespace = $2`, cluster, namespace)
	return err
}

// TeamOfNamespace 查一个 (集群, namespace) 属于哪个团队；没有归属返回空串。
// 精确的 (cluster, namespace) 优先于 cluster='*' 的通配行。
func (s *Store) TeamOfNamespace(ctx context.Context, cluster, namespace string) (string, error) {
	var g string
	err := s.pool.QueryRow(ctx, `
		SELECT team_name FROM core_team_ns
		WHERE namespace = $2 AND cluster IN ($1, '*')
		ORDER BY (cluster = $1) DESC
		LIMIT 1`, cluster, namespace).Scan(&g)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return g, err
}
