package auth

// 团队（groups）与成员（group_members）管理。
//
// 团队是成员的真相源：一个人可属多团队（group_members 联合主键），
// 负责人是成员的一种角色（role=owner），不是独立的 owner 字段。
// 这里只做团队的读写；团队的「资源作用域」（哪些 namespace 归它管）
// 在 core 侧的 core_busi_groups / core_busi_group_ns。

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

// TeamByName 按名字查团队（team 名 = 业务组 id，如 serving）。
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
func (s *Store) AddMember(ctx context.Context, teamID, userID, role string) error {
	if role != "owner" && role != "member" {
		return errors.New("role 只能是 owner 或 member")
	}
	// 确认用户存在
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id = $1)`, userID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return errUserNotFound
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO group_members (user_id, group_id, role) VALUES ($1, $2, $3)
		ON CONFLICT (user_id, group_id) DO UPDATE SET role = EXCLUDED.role`,
		userID, teamID, role)
	return err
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
	UserID string `json:"user_id"`
	Role   string `json:"role"`
}

func (s *Server) handleAddMember(w http.ResponseWriter, r *http.Request) {
	teamID := r.PathValue("id")
	var req memberReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	req.UserID = strings.TrimSpace(req.UserID)
	if req.UserID == "" {
		writeErr(w, http.StatusBadRequest, "user_id 不能为空")
		return
	}
	if req.Role == "" {
		req.Role = "member"
	}
	if err := s.store.AddMember(r.Context(), teamID, req.UserID, req.Role); err != nil {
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
