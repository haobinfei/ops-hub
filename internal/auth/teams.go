package auth

// 团队（groups）与成员（group_members）管理。
//
// 团队是成员的真相源：一个人可属多团队（group_members 联合主键），
// 负责人是成员的一种角色（role=owner），不是独立的 owner 字段。
// 这里只做团队的读写；团队的「资源作用域」（哪些集群的哪些 namespace 归它管）
// 在 core 侧的 core_team_ns（(cluster, namespace) → 团队名）。

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Team 一个团队。
type Team struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Source      string   `json:"source"` // manual / feishu / ldap
	Members     []Member `json:"members"`
}

// Member 团队的一个成员。Role 是 member / owner。
type Member struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Name   string `json:"name"`
	Role   string `json:"role"` // owner / member
}

var (
	errTeamNotFound = errors.New("团队不存在")
	errUserNotFound = errors.New("用户不存在")
)

// ListTeams 列全部团队（含成员）。
func (s *Store) ListTeams(ctx context.Context) ([]*Team, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, name, description, coalesce(source,'manual')
		FROM groups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Team
	for rows.Next() {
		var t Team
		if err := rows.Scan(&t.ID, &t.Name, &t.Description, &t.Source); err != nil {
			return nil, err
		}
		t.Members = []Member{}
		out = append(out, &t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, t := range out {
		if err := s.teamMembers(ctx, t); err != nil {
			return nil, err
		}
	}
	return out, nil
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
		var m Member
		if err := rows.Scan(&m.UserID, &m.Email, &m.Name, &m.Role); err != nil {
			return err
		}
		t.Members = append(t.Members, m)
	}
	return rows.Err()
}

// TeamByName 按名字查团队（team 名 = 团队 id，如 serving）。
func (s *Store) TeamByName(ctx context.Context, name string) (*Team, error) {
	var t Team
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, name, description, coalesce(source,'manual')
		FROM groups WHERE name = $1`, name).Scan(&t.ID, &t.Name, &t.Description, &t.Source)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errTeamNotFound
	}
	if err != nil {
		return nil, err
	}
	t.Members = []Member{}
	if err := s.teamMembers(ctx, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// AddMember 加成员（或改角色）。role 是 owner / member。
//
// 定位用户支持三种写法（按优先级）：
//
//	精确 uuid → 精确 email → 精确 name（同名会报错，强制用 email 消歧）
//
// 人记不住 uuid，所以把 email/name 放进来，uuid 只是兜底。
func (s *Store) AddMember(ctx context.Context, teamID, userRef, role string) error {
	if role != "owner" && role != "member" {
		return errors.New("role 只能是 owner 或 member")
	}
	userID, err := s.resolveUserID(ctx, userRef)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO group_members (user_id, group_id, role) VALUES ($1, $2, $3)
		ON CONFLICT (user_id, group_id) DO UPDATE SET role = EXCLUDED.role`,
		userID, teamID, role)
	return err
}

// resolveUserID 把一个「用户引用」解析成 user_id。
func (s *Store) resolveUserID(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errUserNotFound
	}
	// 1) 先当 uuid 精确查（uuid 里没有 @，email 里一定有 @，天然区分）
	if !strings.Contains(ref, "@") {
		var id string
		err := s.pool.QueryRow(ctx, `SELECT id::text FROM users WHERE id::text = $1`, ref).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	// 2) 精确 email
	if strings.Contains(ref, "@") {
		var id string
		err := s.pool.QueryRow(ctx, `SELECT id::text FROM users WHERE email = $1`, ref).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	// 3) 精确 name（同名多个人时返回错误，逼人用 email 消歧）
	rows, err := s.pool.Query(ctx, `SELECT id::text FROM users WHERE name = $1`, ref)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	if len(ids) == 1 {
		return ids[0], nil
	}
	if len(ids) > 1 {
		return "", errors.New("有多个同名用户，请用邮箱精确定位")
	}
	return "", errUserNotFound
}

// RemoveMember 移除成员。
func (s *Store) RemoveMember(ctx context.Context, teamID, userID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM group_members WHERE user_id = $1 AND group_id = $2`, userID, teamID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errTeamNotFound
	}
	return nil
}

// ErrTeamExists 团队已存在（CreateTeam 的严格创建语义：重名不覆盖）。
var ErrTeamExists = errors.New("团队已存在")

// validTeamName 团队名的唯一规则：1–64 位小写字母、数字、-、_。
// 团队名同时是工单/告警/权限里的归属值（如 serving/platform），建好后不可改名；
// 与 core 侧 validID、前端 TEAM_NAME_RE 同口径，规则只此一份，改就三处一起改。
func validTeamName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// CreateTeam 建团队（严格创建：重名返回 ErrTeamExists，不覆盖已有团队）。
// groups 表是团队的唯一身份（authd 拿它产 OIDC groups claim），所以创建入口
// 统一在 authd；core 只转发并记审计。source 固定 manual（feishu/ldap 由同步写入）。
func (s *Store) CreateTeam(ctx context.Context, name, description string) (*Team, error) {
	var t Team
	err := s.pool.QueryRow(ctx, `
		INSERT INTO groups (name, description, source) VALUES ($1, $2, 'manual')
		RETURNING id::text, name, coalesce(source,'manual')`,
		name, description).
		Scan(&t.ID, &t.Name, &t.Source)
	if err != nil {
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "23505" {
			return nil, ErrTeamExists
		}
		return nil, err
	}
	t.Members = []Member{}
	return &t, nil
}

// ---------- handlers ----------

type teamDTO struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Source      string      `json:"source"`
	Members     []memberDTO `json:"members"`
}

type memberDTO struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Name   string `json:"name"`
	Role   string `json:"role"`
}

func teamToDTO(t *Team) teamDTO {
	d := teamDTO{ID: t.ID, Name: t.Name, Description: t.Description, Source: t.Source, Members: []memberDTO{}}
	for _, m := range t.Members {
		d.Members = append(d.Members, memberDTO{UserID: m.UserID, Email: m.Email, Name: m.Name, Role: m.Role})
	}
	return d
}

func (s *Server) handleListTeams(w http.ResponseWriter, r *http.Request) {
	teams, err := s.store.ListTeams(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "查询团队失败")
		return
	}
	out := make([]teamDTO, 0, len(teams))
	for _, t := range teams {
		out = append(out, teamToDTO(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"teams": out})
}

type memberReq struct {
	UserID string `json:"user_id"` // 兼容旧字段
	Email  string `json:"email"`
	Name   string `json:"name"`
	Ref    string `json:"ref"` // 通用引用：uuid / email / name 都行
	Role   string `json:"role"`
}

func (s *Server) handleAddMember(w http.ResponseWriter, r *http.Request) {
	teamID := r.PathValue("id")
	var req memberReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	// 定位用户的引用：优先 ref，其次 email/name，最后 user_id（旧字段）
	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		ref = strings.TrimSpace(req.Email)
	}
	if ref == "" {
		ref = strings.TrimSpace(req.Name)
	}
	if ref == "" {
		ref = strings.TrimSpace(req.UserID)
	}
	if ref == "" {
		writeErr(w, http.StatusBadRequest, "要提供 email 或 name 或 user_id")
		return
	}
	if req.Role == "" {
		req.Role = "member"
	}
	if err := s.store.AddMember(r.Context(), teamID, ref, req.Role); err != nil {
		switch {
		case errors.Is(err, errUserNotFound):
			writeErr(w, http.StatusNotFound, "用户不存在")
		case err != nil && strings.Contains(err.Error(), "role"):
			writeErr(w, http.StatusBadRequest, err.Error())
		default:
			writeErr(w, http.StatusInternalServerError, "加成员失败")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleFindUsers 按 email/name 搜用户，给「加成员」下拉用。
func (s *Server) handleFindUsers(w http.ResponseWriter, r *http.Request) {
	kw := strings.TrimSpace(r.URL.Query().Get("q"))
	if kw == "" {
		writeJSON(w, http.StatusOK, map[string]any{"users": []userDTO{}})
		return
	}
	users, err := s.store.FindUsers(r.Context(), kw, 20)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "搜用户失败")
		return
	}
	out := make([]userDTO, 0, len(users))
	for _, u := range users {
		out = append(out, toDTO(u))
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

func (s *Server) handleRemoveMember(w http.ResponseWriter, r *http.Request) {
	teamID := r.PathValue("id")
	userID := r.PathValue("user_id")
	if err := s.store.RemoveMember(r.Context(), teamID, userID); err != nil {
		if errors.Is(err, errTeamNotFound) {
			writeErr(w, http.StatusNotFound, "成员不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, "移除失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type createTeamReq struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// handleCreateTeam 建团队（严格创建）。core 的 POST /api/v1/teams 转发到这里；
// 直接调 authd 的调用方也走同一入口，校验与重名语义只有这一份。
func (s *Server) handleCreateTeam(w http.ResponseWriter, r *http.Request) {
	var req createTeamReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validTeamName(name) {
		writeErr(w, http.StatusBadRequest, "团队名只能用 1–64 位小写字母、数字和 - _")
		return
	}
	t, err := s.store.CreateTeam(r.Context(), name, strings.TrimSpace(req.Description))
	if err != nil {
		if errors.Is(err, ErrTeamExists) {
			writeErr(w, http.StatusConflict, "团队已存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, "创建失败")
		return
	}
	writeJSON(w, http.StatusCreated, teamToDTO(t))
}
