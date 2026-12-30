package release

// 持久层（pgx）：release_apps / release_app_credentials / release_orders /
// release_executions / release_events（迁移 0068）。
//
// 约定：
//   - 凭据只存密文（cipher+nonce），release_apps.repo.auth 永不带明文；
//   - 一次发布 = 一条 commit_sha（v0.11），action=main 的执行记录照抄本单 commit；
//   - 状态机迁移在 SQL 里带「from 状态」条件，0 行受影响即冲突（并发下不覆盖别人的跃迁）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrNotFound 发布应用 / 发布单 / 凭据不存在（按 id 入口不可见时也用这个，不泄露存在性）。
	ErrNotFound = errors.New("不存在")
	// ErrStateConflict 状态已不是预期的 from 状态（并发或非法跃迁），handler 回 409。
	ErrStateConflict = errors.New("状态已变化")
	// ErrRunningOrder 应用有进行中的发布单，拒绝修改定义 / 归档。
	ErrRunningOrder = errors.New("有进行中的发布单")
)

// CredentialWrite 是一条待写入的加密凭据（保存凭据时生成）。
type CredentialWrite struct {
	Mode       string
	Cipher     []byte
	Nonce      []byte
	KeyVersion int
}

// CredentialRow 是 release_app_credentials 一行（仅服务端内部使用，绝不进响应）。
type CredentialRow struct {
	AppID      string
	Mode       string
	Cipher     []byte
	Nonce      []byte
	KeyVersion int
}

// OrderTransition 是一次状态迁移（带 from 条件 + 同事务写事件）。
type OrderTransition struct {
	OrderID        string
	AppID          string // 非空时校验 app 归属
	From           string
	To             string
	Action         string
	Actor          string
	Comment        string
	ApprovedBy     string
	Detail         map[string]any
	CommitSHA      string // 非空时写入本单唯一 commit
	RollbackCommit string // 非空时写入回滚 commit
	Verdict        string // 非空时写入 L4 判据结论
	ObservingUntil string // 非空时写入观察窗截止（RFC3339）
}

// Store 是发布域的 pgx 实现。
type Store struct{ pool *pgxpool.Pool }

// NewStore 构造发布域存储。
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const appCols = `a.id, a.name, coalesce(a.owner,''), a.version_mode, a.repo, a.components, a.sides,
	a.checks, a.enabled, a.created_by, to_char(a.created_at,'YYYY-MM-DD HH24:MI'),
	to_char(a.updated_at,'YYYY-MM-DD HH24:MI'), (c.app_id IS NOT NULL)`

func scanApp(sc interface{ Scan(...any) error }) (*ReleaseApp, error) {
	var a ReleaseApp
	var repoRaw, compRaw, sidesRaw, checksRaw []byte
	err := sc.Scan(&a.ID, &a.Name, &a.Owner, &a.VersionMode, &repoRaw, &compRaw, &sidesRaw,
		&checksRaw, &a.Enabled, &a.CreatedBy, &a.CreatedAt, &a.UpdatedAt, &a.HasCredential)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(repoRaw, &a.Repo); err != nil {
		return nil, fmt.Errorf("repo json: %w", err)
	}
	// Secret 永远不落库也不回显
	a.Repo.Auth.Secret = ""
	if err := json.Unmarshal(compRaw, &a.Components); err != nil {
		return nil, fmt.Errorf("components json: %w", err)
	}
	trimmed := strings.TrimSpace(string(sidesRaw))
	if strings.HasPrefix(trimmed, "[") {
		_ = json.Unmarshal(sidesRaw, &a.SideList)
	} else if trimmed != "" && trimmed != "null" {
		_ = json.Unmarshal(sidesRaw, &a.Sides)
	}
	if len(checksRaw) > 0 {
		_ = json.Unmarshal(checksRaw, &a.Checks)
	}
	return &a, nil
}

// ListApps 返回 enabled 的发布应用（按 id 升序）。
func (s *Store) ListApps(ctx context.Context) ([]ReleaseApp, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+appCols+`
		FROM release_apps a LEFT JOIN release_app_credentials c ON c.app_id = a.id
		WHERE a.enabled ORDER BY a.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReleaseApp{}
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// GetApp 按 id 取发布应用（含已归档的，编辑视图也要能看）。
func (s *Store) GetApp(ctx context.Context, id string) (*ReleaseApp, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+appCols+`
		FROM release_apps a LEFT JOIN release_app_credentials c ON c.app_id = a.id
		WHERE a.id = $1`, id)
	a, err := scanApp(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

func appParams(app ReleaseApp) (repo, comp, sides, checks []byte, err error) {
	// 落库前强制清掉明文（Secret 只在请求草稿里）
	app.Repo.Auth.Secret = ""
	if repo, err = json.Marshal(app.Repo); err != nil {
		return
	}
	if comp, err = json.Marshal(app.Components); err != nil {
		return
	}
	if app.VersionMode == VersionModeIndependent {
		sides, err = json.Marshal(app.SideList)
	} else {
		sides, err = json.Marshal(app.Sides)
	}
	if err != nil {
		return
	}
	checks, err = json.Marshal(app.Checks)
	return
}

func putCred(ctx context.Context, tx pgx.Tx, appID string, c CredentialWrite, updatedBy string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO release_app_credentials (app_id, mode, cipher, nonce, key_version, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (app_id) DO UPDATE SET
		  mode = EXCLUDED.mode, cipher = EXCLUDED.cipher, nonce = EXCLUDED.nonce,
		  key_version = EXCLUDED.key_version, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		appID, c.Mode, c.Cipher, c.Nonce, c.KeyVersion, updatedBy)
	return err
}

// CreateApp 新建发布应用；cred 非空时同事务写 release_app_credentials。
func (s *Store) CreateApp(ctx context.Context, app ReleaseApp, cred *CredentialWrite) error {
	repo, comp, sides, checks, err := appParams(app)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `
		INSERT INTO release_apps (id, name, owner, version_mode, repo, components, sides, checks, enabled, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		app.ID, app.Name, app.Owner, app.VersionMode, repo, comp, sides, checks, app.Enabled, app.CreatedBy)
	if err != nil {
		return err
	}
	if cred != nil {
		if err := putCred(ctx, tx, app.ID, *cred, app.CreatedBy); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// UpdateApp 更新发布应用；cred 非空（填了新的明文）时覆盖凭据，留空则不动。
func (s *Store) UpdateApp(ctx context.Context, app ReleaseApp, cred *CredentialWrite, updatedBy string) error {
	repo, comp, sides, checks, err := appParams(app)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE release_apps SET name=$2, owner=$3, version_mode=$4, repo=$5, components=$6,
		  sides=$7, checks=$8, enabled=$9, updated_at=now()
		WHERE id=$1`,
		app.ID, app.Name, app.Owner, app.VersionMode, repo, comp, sides, checks, app.Enabled)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if cred != nil {
		if err := putCred(ctx, tx, app.ID, *cred, updatedBy); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// SaveCredential 只改凭据（PUT /release-apps/{id}/credential）。
func (s *Store) SaveCredential(ctx context.Context, appID string, c CredentialWrite, updatedBy string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE release_apps SET updated_at = now() WHERE id = $1`, appID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := putCred(ctx, tx, appID, c, updatedBy); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Credential 读凭据密文（只在服务端解密场景用，绝不进 API 响应）。
func (s *Store) Credential(ctx context.Context, appID string) (*CredentialRow, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT app_id, mode, cipher, nonce, key_version
		FROM release_app_credentials WHERE app_id = $1`, appID)
	var c CredentialRow
	err := row.Scan(&c.AppID, &c.Mode, &c.Cipher, &c.Nonce, &c.KeyVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// ArchiveApp 归档（软删 enabled=false）。
func (s *Store) ArchiveApp(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE release_apps SET enabled=false, updated_at=now() WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// HasRunningOrder 报告应用是否有进行中的发布单（占并发锁的状态）。
func (s *Store) HasRunningOrder(ctx context.Context, appID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM release_orders
		  WHERE app_id=$1 AND state IN ('promoting_next','observing','promoting_main','rolling_back'))`,
		appID).Scan(&ok)
	return ok, err
}

const orderCols = `id, app_id, version_mode, components, version_label, state,
	coalesce(current_leg,''), coalesce(commit_sha,''), coalesce(rollback_commit,''),
	coalesce(to_char(observing_until,'YYYY-MM-DD HH24:MI'),''), coalesce(verdict,''),
	created_by, coalesce(approved_by,''), to_char(created_at,'YYYY-MM-DD HH24:MI'),
	to_char(updated_at,'YYYY-MM-DD HH24:MI')`

func scanOrder(sc interface{ Scan(...any) error }) (*Order, error) {
	var o Order
	var compRaw []byte
	err := sc.Scan(&o.ID, &o.AppID, &o.VersionMode, &compRaw, &o.VersionLabel, &o.State,
		&o.CurrentLeg, &o.CommitSHA, &o.RollbackCommit, &o.ObservingUntil, &o.Verdict,
		&o.CreatedBy, &o.ApprovedBy, &o.CreatedAt, &o.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(compRaw, &o.Components); err != nil {
		return nil, fmt.Errorf("components json: %w", err)
	}
	return &o, nil
}

// CreateOrder 建单（初始状态由调用方给，通常 draft）。
func (s *Store) CreateOrder(ctx context.Context, o Order) error {
	comp, err := json.Marshal(o.Components)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO release_orders (id, app_id, version_mode, components, version_label, state, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		o.ID, o.AppID, o.VersionMode, comp, o.VersionLabel, o.State, o.CreatedBy)
	return err
}

// ListOrders 列表：appID 为空不按应用过滤，state 为空不过滤状态。
func (s *Store) ListOrders(ctx context.Context, appID, state string) ([]Order, error) {
	q := `SELECT ` + orderCols + ` FROM release_orders WHERE ($1 = '' OR app_id = $1) AND ($2 = '' OR state = $2)
		ORDER BY created_at DESC, id DESC`
	rows, err := s.pool.Query(ctx, q, appID, state)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Order{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// ListStaleRunningOrders 返回占并发锁的运行态（promoting_next/promoting_main/rolling_back）
// 且 updated_at 早于 cutoff 的单（僵死单兜底扫描用）。
// 不含 observing —— 观察窗本来就要等 30 分钟、到点由人判据，不是僵死。
func (s *Store) ListStaleRunningOrders(ctx context.Context, cutoff time.Time) ([]Order, error) {
	q := `SELECT ` + orderCols + ` FROM release_orders
		WHERE state IN ('promoting_next','promoting_main','rolling_back') AND updated_at < $1
		ORDER BY updated_at`
	rows, err := s.pool.Query(ctx, q, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Order{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// GetOrder 按 id 取单；appID 非空时校验归属（不一致按不存在处理，不泄露存在性）。
func (s *Store) GetOrder(ctx context.Context, id, appID string) (*Order, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+orderCols+` FROM release_orders
		WHERE id = $1 AND ($2 = '' OR app_id = $2)`, id, appID)
	o, err := scanOrder(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return o, err
}

// TransitionOrder 在事务里做「带 from 条件的 UPDATE + 写事件」。
func (s *Store) TransitionOrder(ctx context.Context, t OrderTransition) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE release_orders SET state=$3, updated_at=now(),
		  approved_by = CASE WHEN $4 <> '' THEN $4 ELSE approved_by END,
		  commit_sha = COALESCE(NULLIF($6,''), commit_sha),
		  rollback_commit = COALESCE(NULLIF($7,''), rollback_commit),
		  verdict = COALESCE(NULLIF($8,''), verdict),
		  observing_until = COALESCE(NULLIF($9,'')::timestamptz, observing_until),
		  current_leg = CASE WHEN $3 IN ('promoting_next','promoting_main','observing') THEN
		    CASE WHEN $3 = 'observing' THEN 'main' WHEN $3 = 'promoting_main' THEN 'main' ELSE 'next' END
		    ELSE current_leg END
		WHERE id=$1 AND ($2 = '' OR app_id = $2) AND state=$5`,
		t.OrderID, t.AppID, t.To, t.ApprovedBy, t.From, t.CommitSHA, t.RollbackCommit, t.Verdict, t.ObservingUntil)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrStateConflict
	}
	if err := insertEvent(ctx, tx, Event{
		OrderID: t.OrderID, Action: t.Action, Actor: t.Actor, Comment: t.Comment, Detail: t.Detail,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func insertEvent(ctx context.Context, tx pgx.Tx, ev Event) error {
	var detail []byte
	if ev.Detail != nil {
		b, err := json.Marshal(ev.Detail)
		if err != nil {
			return err
		}
		detail = b
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO release_events (order_id, component, action, actor, comment, commit_sha, detail)
		VALUES ($1, nullif($2,''), $3, $4, nullif($5,''), nullif($6,''), $7)`,
		ev.OrderID, ev.Component, ev.Action, ev.Actor, ev.Comment, ev.CommitSHA, detail)
	return err
}

// AppendEvent 追加一条事件。
func (s *Store) AppendEvent(ctx context.Context, ev Event) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := insertEvent(ctx, tx, ev); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ListEvents 单的事件流水（时间正序）。
func (s *Store) ListEvents(ctx context.Context, orderID string) ([]Event, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, order_id, coalesce(component,''), action, actor, coalesce(comment,''),
		       coalesce(commit_sha,''), detail, to_char(at,'YYYY-MM-DD HH24:MI')
		FROM release_events WHERE order_id = $1 ORDER BY at, id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var detail []byte
		if err := rows.Scan(&e.ID, &e.OrderID, &e.Component, &e.Action, &e.Actor, &e.Comment,
			&e.CommitSHA, &detail, &e.At); err != nil {
			return nil, err
		}
		if len(detail) > 0 {
			_ = json.Unmarshal(detail, &e.Detail)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListExecutions 单的执行记录（时间正序）。
func (s *Store) ListExecutions(ctx context.Context, orderID string) ([]Execution, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, order_id, coalesce(component,''), action, coalesce(commit_before,''),
		       coalesce(commit_sha,''), argo_app, coalesce(argo_revision,''),
		       coalesce(argo_health,''), status, coalesce(message,''),
		       to_char(started_at,'YYYY-MM-DD HH24:MI'),
		       coalesce(to_char(finished_at,'YYYY-MM-DD HH24:MI'),'')
		FROM release_executions WHERE order_id = $1 ORDER BY started_at, id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Execution{}
	for rows.Next() {
		var x Execution
		if err := rows.Scan(&x.ID, &x.OrderID, &x.Component, &x.Action, &x.CommitBefore,
			&x.CommitSHA, &x.ArgoApp, &x.ArgoRevision, &x.ArgoHealth, &x.Status,
			&x.Message, &x.StartedAt, &x.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// ListVersions 返回某应用发现到的版本（按组件 + 版本倒序）。
func (s *Store) ListVersions(ctx context.Context, appID string) ([]Version, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT app_id, component, version, coalesce(digest,''), coalesce(source,''),
		       coalesce(source_ref,''), coalesce(to_char(discovered_at,'YYYY-MM-DD HH24:MI'),''),
		       coalesce(to_char(first_seen_at,'YYYY-MM-DD HH24:MI'),'')
		FROM release_versions WHERE app_id = $1
		ORDER BY component, version DESC`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Version{}
	for rows.Next() {
		var v Version
		if err := rows.Scan(&v.AppID, &v.Component, &v.Version, &v.Digest, &v.Source,
			&v.SourceRef, &v.DiscoveredAt, &v.FirstSeenAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AddExecution 新增一条执行记录（status=running），返回自增 id。
func (s *Store) AddExecution(ctx context.Context, x Execution) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO release_executions (order_id, component, action, commit_before, commit_sha, argo_app, status, message)
		VALUES ($1, nullif($2,''), $3, nullif($4,''), nullif($5,''), $6, $7, nullif($8,''))
		RETURNING id`,
		x.OrderID, x.Component, x.Action, x.CommitBefore, x.CommitSHA, x.ArgoApp, x.Status, x.Message).Scan(&id)
	return id, err
}

// FinishExecution 收尾执行记录（成功/失败 + Argo CD 状态）。
func (s *Store) FinishExecution(ctx context.Context, id int64, status, message, argoRevision, argoHealth string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE release_executions SET status=$2, message=nullif($3,''),
		  argo_revision=nullif($4,''), argo_health=nullif($5,''), finished_at=now()
		WHERE id=$1`, id, status, message, argoRevision, argoHealth)
	return err
}

// UpsertVersions 把发现到的版本写入 release_versions（已存在的不覆盖；返回新增条数）。
func (s *Store) UpsertVersions(ctx context.Context, appID, component string, vs []Version) (int, error) {
	added := 0
	for _, v := range vs {
		ts := time.Now()
		if v.DiscoveredAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, v.DiscoveredAt); err == nil {
				ts = t
			} else if t, err := time.Parse(time.RFC3339, v.DiscoveredAt); err == nil {
				ts = t
			}
		}
		tag, err := s.pool.Exec(ctx, `
			INSERT INTO release_versions (app_id, component, version, digest, source, source_ref, discovered_at)
			VALUES ($1, $2, $3, NULLIF($4,''), NULLIF($5,''), NULLIF($6,''), $7)
			ON CONFLICT (app_id, component, version) DO NOTHING`,
			appID, component, v.Version, v.Digest, v.Source, v.SourceRef, ts)
		if err != nil {
			return added, err
		}
		added += int(tag.RowsAffected())
	}
	return added, nil
}
