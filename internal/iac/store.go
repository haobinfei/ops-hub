package iac

// 数据访问集中在这里：cored 与 tfrun 共用同一份 SQL。
//
// 一条硬规则：**只有本文件能写 core_iac_* 表**。执行器不直接拼 SQL，
// 这样状态机只有一个入口，将来拆成独立服务时改的是连接方式，不是逻辑。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/iac/inventory"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// ---------- 云账号 ----------

func (s *Store) Accounts(ctx context.Context) ([]Account, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id::text, a.provider, a.name, a.account_id, a.default_region,
		       a.cred_mode, a.role_arn, a.secret_ref, a.max_parallel, a.created_by, a.created_at,
		       a.inventory_types,
		       (SELECT max(synced_at) FROM core_iac_inventory i WHERE i.account_id = a.id),
		       (SELECT count(*) FROM core_iac_workspaces w WHERE w.account_id = a.id)
		FROM core_iac_cloud_accounts a ORDER BY a.provider, a.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		var inv []byte
		var syncedAt *time.Time
		if err := rows.Scan(&a.ID, &a.Provider, &a.Name, &a.AccountID, &a.DefaultRegion,
			&a.CredMode, &a.RoleARN, &a.SecretRef, &a.MaxParallel, &a.CreatedBy, &a.CreatedAt, &inv,
			&syncedAt, &a.Workspaces); err != nil {
			return nil, err
		}
		if len(inv) > 0 {
			_ = json.Unmarshal(inv, &a.InventoryTypes)
		}
		a.InventorySyncedAt = syncedAt
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) Account(ctx context.Context, id string) (Account, error) {
	var a Account
	var inv []byte
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, provider, name, account_id, default_region, cred_mode, role_arn,
		       secret_ref, max_parallel, created_by, created_at, inventory_types
		FROM core_iac_cloud_accounts WHERE id = $1`, id).
		Scan(&a.ID, &a.Provider, &a.Name, &a.AccountID, &a.DefaultRegion, &a.CredMode,
			&a.RoleARN, &a.SecretRef, &a.MaxParallel, &a.CreatedBy, &a.CreatedAt, &inv)
	if err == nil && len(inv) > 0 {
		_ = json.Unmarshal(inv, &a.InventoryTypes)
	}
	return a, err
}

func (s *Store) CreateAccount(ctx context.Context, a *Account) error {
	// id 由数据库生成后回填：前端创建完立刻要用它建工作区。
	return s.pool.QueryRow(ctx, `
		INSERT INTO core_iac_cloud_accounts
			(provider, name, account_id, default_region, cred_mode, role_arn, secret_ref, max_parallel, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		RETURNING id::text, created_at`,
		a.Provider, a.Name, a.AccountID, a.DefaultRegion, a.CredMode, a.RoleARN, a.SecretRef,
		a.MaxParallel, a.CreatedBy).Scan(&a.ID, &a.CreatedAt)
}

// ---------- 工作区 ----------

// Workspaces 按可见团队过滤。global=true 时返回全部。
//
// 不按 owner_team 做「空团队对所有人可见」：那等于把未归属的工作区暴露给全公司。
func (s *Store) Workspaces(ctx context.Context, teams []string, global bool) ([]Workspace, error) {
	q := `
		SELECT w.id::text, w.name, w.repo_url, w.path, w.default_ref, w.account_id::text,
		       a.name, a.provider, w.env, w.tf_version, w.backend_key, w.vars, w.secret_refs,
		       w.auto_plan, w.allow_destroy, w.owner_team, w.enabled, w.last_applied_sha,
		       w.drift_state, w.drift_checked_at, w.created_by, w.created_at, w.updated_at,
		       (SELECT count(*) FROM core_iac_drift_items d
		         WHERE d.workspace_id = w.id AND d.state = 'open')
		FROM core_iac_workspaces w JOIN core_iac_cloud_accounts a ON a.id = w.account_id`
	args := []any{}
	if !global {
		q += ` WHERE w.owner_team = ANY($1)`
		args = append(args, teams)
	}
	q += ` ORDER BY w.env, w.name`

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		w, err := scanWorkspace(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) Workspace(ctx context.Context, id string) (Workspace, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT w.id::text, w.name, w.repo_url, w.path, w.default_ref, w.account_id::text,
		       a.name, a.provider, w.env, w.tf_version, w.backend_key, w.vars, w.secret_refs,
		       w.auto_plan, w.allow_destroy, w.owner_team, w.enabled, w.last_applied_sha,
		       w.drift_state, w.drift_checked_at, w.created_by, w.created_at, w.updated_at,
		       (SELECT count(*) FROM core_iac_drift_items d
		         WHERE d.workspace_id = w.id AND d.state = 'open')
		FROM core_iac_workspaces w JOIN core_iac_cloud_accounts a ON a.id = w.account_id
		WHERE w.id = $1`, id)
	if err != nil {
		return Workspace{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return Workspace{}, pgx.ErrNoRows
	}
	return scanWorkspace(rows)
}

func scanWorkspace(rows pgx.Rows) (Workspace, error) {
	var w Workspace
	var vars, secrets []byte
	if err := rows.Scan(&w.ID, &w.Name, &w.RepoURL, &w.Path, &w.DefaultRef, &w.AccountID,
		&w.AccountName, &w.Provider, &w.Env, &w.TFVersion, &w.BackendKey, &vars, &secrets,
		&w.AutoPlan, &w.AllowDestroy, &w.OwnerTeam, &w.Enabled, &w.LastAppliedSHA,
		&w.DriftState, &w.DriftCheckedAt, &w.CreatedBy, &w.CreatedAt, &w.UpdatedAt,
		&w.OpenDrift); err != nil {
		return Workspace{}, err
	}
	_ = json.Unmarshal(vars, &w.Vars)
	_ = json.Unmarshal(secrets, &w.SecretRefs)
	if w.Vars == nil {
		w.Vars = map[string]string{}
	}
	if w.SecretRefs == nil {
		w.SecretRefs = map[string]string{}
	}
	return w, nil
}

// CreateWorkspace 插入工作区。backend_key 由调用方按 provider/env/name 推导后传入。
func (s *Store) CreateWorkspace(ctx context.Context, w *Workspace) error {
	// nil map 会 marshal 成 "null"，而列是 NOT NULL —— 直接插会报约束错误。
	if w.Vars == nil {
		w.Vars = map[string]string{}
	}
	if w.SecretRefs == nil {
		w.SecretRefs = map[string]string{}
	}
	vars, _ := json.Marshal(w.Vars)
	secrets, _ := json.Marshal(w.SecretRefs)
	return s.pool.QueryRow(ctx, `
		INSERT INTO core_iac_workspaces
			(name, repo_url, path, default_ref, account_id, env, tf_version, backend_key,
			 vars, secret_refs, auto_plan, allow_destroy, owner_team, created_by)
		VALUES ($1,$2,$3,$4,$5::uuid,$6,$7,$8,$9::jsonb,$10::jsonb,$11,$12,$13,$14)
		RETURNING id::text, created_at, updated_at`,
		w.Name, w.RepoURL, w.Path, w.DefaultRef, w.AccountID, w.Env, w.TFVersion, w.BackendKey,
		string(vars), string(secrets), w.AutoPlan, w.AllowDestroy, w.OwnerTeam, w.CreatedBy).
		Scan(&w.ID, &w.CreatedAt, &w.UpdatedAt)
}

// WorkspacePatch 只允许改「不改变 state 位置」的字段。
//
// name / repo / path / account 都不在可改列表里：它们任一变更都等于换了一个工作区，
// 应该新建一个再迁移，而不是在原记录上悄悄改掉历史。
type WorkspacePatch struct {
	AutoPlan     *string
	AllowDestroy *bool
	OwnerTeam    *string
	Enabled      *bool
	Vars         *map[string]string
	SecretRefs   *map[string]string
}

func (s *Store) UpdateWorkspace(ctx context.Context, id string, p WorkspacePatch) error {
	sets := []string{"updated_at = now()"}
	args := []any{id}
	add := func(expr string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf(expr, len(args)))
	}
	if p.AutoPlan != nil {
		add("auto_plan = $%d", *p.AutoPlan)
	}
	if p.AllowDestroy != nil {
		add("allow_destroy = $%d", *p.AllowDestroy)
	}
	if p.OwnerTeam != nil {
		add("owner_team = $%d", *p.OwnerTeam)
	}
	if p.Enabled != nil {
		add("enabled = $%d", *p.Enabled)
	}
	if p.Vars != nil {
		v := *p.Vars
		if v == nil {
			v = map[string]string{}
		}
		b, _ := json.Marshal(v)
		add("vars = $%d::jsonb", string(b))
	}
	if p.SecretRefs != nil {
		v := *p.SecretRefs
		if v == nil {
			v = map[string]string{}
		}
		b, _ := json.Marshal(v)
		add("secret_refs = $%d::jsonb", string(b))
	}
	q := "UPDATE core_iac_workspaces SET " + joinComma(sets) + " WHERE id = $1"
	ct, err := s.pool.Exec(ctx, q, args...)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// ---------- 运行 ----------

const runCols = `
	r.id::text, r.workspace_id::text, w.name, r.kind, r.trigger, r.ref, r.commit_sha,
	coalesce(r.plan_run_id::text,''), r.state_serial, r.summary,
	r.add_count, r.change_count, r.destroy_count, r.state, r.exit_code, r.error,
	r.log_key, r.reason, r.requested_by, r.created_at, r.started_at, r.finished_at,
	r.targets`

func (s *Store) Runs(ctx context.Context, workspaceID string, teams []string, global bool, limit int) ([]Run, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT ` + runCols + `
		FROM core_iac_runs r JOIN core_iac_workspaces w ON w.id = r.workspace_id`
	args := []any{}
	where := []string{}
	if workspaceID != "" {
		args = append(args, workspaceID)
		where = append(where, fmt.Sprintf("r.workspace_id = $%d", len(args)))
	}
	if !global {
		args = append(args, teams)
		where = append(where, fmt.Sprintf("w.owner_team = ANY($%d)", len(args)))
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += fmt.Sprintf(` ORDER BY r.created_at DESC LIMIT %d`, limit)

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) Run(ctx context.Context, id string) (Run, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+runCols+`
		FROM core_iac_runs r JOIN core_iac_workspaces w ON w.id = r.workspace_id
		WHERE r.id = $1`, id)
	if err != nil {
		return Run{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return Run{}, pgx.ErrNoRows
	}
	return scanRun(rows)
}

func scanRun(rows pgx.Rows) (Run, error) {
	var r Run
	var summary, targetsRaw []byte
	err := rows.Scan(&r.ID, &r.WorkspaceID, &r.WorkspaceName, &r.Kind, &r.Trigger, &r.Ref,
		&r.CommitSHA, &r.PlanRunID, &r.StateSerial, &summary, &r.AddCount, &r.ChangeCount,
		&r.DestroyCount, &r.State, &r.ExitCode, &r.Error, &r.LogKey, &r.Reason, &r.RequestedBy,
		&r.CreatedAt, &r.StartedAt, &r.FinishedAt, &targetsRaw)
	if err != nil {
		return Run{}, err
	}
	r.Summary = json.RawMessage(summary)
	if len(targetsRaw) > 0 {
		_ = json.Unmarshal(targetsRaw, &r.Targets)
	}
	if len(r.Summary) == 0 {
		r.Summary = json.RawMessage(`{}`)
	}
	r.HasLog = r.LogKey != ""
	return r, nil
}

// CreateRun 入队。
func (s *Store) CreateRun(ctx context.Context, r *Run) error {
	var planID any
	if r.PlanRunID != "" {
		planID = r.PlanRunID
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO core_iac_runs
			(workspace_id, kind, trigger, ref, plan_run_id, reason, requested_by, requested_id, targets)
		VALUES ($1::uuid,$2,$3,$4,$5::uuid,$6,$7,nullif($8,'')::uuid,$9::jsonb)
		RETURNING id::text, created_at`,
		r.WorkspaceID, r.Kind, r.Trigger, r.Ref, planID, r.Reason, r.RequestedBy, r.RequestedID,
		targetsJSON(r.Targets)).
		Scan(&r.ID, &r.CreatedAt)
}

func targetsJSON(t []string) string {
	if len(t) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(t)
	return string(b)
}

// OpenDriftAddresses 返回某工作区当前未处置的漂移地址。
//
// 修复只允许作用于这些地址：既防止手输错一个字符（terraform -target 写错
// 会静默 exit 0，看起来成功其实什么也没做），也防止拿一个过期的漂移去改现实。
func (s *Store) OpenDriftAddresses(ctx context.Context, workspaceID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT address FROM core_iac_drift_items
		WHERE workspace_id = $1 AND state = 'open'
		ORDER BY address`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Claim 取一条待执行的 run。返回空字符串表示暂时没活。
//
// 同一工作区串行：不能让 plan 与 apply 同时跑在同一份 state 上 —— 那正是
// 「批的和跑的不是一份」的来源。互斥写在取任务的 SQL 里，而不是唯一索引：
// 后者会在冲突时报错，而这里正确的语义是「排队等着」。
func (s *Store) Claim(ctx context.Context) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		UPDATE core_iac_runs r SET state = 'running', started_at = now()
		WHERE r.id = (
			SELECT c.id FROM core_iac_runs c
			WHERE c.state = 'queued'
			  AND NOT EXISTS (
			    SELECT 1 FROM core_iac_runs b
			    WHERE b.workspace_id = c.workspace_id
			      AND b.id <> c.id
			      AND b.state IN ('running','applying')
			  )
			ORDER BY c.created_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		RETURNING r.id::text`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// Cancel 标记取消。排队中的直接终结；在跑的交由执行器看 cancel_requested 发 SIGINT。
func (s *Store) Cancel(ctx context.Context, id string) (bool, error) {
	ct, err := s.pool.Exec(ctx, `
		UPDATE core_iac_runs
		SET cancel_requested = true,
		    state = CASE WHEN state = 'queued' THEN 'canceled' ELSE state END,
		    finished_at = CASE WHEN state = 'queued' THEN now() ELSE finished_at END
		WHERE id = $1 AND state IN ('queued','running','applying')`, id)
	if err != nil {
		return false, err
	}
	return ct.RowsAffected() > 0, nil
}

// CancelRequested 由执行器轮询：取消不能只改 DB，得真的把进程收掉。
func (s *Store) CancelRequested(ctx context.Context, id string) (bool, error) {
	var v bool
	err := s.pool.QueryRow(ctx, `SELECT cancel_requested FROM core_iac_runs WHERE id = $1`, id).Scan(&v)
	return v, err
}

// StartPhase 把状态推进到 applying 之类的中间态。
func (s *Store) StartPhase(ctx context.Context, id, state string) error {
	_, err := s.pool.Exec(ctx, `UPDATE core_iac_runs SET state = $2 WHERE id = $1`, id, state)
	return err
}

// FinishPlan 落 plan 结果。commit_sha 必须在这里写死 —— 分支会移动，
// 三个月后要能回答「当时跑的是哪份代码」。
func (s *Store) FinishPlan(ctx context.Context, id, sha string, serial int64, sum Summary,
	planKey, logKey, state string, exit int) error {
	b, _ := json.Marshal(sum)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var workspaceID string
	if _, err := tx.Exec(ctx, `
		UPDATE core_iac_runs
		SET state = $2, commit_sha = $3, state_serial = $4, summary = $5::jsonb,
		    add_count = $6, change_count = $7, destroy_count = $8,
		    plan_key = $9, log_key = $10, exit_code = $11, finished_at = now()
		WHERE id = $1`,
		id, state, sha, serial, string(b), sum.Add, sum.Change, sum.Destroy,
		planKey, logKey, exit); err != nil {
		return err
	}

	// 同一工作区里，新计划一出现，旧计划的 serial 就对不上了。
	// 不标掉的话，列表上会一直挂着若干个「待应用」，而它们点下去必失败。
	if state == StatePlanned {
		if err := tx.QueryRow(ctx,
			`SELECT workspace_id::text FROM core_iac_runs WHERE id = $1`, id).Scan(&workspaceID); err == nil {
			if _, err := tx.Exec(ctx, `
				UPDATE core_iac_runs
				SET state = $3, finished_at = now()
				WHERE workspace_id = $1 AND id <> $2
				  AND kind IN ('plan','drift','repair') AND state = 'planned'`,
				workspaceID, id, StateSuperseded); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

// FinishApply 落 apply 结果，并推进漂移基线。
//
// last_applied_sha 只在这里前进：它是漂移检测的基线，如果被失败的 apply 覆盖，
// 次日漂移检测会拿一个从没成功部署过的 commit 去比，报出一堆假漂移。
func (s *Store) FinishApply(ctx context.Context, id, workspaceID, sha string, sum Summary,
	logKey string, state string, exit int) error {
	b, _ := json.Marshal(sum)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		UPDATE core_iac_runs
		SET state = $2, commit_sha = $3, summary = $4::jsonb,
		    add_count = $5, change_count = $6, destroy_count = $7,
		    log_key = $8, exit_code = $9, finished_at = now()
		WHERE id = $1`,
		id, state, sha, string(b), sum.Add, sum.Change, sum.Destroy, logKey, exit); err != nil {
		return err
	}
	if state == StateSucceeded {
		if _, err := tx.Exec(ctx, `
			UPDATE core_iac_workspaces
			SET last_applied_sha = $2, drift_state = 'clean', drift_checked_at = now(), updated_at = now()
			WHERE id = $1`, workspaceID, sha); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Fail 落失败。state 允许是 failed / stale / canceled。
func (s *Store) Fail(ctx context.Context, id, state, msg string, exit *int) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE core_iac_runs
		SET state = $2, error = $3, exit_code = $4, finished_at = now()
		WHERE id = $1`, id, state, msg, exit)
	return err
}

// SetLogKey 只更新日志位置（执行中滚动上传时用）。
func (s *Store) SetLogKey(ctx context.Context, id, key string) error {
	_, err := s.pool.Exec(ctx, `UPDATE core_iac_runs SET log_key = $2 WHERE id = $1`, id, key)
	return err
}

// CommitSHAOfPlan 供 apply 校验：这份 plan 当时基于哪个 commit。
func (s *Store) CommitSHAOfPlan(ctx context.Context, planID string) (string, error) {
	var sha string
	err := s.pool.QueryRow(ctx, `SELECT commit_sha FROM core_iac_runs WHERE id = $1`, planID).Scan(&sha)
	return sha, err
}

// ---------- 资源快照 ----------

func (s *Store) Resources(ctx context.Context, workspaceID string, teams []string, global bool) ([]Resource, error) {
	q := `SELECT c.workspace_id::text, c.provider, c.rtype, c.rname, c.rid, c.region, c.attrs, c.updated_at
	      FROM core_iac_resources c JOIN core_iac_workspaces w ON w.id = c.workspace_id`
	args := []any{}
	where := []string{}
	if workspaceID != "" {
		args = append(args, workspaceID)
		where = append(where, fmt.Sprintf("c.workspace_id = $%d::uuid", len(args)))
	}
	if !global {
		args = append(args, teams)
		where = append(where, fmt.Sprintf("w.owner_team = ANY($%d)", len(args)))
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += ` ORDER BY c.rtype, c.rname`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Resource
	for rows.Next() {
		var r Resource
		var attrs []byte
		if err := rows.Scan(&r.WorkspaceID, &r.Provider, &r.Type, &r.Name, &r.ID, &r.Region,
			&attrs, &r.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(attrs, &r.Attrs)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReplaceResources 用一次快照整体替换某工作区的资源清单。
//
// 为什么是「整体替换」而不是 upsert：state 里删掉的资源必须从清单消失，
// 否则资产页会一直显示一台已经不存在的机器。
func (s *Store) ReplaceResources(ctx context.Context, workspaceID, runID, provider string, rs []Resource) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `DELETE FROM core_iac_resources WHERE workspace_id = $1`, workspaceID); err != nil {
		return err
	}
	for _, r := range rs {
		b, _ := json.Marshal(r.Attrs)
		if _, err := tx.Exec(ctx, `
			INSERT INTO core_iac_resources
				(workspace_id, run_id, provider, rtype, rname, rid, region, attrs)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb)
			ON CONFLICT (workspace_id, rtype, rname) DO UPDATE SET
				run_id = EXCLUDED.run_id, rid = EXCLUDED.rid, region = EXCLUDED.region,
				attrs = EXCLUDED.attrs, provider = EXCLUDED.provider, updated_at = now()`,
			workspaceID, runID, provider, r.Type, r.Name, r.ID, r.Region, string(b)); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ---------- 漂移 ----------

func (s *Store) DriftItems(ctx context.Context, workspaceID string) ([]DriftItem, error) {
	q := `SELECT id::text, address, actions, attr_path, summary, state, first_seen, last_seen
	      FROM core_iac_drift_items`
	args := []any{}
	if workspaceID != "" {
		q += ` WHERE workspace_id = $1`
		args = append(args, workspaceID)
	}
	q += ` ORDER BY state, last_seen DESC LIMIT 200`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DriftItem
	for rows.Next() {
		var d DriftItem
		if err := rows.Scan(&d.ID, &d.Address, &d.Actions, &d.AttrPath, &d.Summary, &d.State,
			&d.FirstSeen, &d.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetDriftResult 一次漂移检测的结论。
//
// 只更新状态与明细，**不自动 apply**：漂移说明有人绕过了平台，自动收敛会把证据
// 抹掉，还可能覆盖对方正在做的紧急修复。
func (s *Store) SetDriftResult(ctx context.Context, workspaceID, state string, changes []Change) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		UPDATE core_iac_workspaces SET drift_state = $2, drift_checked_at = now(), updated_at = now()
		WHERE id = $1`, workspaceID, state); err != nil {
		return err
	}
	// 本轮没再出现的旧项标 resolved，保留历史但不参与「未处置」计数。
	if _, err := tx.Exec(ctx, `
		UPDATE core_iac_drift_items SET state = 'resolved'
		WHERE workspace_id = $1 AND state = 'open'`, workspaceID); err != nil {
		return err
	}
	for _, c := range changes {
		if _, err := tx.Exec(ctx, `
			INSERT INTO core_iac_drift_items (workspace_id, run_id, address, actions, summary)
			VALUES ($1, gen_random_uuid(), $2, $3, $4)
			ON CONFLICT (workspace_id, address, attr_path) DO UPDATE
			SET actions = excluded.actions, summary = excluded.summary,
			    state = 'open', last_seen = now()`,
			workspaceID, c.Address, c.Actions, c.Type); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// MarkQueueTimeout 把排队超过 limit 的 run 收掉。
// 没有这一步，一个没有 runner 在线的环境会让「运行中」永远转圈。
func (s *Store) MarkQueueTimeout(ctx context.Context, limit time.Duration) (int64, error) {
	ct, err := s.pool.Exec(ctx, `
		UPDATE core_iac_runs
		SET state = 'failed', error = '排队超时：没有可用的 runner', finished_at = now()
		WHERE state = 'queued' AND created_at < now() - $1::interval`,
		fmt.Sprintf("%d seconds", int(limit.Seconds())))
	if err != nil {
		return 0, err
	}
	return ct.RowsAffected(), nil
}

func joinComma(ss []string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += ", "
		}
		out += s
	}
	return out
}

// DriftCandidate 是一次定时扫描的候选工作区。
type DriftCandidate struct {
	ID   string
	Name string
}

// DriftCandidates 挑出这一轮该检测的工作区。
//
// 三个条件缺一不可：
//   - enabled 且有 last_applied_sha：没有基线就无从比对；
//   - 距上次检测超过 minAge：避免定时任务抖动导致重复扫；
//   - 当前没有排队/执行中的 drift：多副本或手动触发叠加时不重复入队。
func (s *Store) DriftCandidates(ctx context.Context, minAge time.Duration, limit int) ([]DriftCandidate, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT w.id::text, w.name
		FROM core_iac_workspaces w
		WHERE w.enabled
		  AND w.last_applied_sha <> ''
		  AND (w.drift_checked_at IS NULL
		       OR w.drift_checked_at < now() - make_interval(secs => $1::double precision))
		  AND NOT EXISTS (
		      SELECT 1 FROM core_iac_runs r
		      WHERE r.workspace_id = w.id AND r.kind = 'drift'
		        AND r.state IN ('queued','running'))
		ORDER BY w.drift_checked_at NULLS FIRST
		LIMIT $2`, minAge.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DriftCandidate
	for rows.Next() {
		var c DriftCandidate
		if err := rows.Scan(&c.ID, &c.Name); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------- 云端清单 ----------

// ReplaceInventory 用一轮采集结果整体替换某账号的清单。
// 和资源快照一样是「整体替换」：云上已经删掉的资源必须消失，
// 否则拓扑会一直画着一台不存在的机器。
func (s *Store) ReplaceInventory(ctx context.Context, accountID, provider string, items []inventory.Item) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `DELETE FROM core_iac_inventory WHERE account_id = $1`, accountID); err != nil {
		return err
	}
	for _, it := range items {
		b, _ := json.Marshal(it.Attrs)
		if _, err := tx.Exec(ctx, `
			INSERT INTO core_iac_inventory
				(account_id, provider, rtype, rid, rname, region, status, vpc_id, vswitch_id, attrs)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb)`,
			accountID, provider, it.Type, it.ID, it.Name, it.Region, it.Status,
			it.VPCID, it.VSwitchID, string(b)); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Inventory 读某账号的清单。
func (s *Store) Inventory(ctx context.Context, accountID string) ([]inventory.Item, error) {
	q := `SELECT rtype, rid, rname, region, status, vpc_id, vswitch_id, attrs FROM core_iac_inventory`
	args := []any{}
	if accountID != "" {
		q += ` WHERE account_id = $1`
		args = append(args, accountID)
	}
	q += ` ORDER BY rtype, rname`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []inventory.Item
	for rows.Next() {
		var it inventory.Item
		var attrs []byte
		if err := rows.Scan(&it.Type, &it.ID, &it.Name, &it.Region, &it.Status,
			&it.VPCID, &it.VSwitchID, &attrs); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(attrs, &it.Attrs)
		out = append(out, it)
	}
	return out, rows.Err()
}

// SetInventoryTypes 设置账号要同步的资源类型（空 = 默认范围）。
func (s *Store) SetInventoryTypes(ctx context.Context, accountID string, keys []string) error {
	b, _ := json.Marshal(keys)
	_, err := s.pool.Exec(ctx,
		`UPDATE core_iac_cloud_accounts SET inventory_types = $2::jsonb WHERE id = $1`, accountID, string(b))
	return err
}

// ResourceCount 返回某工作区当前快照里的资源条数。
// runner 用它判断「快照是否还是空的」，从而决定 plan 之后要不要补一次。
func (s *Store) ResourceCount(ctx context.Context, workspaceID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM core_iac_resources WHERE workspace_id = $1`, workspaceID).Scan(&n)
	return n, err
}

// ---------- 拓扑：清单 + state + 漂移三者的对齐结果 ----------

// Node 是拓扑上的一个节点，Status 是它相对 IaC 的处境。
type Node struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Region    string `json:"region"`
	Status    string `json:"status"` // ok | drifted | missing | unmanaged
	Address   string `json:"address"`
	Workspace string `json:"workspace"`
	// WorkspaceID 前端发起修复要用；展示仍然用 workspace 名字
	WorkspaceID string `json:"workspace_id"`
	VPCID       string `json:"vpc_id"`
	VSwitchID   string `json:"vswitch_id"`
	// SecurityGroupIDs 只对 ECS 有意义：拓扑上用连线表示「在哪个安全组里」
	SecurityGroupIDs []string `json:"security_group_ids,omitempty"`
	// Attrs 是展示用的关键属性（私网 IP、机型、CIDR…），不做语义判断
	Attrs map[string]any `json:"attrs,omitempty"`
}

// Edge 用云侧 id 表示关系，跨 workspace 也能连起来。
type Edge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

// 四象限。最容易出错的是把 unmanaged 当成 noise 丢掉：
// 「云端有、state 没有」恰恰是这套系统最该暴露的东西。
const (
	NodeOK        = "ok"
	NodeDrifted   = "drifted"
	NodeMissing   = "missing"
	NodeUnmanaged = "unmanaged"
)

// 资源类型在 state 里叫 alicloud_instance，在清单里叫 ecs —— 映射只能有一份。
var stateToInventoryType = map[string]string{
	"alicloud_vpc":            "vpc",
	"alicloud_vswitch":        "vswitch",
	"alicloud_security_group": "security_group",
	"alicloud_instance":       "ecs",
}

// Topology 把三份数据对齐成节点集合。
//
// 判定顺序很重要：先看漂移（state 与云端的差异已经被检测出来了），
// 再看「云端有没有」。反过来的话，一个既有漂移又缺失的资源会被标成 missing，
// 丢掉了「它曾经漂移过」的信息。
func (s *Store) Topology(ctx context.Context, accountID string) ([]Node, []Edge, error) {
	type stateRow struct {
		n    Node
		wsID string
	}
	var sts []stateRow

	rows, err := s.pool.Query(ctx, `
		SELECT r.rtype, r.rid, r.rname, r.region, r.attrs, w.name, w.id::text
		FROM core_iac_resources r JOIN core_iac_workspaces w ON w.id = r.workspace_id
		WHERE w.account_id = $1`, accountID)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var rtype, rid, rname, region, wsName, wsID string
		var attrs []byte
		if err := rows.Scan(&rtype, &rid, &rname, &region, &attrs, &wsName, &wsID); err != nil {
			rows.Close()
			return nil, nil, err
		}
		t := stateToInventoryType[rtype]
		if t == "" {
			continue // terraform_data 这类不参与拓扑
		}
		var m map[string]any
		_ = json.Unmarshal(attrs, &m)
		sts = append(sts, stateRow{Node{
			Attrs: m,
			Type:  t, ID: rid, Name: rname, Region: region,
			Address: rname, Workspace: wsName, WorkspaceID: wsID, Status: NodeOK,
			VPCID: attrStr(m, "vpc_id"), VSwitchID: attrStr(m, "vswitch_id"),
		}, wsID})
	}
	rows.Close()

	// 未处置的漂移：按「工作区 + 地址」定位到具体资源
	drift := map[string]bool{}
	drows, err := s.pool.Query(ctx,
		`SELECT workspace_id::text, address FROM core_iac_drift_items WHERE state = 'open'`)
	if err != nil {
		return nil, nil, err
	}
	for drows.Next() {
		var ws, addr string
		if err := drows.Scan(&ws, &addr); err != nil {
			drows.Close()
			return nil, nil, err
		}
		drift[ws+"|"+addr] = true
	}
	drows.Close()

	inv, err := s.Inventory(ctx, accountID)
	if err != nil {
		return nil, nil, err
	}
	invByID := map[string]inventory.Item{}
	for _, it := range inv {
		invByID[it.ID] = it
	}

	nodes := make([]Node, 0, len(sts)+len(inv))
	seen := map[string]bool{}
	for _, r := range sts {
		n := r.n
		// 关系边优先用清单里的（state 的属性白名单不一定保留 vswitch_id）
		if it, ok := invByID[n.ID]; ok {
			if n.VPCID == "" {
				n.VPCID = it.VPCID
			}
			if n.VSwitchID == "" {
				n.VSwitchID = it.VSwitchID
			}
			// 名字优先用云侧真实名字：TF 地址（module.xxx.this）对读图的人没意义
			if it.Name != "" {
				n.Name = it.Name
			}
			// 属性以云侧为准（state 白名单只留少数字段）
			if n.Attrs == nil {
				n.Attrs = map[string]any{}
			}
			for k, v := range it.Attrs {
				if v != nil {
					n.Attrs[k] = v
				}
			}
			if ids, ok := it.Attrs["security_group_ids"].([]any); ok {
				for _, x := range ids {
					if s, _ := x.(string); s != "" {
						n.SecurityGroupIDs = append(n.SecurityGroupIDs, s)
					}
				}
			}
		}
		// 先判「云端还在不在」：资源被删时漂移项的动作是 create，
		// 标成「漂移」会让人以为只是配置不一致，实际是丢了。
		switch {
		case !hasKey(invByID, n.ID):
			n.Status = NodeMissing
		case drift[r.wsID+"|"+n.Address]:
			n.Status = NodeDrifted
		}
		nodes = append(nodes, n)
		seen[n.ID] = true
	}
	for _, it := range inv {
		if seen[it.ID] {
			continue
		}
		n := Node{
			Type: it.Type, ID: it.ID, Name: it.Name, Region: it.Region,
			Status: NodeUnmanaged, VPCID: it.VPCID, VSwitchID: it.VSwitchID,
			Attrs: it.Attrs,
		}
		if ids, ok := it.Attrs["security_group_ids"].([]any); ok {
			for _, x := range ids {
				if s, _ := x.(string); s != "" {
					n.SecurityGroupIDs = append(n.SecurityGroupIDs, s)
				}
			}
		}
		nodes = append(nodes, n)
		seen[it.ID] = true
	}

	var edges []Edge
	for _, n := range nodes {
		if n.Type == "ecs" && n.VSwitchID != "" {
			edges = append(edges, Edge{From: n.VSwitchID, To: n.ID, Kind: "runs-on"})
		}
		if n.VPCID != "" && n.ID != n.VPCID {
			edges = append(edges, Edge{From: n.VPCID, To: n.ID, Kind: "in-vpc"})
		}
		for _, sg := range n.SecurityGroupIDs {
			edges = append(edges, Edge{From: sg, To: n.ID, Kind: "in-sg"})
		}
	}
	return nodes, edges, nil
}

func hasKey(m map[string]inventory.Item, k string) bool {
	_, ok := m[k]
	return ok
}

func attrStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// DriftCandidatesByAccount 挑出某账号下该检测的工作区。
// 手动检测时 minAge 传 0：人要立刻看到结果，不该被「距上次检测」窗口挡住。
func (s *Store) DriftCandidatesByAccount(ctx context.Context, accountID string, minAge time.Duration, limit int) ([]DriftCandidate, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT w.id::text, w.name
		FROM core_iac_workspaces w
		WHERE w.account_id = $1::uuid AND w.enabled AND w.last_applied_sha <> ''
		  AND (w.drift_checked_at IS NULL
		       OR w.drift_checked_at < now() - make_interval(secs => $2::double precision))
		  AND NOT EXISTS (
		      SELECT 1 FROM core_iac_runs r
		      WHERE r.workspace_id = w.id AND r.kind = 'drift'
		        AND r.state IN ('queued','running'))
		ORDER BY w.drift_checked_at NULLS FIRST
		LIMIT $3`, accountID, minAge.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DriftCandidate
	for rows.Next() {
		var c DriftCandidate
		if err := rows.Scan(&c.ID, &c.Name); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// WorkspacePathsByRepo 返回某账号下某仓库已登记的工作区：path → name。
// 发现器用它判断「这个目录是不是已经登记过」，避免重复建、也避免改名换 state。
func (s *Store) WorkspacePathsByRepo(ctx context.Context, accountID, repoURL string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT path, name FROM core_iac_workspaces WHERE account_id = $1::uuid AND repo_url = $2`,
		accountID, repoURL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, n string
		if err := rows.Scan(&p, &n); err != nil {
			return nil, err
		}
		out[p] = n
	}
	return out, rows.Err()
}

// WorkspaceNameTaken 判断名字是否已被占用（名字决定 state 路径，不能重复）。
func (s *Store) WorkspaceNameTaken(ctx context.Context, accountID, name string) (bool, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM core_iac_workspaces WHERE account_id = $1::uuid AND name = $2`,
		accountID, name).Scan(&n)
	return n > 0, err
}
