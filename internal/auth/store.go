package auth

import (
	"context"
	"encoding/hex"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound      = errors.New("not found")
	ErrCodeUsed      = errors.New("授权码已使用")
	ErrCodeExpired   = errors.New("授权码已过期")
	ErrTokenRevoked  = errors.New("token 已失效")
	ErrEmailExists   = errors.New("邮箱已存在")
	ErrClientMissing = errors.New("客户端不存在")
	ErrFeishuLinked  = errors.New("飞书账号已绑定其他用户")
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

func hexSum(b []byte) string { return hex.EncodeToString(b) }

// ---------- 用户 ----------

// coalesce 是给 NULL 的 feishu_open_id 用的：Go 侧统一按「空串 = 未绑定」处理。
const userCols = `id, email, name, password_hash, platform_role, status, last_login_at, created_at,
	coalesce(feishu_open_id, '') AS feishu_open_id`

func scanUser(row pgx.Row) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.Name, &u.PasswordHash, &u.PlatformRole, &u.Status, &u.LastLoginAt, &u.CreatedAt, &u.FeishuOpenID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Store) UserByEmail(ctx context.Context, email string) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE email = $1`, email))
	if err != nil {
		return nil, err
	}
	if err := s.attachGroups(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

func (s *Store) UserByFeishuOpenID(ctx context.Context, openID string) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE feishu_open_id = $1`, openID))
	if err != nil {
		return nil, err
	}
	if err := s.attachGroups(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

// FindUsers 按关键词搜用户（email 或 name 部分匹配），给「加成员」下拉用。
// 不按 uuid 找人 —— 人记不住 uuid，记 email/名字。
func (s *Store) FindUsers(ctx context.Context, kw string, limit int) ([]*User, error) {
	if limit <= 0 {
		limit = 20
	}
	kw = "%" + kw + "%"
	rows, err := s.pool.Query(ctx, `
		SELECT `+userCols+` FROM users
		WHERE email ILIKE $1 OR name ILIKE $1
		ORDER BY name
		LIMIT $2`, kw, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		u.Groups = []string{}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) UserByID(ctx context.Context, id string) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id = $1`, id))
	if err != nil {
		return nil, err
	}
	if err := s.attachGroups(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

func (s *Store) attachGroups(ctx context.Context, u *User) error {
	rows, err := s.pool.Query(ctx, `
		SELECT g.name FROM group_members m JOIN groups g ON g.id = m.group_id
		WHERE m.user_id = $1 ORDER BY g.name`, u.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	u.Groups = []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		u.Groups = append(u.Groups, name)
	}
	return rows.Err()
}

func (s *Store) ListUsers(ctx context.Context) ([]*User, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+userCols+` FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Email, &u.Name, &u.PasswordHash, &u.PlatformRole, &u.Status, &u.LastLoginAt, &u.CreatedAt, &u.FeishuOpenID); err != nil {
			return nil, err
		}
		u.Groups = []string{}
		out = append(out, &u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, u := range out {
		if err := s.attachGroups(ctx, u); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) CreateUser(ctx context.Context, email, name, hash, role string) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `
		INSERT INTO users (email, name, password_hash, platform_role)
		VALUES ($1, $2, $3, $4) RETURNING `+userCols, email, name, hash, role))
	if err != nil {
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "23505" {
			return nil, ErrEmailExists
		}
		return nil, err
	}
	u.Groups = []string{}
	return u, nil
}

func (s *Store) UpdateUser(ctx context.Context, id, name, role, status string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE users SET name = $2, platform_role = $3, status = $4, updated_at = now()
		WHERE id = $1`, id, name, role, status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetPassword(ctx context.Context, id, hash string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE users SET password_hash = $2, updated_at = now() WHERE id = $1`, id, hash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// LinkFeishu 绑定/解绑飞书身份（openID 为空 = 解绑）。
// 唯一索引 idx_users_feishu_open_id 兜底：同一飞书账号只能绑一个用户，
// 撞唯一约束时返回 ErrFeishuLinked，让上层回 409 而不是 500。
func (s *Store) LinkFeishu(ctx context.Context, userID, openID string) error {
	var v any
	if openID != "" {
		v = openID
	}
	_, err := s.pool.Exec(ctx, `UPDATE users SET feishu_open_id = $2, updated_at = now() WHERE id = $1`, userID, v)
	if err != nil {
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "23505" {
			return ErrFeishuLinked
		}
		return err
	}
	return nil
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n, err
}

func (s *Store) TouchLogin(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET last_login_at = now() WHERE id = $1`, id)
	return err
}

// ---------- 会话 ----------

func (s *Store) CreateSession(ctx context.Context, userID string, tokenHash []byte, ip, ua string, exp time.Time) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO sessions (token_hash, user_id, ip, user_agent, expires_at)
		VALUES ($1, $2, $3, $4, $5)`, tokenHash, userID, ip, ua, exp)
	return err
}

func (s *Store) SessionUserID(ctx context.Context, tokenHash []byte) (string, error) {
	var uid string
	err := s.pool.QueryRow(ctx, `
		SELECT user_id FROM sessions
		WHERE token_hash = $1 AND revoked_at IS NULL AND expires_at > now()`, tokenHash).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return uid, err
}

func (s *Store) RevokeSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.pool.Exec(ctx, `UPDATE sessions SET revoked_at = now() WHERE token_hash = $1`, tokenHash)
	return err
}

// ---------- OIDC 客户端 ----------

func (s *Store) ClientByID(ctx context.Context, clientID string) (*Client, error) {
	var c Client
	var secret *string
	err := s.pool.QueryRow(ctx, `
		SELECT client_id, name, secret_hash, redirect_uris, scopes
		FROM oauth_clients WHERE client_id = $1`, clientID).
		Scan(&c.ClientID, &c.Name, &secret, &c.RedirectURIs, &c.Scopes)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrClientMissing
	}
	if err != nil {
		return nil, err
	}
	if secret != nil {
		c.SecretHash = *secret
	}
	return &c, nil
}

func (s *Store) ListClients(ctx context.Context) ([]*Client, error) {
	rows, err := s.pool.Query(ctx, `SELECT client_id, name, secret_hash, redirect_uris, scopes FROM oauth_clients ORDER BY client_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Client
	for rows.Next() {
		var c Client
		var secret *string
		if err := rows.Scan(&c.ClientID, &c.Name, &secret, &c.RedirectURIs, &c.Scopes); err != nil {
			return nil, err
		}
		if secret != nil {
			c.SecretHash = *secret
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// DeleteClient 删客户端，并清掉它名下的授权码与 refresh token。
// 不清理的话，那些记录会变成指向不存在客户端的孤儿，刷新时报 invalid_client。
func (s *Store) DeleteClient(ctx context.Context, clientID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM oauth_clients WHERE client_id = $1`, clientID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrClientMissing
	}
	_, _ = s.pool.Exec(ctx, `DELETE FROM auth_codes WHERE client_id = $1`, clientID)
	_, _ = s.pool.Exec(ctx, `DELETE FROM refresh_tokens WHERE client_id = $1`, clientID)
	return nil
}

// UpdateClient 只允许改名字、回调地址与 scope。
// client_id 与 secret 不给改：一个是引用键（别的系统配着它），一个改了就断登录。
func (s *Store) UpdateClient(ctx context.Context, clientID, name string, redirects, scopes []string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE oauth_clients SET name = $2, redirect_uris = $3, scopes = $4
		WHERE client_id = $1`, clientID, name, redirects, scopes)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrClientMissing
	}
	return nil
}

func (s *Store) CreateClient(ctx context.Context, c *Client) error {
	var secret *string
	if c.SecretHash != "" {
		secret = &c.SecretHash
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO oauth_clients (client_id, name, secret_hash, redirect_uris, scopes)
		VALUES ($1, $2, $3, $4, $5)`, c.ClientID, c.Name, secret, c.RedirectURIs, c.Scopes)
	return err
}

// ---------- 授权码 / refresh ----------

func (s *Store) CreateCode(ctx context.Context, h []byte, clientID, userID, redirectURI, scope, nonce, challenge, method string, exp time.Time) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO auth_codes (code_hash, client_id, user_id, redirect_uri, scope, nonce, code_challenge, code_challenge_method, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		h, clientID, userID, redirectURI, scope, nonce, challenge, method, exp)
	return err
}

type codeRow struct {
	ClientID, UserID, RedirectURI, Scope, Nonce, Challenge, Method string
	ExpiresAt                                                      time.Time
	UsedAt                                                         *time.Time
}

// ConsumeCode 在一个事务里取出并标记已用，防止并发重放。
func (s *Store) ConsumeCode(ctx context.Context, h []byte) (*codeRow, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var c codeRow
	err = tx.QueryRow(ctx, `
		SELECT client_id, user_id, redirect_uri, scope, nonce, code_challenge, code_challenge_method, expires_at, used_at
		FROM auth_codes WHERE code_hash = $1 FOR UPDATE`, h).
		Scan(&c.ClientID, &c.UserID, &c.RedirectURI, &c.Scope, &c.Nonce, &c.Challenge, &c.Method, &c.ExpiresAt, &c.UsedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if c.UsedAt != nil {
		return nil, ErrCodeUsed
	}
	if time.Now().After(c.ExpiresAt) {
		return nil, ErrCodeExpired
	}
	if _, err := tx.Exec(ctx, `UPDATE auth_codes SET used_at = now() WHERE code_hash = $1`, h); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) CreateRefresh(ctx context.Context, h []byte, clientID, userID, scope string, exp time.Time) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO refresh_tokens (token_hash, client_id, user_id, scope, expires_at)
		VALUES ($1,$2,$3,$4,$5)`, h, clientID, userID, scope, exp)
	return err
}

type refreshRow struct {
	ClientID, UserID, Scope string
	ExpiresAt               time.Time
	RevokedAt               *time.Time
}

// ConsumeRefresh 轮换：取用即吊销旧的，再发新的。
func (s *Store) ConsumeRefresh(ctx context.Context, h []byte) (*refreshRow, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var r refreshRow
	err = tx.QueryRow(ctx, `
		SELECT client_id, user_id, scope, expires_at, revoked_at
		FROM refresh_tokens WHERE token_hash = $1 FOR UPDATE`, h).
		Scan(&r.ClientID, &r.UserID, &r.Scope, &r.ExpiresAt, &r.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if r.RevokedAt != nil || time.Now().After(r.ExpiresAt) {
		return nil, ErrTokenRevoked
	}
	if _, err := tx.Exec(ctx, `UPDATE refresh_tokens SET revoked_at = now() WHERE token_hash = $1`, h); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Store) RevokeRefresh(ctx context.Context, h []byte) error {
	_, err := s.pool.Exec(ctx, `UPDATE refresh_tokens SET revoked_at = now() WHERE token_hash = $1 AND revoked_at IS NULL`, h)
	return err
}

// ---------- 登录事件 ----------

func (s *Store) LogLogin(ctx context.Context, email string, userID *string, result, ip, ua string) {
	_, _ = s.pool.Exec(ctx, `
		INSERT INTO login_events (email, user_id, result, ip, user_agent)
		VALUES ($1,$2,$3,$4,$5)`, email, userID, result, ip, ua)
}
