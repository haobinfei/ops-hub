// Package rules 是规则中心的持久层与发布模型（ADR 0003）。
//
// 单一真相源：alert_rule_state.active_version → alert_rule_releases.payload。
// alert_rules / alert_rule_edges 是生效版的物化表（只读展示/联表）；
// alert_rule_drafts / alert_rule_draft_edges 是按规则一份的共享草稿工作区；
// alert_rule_locks 只是编辑会话租约（15 分钟 TTL），不是草稿所有权。
package rules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"gopkg.in/yaml.v3"

	"github.com/haobinfei/ops-hub/internal/alertengine"
	"github.com/haobinfei/ops-hub/internal/core/audit"
)

const LockTTL = 15 * time.Minute

var (
	ErrNotFound       = errors.New("规则不存在")
	ErrLockedByOther  = errors.New("规则正被他人检出")
	ErrNotCheckedOut  = errors.New("未检出该规则")
	ErrLockExpired    = errors.New("检出已过期，请重新检出")
	ErrNoDrafts       = errors.New("没有待发布的草稿")
	ErrVersionMissing = errors.New("版本不存在")
)

// RuleJSON 是规则在库/发布快照/API/草稿中的稳定表示。
// alertengine.Rule 的字段 1:1，时长用秒表示（避免 JSON 里出现纳秒整数）。
type RuleJSON struct {
	ID             string            `json:"id" yaml:"id"`
	Name           string            `json:"name" yaml:"name"`
	Expr           string            `json:"expr" yaml:"expr"`
	ForSeconds     int               `json:"for_seconds" yaml:"for_seconds"`
	RecoverSeconds int               `json:"recover_seconds" yaml:"recover_seconds"`
	Severity       string            `json:"severity" yaml:"severity"`
	Team           string            `json:"team" yaml:"team"`
	Cluster        string            `json:"cluster,omitempty" yaml:"cluster,omitempty"`
	Datasource     string            `json:"datasource" yaml:"datasource"`
	Labels         map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`
	Annotations    map[string]string `json:"annotations,omitempty" yaml:"annotations,omitempty"`
	Enabled        bool              `json:"enabled" yaml:"enabled"`
	Notify         string            `json:"notify" yaml:"notify"`
	Scope          string            `json:"scope,omitempty" yaml:"scope,omitempty"`
	Signal         string            `json:"signal,omitempty" yaml:"signal,omitempty"`
}

func RuleFromEngine(r alertengine.Rule) RuleJSON {
	ds := r.Datasource
	if ds == "" {
		ds = "vm"
	}
	notify := r.Notify
	if notify == "" {
		notify = "ticket"
	}
	return RuleJSON{
		ID: r.ID, Name: r.Name, Expr: r.Expr,
		ForSeconds: int(r.For.Seconds()), RecoverSeconds: int(r.Recover.Seconds()),
		Severity: r.Severity, Team: r.TeamName, Cluster: r.Cluster, Datasource: ds,
		Labels: r.Labels, Annotations: r.Annotations, Enabled: r.Enabled,
		Notify: notify, Scope: r.Scope, Signal: r.Signal,
	}
}

func (r RuleJSON) ToEngine() alertengine.Rule {
	ds := r.Datasource
	if ds == "" {
		ds = "vm"
	}
	notify := r.Notify
	if notify == "" {
		notify = "ticket"
	}
	return alertengine.Rule{
		ID: r.ID, Name: r.Name, Expr: r.Expr,
		For:      time.Duration(r.ForSeconds) * time.Second,
		Recover:  time.Duration(r.RecoverSeconds) * time.Second,
		Severity: r.Severity, TeamName: r.Team, Cluster: r.Cluster, Datasource: ds,
		Labels: r.Labels, Annotations: r.Annotations, Enabled: r.Enabled,
		Notify: notify, Scope: r.Scope, Signal: r.Signal,
	}
}

// Snapshot 是一个版本的完整内容（全量快照）。
type Snapshot struct {
	Rules []RuleJSON             `json:"rules"`
	Edges []alertengine.RuleEdge `json:"edges"`
}

func newSnapshotFromEngine(rules []alertengine.Rule, edges []alertengine.RuleEdge) Snapshot {
	s := Snapshot{Rules: make([]RuleJSON, 0, len(rules)), Edges: make([]alertengine.RuleEdge, 0, len(edges))}
	for _, r := range rules {
		s.Rules = append(s.Rules, RuleFromEngine(r))
	}
	s.Edges = append(s.Edges, edges...)
	n := normalizeSnapshot(&s)
	_ = n
	return s
}

func normalizeSnapshot(s *Snapshot) error {
	if s.Rules == nil {
		s.Rules = []RuleJSON{}
	}
	if s.Edges == nil {
		s.Edges = []alertengine.RuleEdge{}
	}
	sort.Slice(s.Rules, func(i, j int) bool { return s.Rules[i].ID < s.Rules[j].ID })
	sort.Slice(s.Edges, func(i, j int) bool {
		a, b := s.Edges[i], s.Edges[j]
		if a.From != b.From {
			return a.From < b.From
		}
		if a.To != b.To {
			return a.To < b.To
		}
		return a.Kind < b.Kind
	})
	return nil
}

func (s Snapshot) engine() ([]alertengine.Rule, []alertengine.RuleEdge) {
	rr := make([]alertengine.Rule, 0, len(s.Rules))
	for _, r := range s.Rules {
		rr = append(rr, r.ToEngine())
	}
	ee := make([]alertengine.RuleEdge, 0, len(s.Edges))
	ee = append(ee, s.Edges...)
	return rr, ee
}

type Draft struct {
	RuleID      string                 `json:"rule_id"`
	BaseVersion int                    `json:"base_version"`
	Rev         int                    `json:"rev"`
	UpdatedBy   string                 `json:"updated_by"`
	UpdatedAt   time.Time              `json:"updated_at"`
	Deleted     bool                   `json:"deleted,omitempty"`
	Rule        RuleJSON               `json:"rule"`
	Edges       []alertengine.RuleEdge `json:"edges"`
}

type Lock struct {
	RuleID           string    `json:"rule_id"`
	Owner            string    `json:"-"`
	HolderEmail      string    `json:"holder_email"`
	HolderName       string    `json:"holder_name"`
	AcquiredAt       time.Time `json:"acquired_at"`
	ExpiresAt        time.Time `json:"expires_at"`
	Mine             bool      `json:"mine"`
	RemainingSeconds int       `json:"remaining_seconds"`
	Takeover         *Lock     `json:"takeover,omitempty"`
	Expired          bool      `json:"expired,omitempty"`
}

func (l *Lock) public(now time.Time) *Lock {
	if l == nil {
		return nil
	}
	cp := *l
	rem := int(cp.ExpiresAt.Sub(now).Seconds())
	if rem < 0 {
		rem = 0
	}
	cp.RemainingSeconds = rem
	if !cp.ExpiresAt.After(now) {
		cp.Expired = true
	}
	return &cp
}

type Store struct {
	pool  *pgxpool.Pool
	audit *audit.Recorder
}

func NewStore(pool *pgxpool.Pool, rec *audit.Recorder) *Store {
	return &Store{pool: pool, audit: rec}
}

func (s *Store) record(ctx context.Context, actor, actorID, action, ruleID string, detail map[string]any) {
	if s.audit == nil {
		return
	}
	_ = s.audit.Record(ctx, actor, actorID, action, "alert_rule", ruleID, detail)
}

func (s *Store) ActiveVersion(ctx context.Context) (int, error) {
	var v int
	err := s.pool.QueryRow(ctx, `SELECT active_version FROM alert_rule_state WHERE id = 1`).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return v, err
}

func (s *Store) LoadRelease(ctx context.Context, version int) (Snapshot, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT payload FROM alert_rule_releases WHERE version = $1`, version).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, ErrVersionMissing
	}
	if err != nil {
		return Snapshot{}, err
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return Snapshot{}, fmt.Errorf("解析版本 %d 快照失败: %w", version, err)
	}
	_ = normalizeSnapshot(&snap)
	return snap, nil
}

func (s *Store) loadReleaseTx(ctx context.Context, tx pgx.Tx, version int) (Snapshot, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT payload FROM alert_rule_releases WHERE version = $1`, version).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, ErrVersionMissing
	}
	if err != nil {
		return Snapshot{}, err
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return Snapshot{}, err
	}
	_ = normalizeSnapshot(&snap)
	return snap, nil
}

// LoadActive 读取当前生效版本。active_version=0 时返回空快照（尚未导入）。
func (s *Store) LoadActive(ctx context.Context) (Snapshot, int, error) {
	v, err := s.ActiveVersion(ctx)
	if err != nil {
		return Snapshot{}, 0, err
	}
	if v == 0 {
		return Snapshot{Rules: []RuleJSON{}, Edges: []alertengine.RuleEdge{}}, 0, nil
	}
	snap, err := s.LoadRelease(ctx, v)
	if err != nil {
		return Snapshot{}, v, err
	}
	return snap, v, nil
}

// ---------- 发布事务 ----------

type ReleaseInfo struct {
	Version     int       `json:"version"`
	PublishedAt time.Time `json:"published_at"`
	PublishedBy string    `json:"published_by"`
	Note        string    `json:"note"`
	RuleCount   int       `json:"rule_count"`
	EdgeCount   int       `json:"edge_count"`
}

func (s *Store) History(ctx context.Context) ([]ReleaseInfo, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT version, published_at, published_by, note,
		       COALESCE(jsonb_array_length(payload->'rules'), 0),
		       COALESCE(jsonb_array_length(payload->'edges'), 0)
		FROM alert_rule_releases ORDER BY version DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReleaseInfo{}
	for rows.Next() {
		var r ReleaseInfo
		if err := rows.Scan(&r.Version, &r.PublishedAt, &r.PublishedBy, &r.Note, &r.RuleCount, &r.EdgeCount); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func materialize(ctx context.Context, tx pgx.Tx, snap Snapshot) error {
	if _, err := tx.Exec(ctx, `DELETE FROM alert_rule_edges`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM alert_rules`); err != nil {
		return err
	}
	for _, r := range snap.Rules {
		labels, _ := json.Marshal(nonNilMap(r.Labels))
		ann, _ := json.Marshal(nonNilMap(r.Annotations))
		ds := r.Datasource
		if ds == "" {
			ds = "vm"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO alert_rules (id, name, expr, for_seconds, recover_seconds, severity,
				team_name, cluster, datasource, labels, annotations, enabled, notify, scope, signal)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,nullif($14,''),nullif($15,''))`,
			r.ID, r.Name, r.Expr, r.ForSeconds, r.RecoverSeconds, r.Severity,
			r.Team, r.Cluster, ds, labels, ann, r.Enabled, r.Notify, r.Scope, r.Signal); err != nil {
			return fmt.Errorf("物化规则 %s 失败: %w", r.ID, err)
		}
	}
	for _, e := range snap.Edges {
		if _, err := tx.Exec(ctx, `
			INSERT INTO alert_rule_edges (from_rule, to_rule, kind, scope, "equal", note)
			VALUES ($1,$2,$3,$4,$5,$6)`,
			e.From, e.To, e.Kind, e.Scope, e.Equal, e.Note); err != nil {
			return fmt.Errorf("物化边 %s → %s 失败: %w", e.From, e.To, err)
		}
	}
	return nil
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

type ValidationError struct{ Err error }

func (e *ValidationError) Error() string { return e.Err.Error() }
func (e *ValidationError) Unwrap() error { return e.Err }

type ConflictError struct{ Msg string }

func (e *ConflictError) Error() string { return e.Msg }

// Publish 发布全部共享草稿，生成 active_version+1 的新全量版本。
//
// 合并规则（ADR 0003 §5.1）：
//   - 草稿 base_version == active_version：直接套用到当前生效版；
//   - base_version 落后：检查该规则在「base → active」期间是否被别的发布改过，
//     改过则拒绝合并并提示重新检出；没改过则把本规则草稿套到最新生效版上按规则粒度合并。
//   - 校验跑在合并后的整版上；任一项失败整版不发布、草稿保留。
func (s *Store) Publish(ctx context.Context, actor, actorID, note string) (int, []string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var active int
	if err := tx.QueryRow(ctx, `SELECT active_version FROM alert_rule_state WHERE id = 1 FOR UPDATE`).Scan(&active); err != nil {
		return 0, nil, err
	}
	cur := Snapshot{Rules: []RuleJSON{}, Edges: []alertengine.RuleEdge{}}
	if active > 0 {
		cur, err = s.loadReleaseTx(ctx, tx, active)
		if err != nil {
			return 0, nil, err
		}
	}

	drafts, err := loadDraftsTx(ctx, tx, "")
	if err != nil {
		return 0, nil, err
	}
	if len(drafts) == 0 {
		return 0, nil, ErrNoDrafts
	}
	var baseCache = map[int]Snapshot{}
	loadBase := func(v int) (Snapshot, error) {
		if b, ok := baseCache[v]; ok {
			return b, nil
		}
		b, err := s.loadReleaseTx(ctx, tx, v)
		if err != nil {
			return Snapshot{}, err
		}
		baseCache[v] = b
		return b, nil
	}
	next, publishedIDs, err := MergeForPublish(cur, active, loadBase, drafts)
	if err != nil {
		return 0, nil, err
	}
	payload, err := json.Marshal(next)
	if err != nil {
		return 0, nil, err
	}
	newVersion := active + 1
	if _, err := tx.Exec(ctx, `
		INSERT INTO alert_rule_releases (version, payload, published_by, note)
		VALUES ($1, $2, $3, $4)`, newVersion, payload, actor, note); err != nil {
		return 0, nil, err
	}
	if err := materialize(ctx, tx, next); err != nil {
		return 0, nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE alert_rule_state SET active_version=$1, updated_at=now() WHERE id=1`, newVersion); err != nil {
		return 0, nil, err
	}
	for _, id := range publishedIDs {
		if _, err := tx.Exec(ctx, `DELETE FROM alert_rule_draft_edges WHERE rule_id=$1`, id); err != nil {
			return 0, nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM alert_rule_drafts WHERE rule_id=$1`, id); err != nil {
			return 0, nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM alert_rule_locks WHERE rule_id=$1`, id); err != nil {
			return 0, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, err
	}
	warnings := s.mismatchWarnings(ctx, cur, next)
	s.record(ctx, actor, actorID, "alert_rule.publish", "", map[string]any{
		"version": newVersion, "from_version": active, "note": note,
		"rules": publishedIDs, "edge_count": len(next.Edges), "warnings": warnings,
	})
	return newVersion, warnings, nil
}

// CheckDraftRev 校验草稿修订号（防丢更新）：检出后草稿被他人/旧标签页更新过时拒绝。
func CheckDraftRev(expected, baseRev int, by string, at time.Time) error {
	if expected == baseRev {
		return nil
	}
	return &ConflictError{Msg: fmt.Sprintf("草稿已被 %s 于 %s 更新（当前 rev=%d），请刷新后合并",
		by, at.Local().Format("15:04"), expected)}
}

// MergeForPublish 是发布时的纯合并逻辑（发布校验跑在合并后的整版上）：
//   - 草稿 base_version == active_version：直接套用；
//   - base_version 落后：检查该规则在 base→active 期间是否被别的发布改过，
//     改过则返回 ConflictError（整版不发布、草稿保留）；没改过按规则粒度合并。
//   - 每条规则只发布被改动的差异，不同规则可并发各自发布、互不覆盖。
func MergeForPublish(active Snapshot, activeVersion int, loadBase func(int) (Snapshot, error), drafts []Draft) (Snapshot, []string, error) {
	if len(drafts) == 0 {
		return Snapshot{}, nil, ErrNoDrafts
	}
	ruleMap := map[string]RuleJSON{}
	for _, r := range active.Rules {
		ruleMap[r.ID] = r
	}
	edgeList := append([]alertengine.RuleEdge(nil), active.Edges...)
	publishedIDs := make([]string, 0, len(drafts))
	for _, d := range drafts {
		if d.BaseVersion != activeVersion {
			base, err := loadBase(d.BaseVersion)
			if err != nil {
				return Snapshot{}, nil, &ConflictError{Msg: fmt.Sprintf("规则 %s 的草稿基于版本 %d，但找不到该版本，请重新检出", d.RuleID, d.BaseVersion)}
			}
			var baseRule *RuleJSON
			for i := range base.Rules {
				if base.Rules[i].ID == d.RuleID {
					baseRule = &base.Rules[i]
					break
				}
			}
			curRule, curHas := ruleMap[d.RuleID]
			baseEdges := outEdges(base.Edges, d.RuleID)
			curEdges := outEdges(edgeList, d.RuleID)
			if baseRule == nil && curHas {
				return Snapshot{}, nil, &ConflictError{Msg: fmt.Sprintf("规则 %s 在草稿期间已被其他发布新增/修改，请刷新后合并", d.RuleID)}
			}
			if baseRule != nil {
				if !curHas || !jsonEqual(*baseRule, curRule) || !jsonEqual(baseEdges, curEdges) {
					return Snapshot{}, nil, &ConflictError{Msg: fmt.Sprintf("规则 %s 在草稿期间已被其他发布修改，请刷新后合并", d.RuleID)}
				}
			}
		}
		filtered := make([]alertengine.RuleEdge, 0, len(edgeList))
		for _, e := range edgeList {
			if e.From != d.RuleID {
				filtered = append(filtered, e)
			}
		}
		edgeList = filtered
		if d.Deleted {
			delete(ruleMap, d.RuleID)
		} else {
			ruleMap[d.RuleID] = d.Rule
			for _, e := range d.Edges {
				e.From = d.RuleID
				edgeList = append(edgeList, e)
			}
		}
		publishedIDs = append(publishedIDs, d.RuleID)
	}
	next := Snapshot{Rules: make([]RuleJSON, 0, len(ruleMap)), Edges: edgeList}
	for _, r := range ruleMap {
		next.Rules = append(next.Rules, r)
	}
	_ = normalizeSnapshot(&next)
	engRules, engEdges := next.engine()
	if err := alertengine.ValidateRules(engRules, engEdges); err != nil {
		return Snapshot{}, nil, &ValidationError{Err: err}
	}
	return next, publishedIDs, nil
}

// Rollback 前向回滚：取目标版本 payload 生成 active_version+1 的新版本。
func (s *Store) Rollback(ctx context.Context, actor, actorID string, target int, note string) (int, []string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var active int
	if err := tx.QueryRow(ctx, `SELECT active_version FROM alert_rule_state WHERE id = 1 FOR UPDATE`).Scan(&active); err != nil {
		return 0, nil, err
	}
	cur := Snapshot{Rules: []RuleJSON{}, Edges: []alertengine.RuleEdge{}}
	if active > 0 {
		cur, err = s.loadReleaseTx(ctx, tx, active)
		if err != nil {
			return 0, nil, err
		}
	}
	src, err := s.loadReleaseTx(ctx, tx, target)
	if err != nil {
		return 0, nil, err
	}
	engRules, engEdges := src.engine()
	if err := alertengine.ValidateRules(engRules, engEdges); err != nil {
		return 0, nil, &ValidationError{Err: err}
	}
	payload, err := json.Marshal(src)
	if err != nil {
		return 0, nil, err
	}
	nv := active + 1
	msg := fmt.Sprintf("rollback to v%d", target)
	if strings.TrimSpace(note) != "" {
		msg += "；" + strings.TrimSpace(note)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO alert_rule_releases (version, payload, published_by, note) VALUES ($1,$2,$3,$4)`,
		nv, payload, actor, msg); err != nil {
		return 0, nil, err
	}
	if err := materialize(ctx, tx, src); err != nil {
		return 0, nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE alert_rule_state SET active_version=$1, updated_at=now() WHERE id=1`, nv); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, err
	}
	warnings := s.mismatchWarnings(ctx, cur, src)
	s.record(ctx, actor, actorID, "alert_rule.rollback", "", map[string]any{
		"from_version": active, "version": nv, "target_version": target, "note": note,
		"warnings": warnings,
	})
	return nv, warnings, nil
}

// ---------- 草稿与检出锁 ----------

func jsonEqual(a, b any) bool {
	ba, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	// map 序列化顺序在 Go 里是确定的（sorted keys），可直接比字节。
	return string(ba) == string(bb)
}

func outEdges(edges []alertengine.RuleEdge, ruleID string) []alertengine.RuleEdge {
	out := []alertengine.RuleEdge{}
	for _, e := range edges {
		if e.From == ruleID {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].To != out[j].To {
			return out[i].To < out[j].To
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

func loadDraftsTx(ctx context.Context, tx pgx.Tx, ruleID string) ([]Draft, error) {
	q := `SELECT rule_id, base_version, rev, updated_by, updated_at, deleted, payload
	      FROM alert_rule_drafts`
	args := []any{}
	if ruleID != "" {
		q += ` WHERE rule_id = $1`
		args = append(args, ruleID)
	}
	q += ` ORDER BY rule_id`
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Draft{}
	for rows.Next() {
		var d Draft
		var raw []byte
		if err := rows.Scan(&d.RuleID, &d.BaseVersion, &d.Rev, &d.UpdatedBy, &d.UpdatedAt, &d.Deleted, &raw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(raw, &d.Rule)
		if d.Rule.ID == "" {
			d.Rule.ID = d.RuleID
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		es, err := loadDraftEdgesTx(ctx, tx, out[i].RuleID)
		if err != nil {
			return nil, err
		}
		out[i].Edges = es
	}
	return out, nil
}

func loadDraftEdgesTx(ctx context.Context, tx pgx.Tx, ruleID string) ([]alertengine.RuleEdge, error) {
	rows, err := tx.Query(ctx, `
		SELECT from_rule, to_rule, kind, scope, "equal", note
		FROM alert_rule_draft_edges WHERE rule_id = $1 ORDER BY to_rule, kind`, ruleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []alertengine.RuleEdge{}
	for rows.Next() {
		var e alertengine.RuleEdge
		if err := rows.Scan(&e.From, &e.To, &e.Kind, &e.Scope, &e.Equal, &e.Note); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) GetLock(ctx context.Context, ruleID, actor string) (*Lock, error) {
	var l Lock
	err := s.pool.QueryRow(ctx, `
		SELECT rule_id, owner, holder_email, holder_name, acquired_at, expires_at
		FROM alert_rule_locks WHERE rule_id = $1`, ruleID).
		Scan(&l.RuleID, &l.Owner, &l.HolderEmail, &l.HolderName, &l.AcquiredAt, &l.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	l.Mine = l.Owner == actor
	now := time.Now()
	if !l.ExpiresAt.After(now) && !l.Mine {
		// 过期锁视为可抢：页面上不再显示"正在编辑"。
		return nil, nil
	}
	return l.public(now), nil
}

func (s *Store) GetDraft(ctx context.Context, ruleID string) (*Draft, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	list, err := loadDraftsTx(ctx, tx, ruleID)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	return &list[0], nil
}

// Checkout 打开规则即检出（或续期）；若他人持锁且未过期则只读返回对方锁。
func (s *Store) Checkout(ctx context.Context, ruleID, actor, email, name string) (*Lock, error) {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM alert_rules WHERE id=$1)`, ruleID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var prev *Lock
	var old Lock
	err = tx.QueryRow(ctx, `
		SELECT rule_id, owner, holder_email, holder_name, acquired_at, expires_at
		FROM alert_rule_locks WHERE rule_id=$1 FOR UPDATE`, ruleID).
		Scan(&old.RuleID, &old.Owner, &old.HolderEmail, &old.HolderName, &old.AcquiredAt, &old.ExpiresAt)
	if err == nil {
		if old.Owner != actor && old.ExpiresAt.After(time.Now()) {
			old.Mine = false
			cp := old.public(time.Now())
			_ = tx.Rollback(ctx)
			return cp, ErrLockedByOther
		}
		if old.Owner != actor {
			prev = old.public(time.Now())
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	if prev != nil {
		_, err = tx.Exec(ctx, `
			UPDATE alert_rule_locks
			SET owner=$2, holder_email=$3, holder_name=$4, acquired_at=now(), expires_at=now() + make_interval(secs => $5)
			WHERE rule_id=$1`, ruleID, actor, email, name, int(LockTTL.Seconds()))
	} else {
		_, err = tx.Exec(ctx, `
			INSERT INTO alert_rule_locks (rule_id, owner, holder_email, holder_name, acquired_at, expires_at)
			VALUES ($1,$2,$3,$4,now(), now() + make_interval(secs => $5))
			ON CONFLICT (rule_id) DO UPDATE
			SET owner=EXCLUDED.owner, holder_email=EXCLUDED.holder_email, holder_name=EXCLUDED.holder_name,
			    acquired_at=now(), expires_at=EXCLUDED.expires_at
			WHERE alert_rule_locks.owner = EXCLUDED.owner OR alert_rule_locks.expires_at <= now()`,
			ruleID, actor, email, name, int(LockTTL.Seconds()))
	}
	if err != nil {
		return nil, err
	}
	var l Lock
	if err := tx.QueryRow(ctx, `
		SELECT rule_id, owner, holder_email, holder_name, acquired_at, expires_at
		FROM alert_rule_locks WHERE rule_id=$1`, ruleID).
		Scan(&l.RuleID, &l.Owner, &l.HolderEmail, &l.HolderName, &l.AcquiredAt, &l.ExpiresAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	l.Mine = true
	if prev != nil {
		l.Takeover = prev
	}
	return l.public(time.Now()), nil
}

// ReleaseLock 放弃检出：只释放锁，草稿保留。
func (s *Store) ReleaseLock(ctx context.Context, ruleID, actor string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var owner string
	err = tx.QueryRow(ctx, `SELECT owner FROM alert_rule_locks WHERE rule_id=$1 FOR UPDATE`, ruleID).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	if owner != actor {
		return ErrLockedByOther
	}
	if _, err := tx.Exec(ctx, `DELETE FROM alert_rule_locks WHERE rule_id=$1`, ruleID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SaveDraft 保存草稿并立即释放锁（ADR 0003 §5.1）。
// baseRev 是检出时看到的草稿修订号（没有草稿=0）；不匹配则拒绝防丢更新。
func (s *Store) SaveDraft(ctx context.Context, actor, actorID, ruleID string, baseRev int, rule RuleJSON, edges []alertengine.RuleEdge, deleted bool) (*Draft, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var owner string
	var expires time.Time
	err = tx.QueryRow(ctx, `SELECT owner, expires_at FROM alert_rule_locks WHERE rule_id=$1 FOR UPDATE`, ruleID).Scan(&owner, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotCheckedOut
	}
	if err != nil {
		return nil, err
	}
	if owner != actor {
		return nil, ErrLockedByOther
	}
	if !expires.After(time.Now()) {
		return nil, ErrLockExpired
	}

	var curRev, curBase int
	var curBy string
	var curAt time.Time
	hasDraft := true
	err = tx.QueryRow(ctx, `SELECT rev, base_version, updated_by, updated_at FROM alert_rule_drafts WHERE rule_id=$1 FOR UPDATE`, ruleID).
		Scan(&curRev, &curBase, &curBy, &curAt)
	if errors.Is(err, pgx.ErrNoRows) {
		hasDraft = false
	} else if err != nil {
		return nil, err
	}
	expected := curRev
	if !hasDraft {
		expected = 0
	}
	if !hasDraft {
		curBy, curAt = "", time.Now()
	}
	if err := CheckDraftRev(expected, baseRev, curBy, curAt); err != nil {
		return nil, err
	}
	var active int
	if err := tx.QueryRow(ctx, `SELECT active_version FROM alert_rule_state WHERE id=1`).Scan(&active); err != nil {
		return nil, err
	}
	baseVersion := active
	if hasDraft {
		baseVersion = curBase
	}
	rule.ID = ruleID
	if rule.Notify == "" {
		rule.Notify = "ticket"
	}
	payload, err := json.Marshal(rule)
	if err != nil {
		return nil, err
	}
	rev := expected + 1
	if _, err := tx.Exec(ctx, `
		INSERT INTO alert_rule_drafts (rule_id, base_version, rev, updated_by, updated_at, deleted, payload)
		VALUES ($1,$2,$3,$4,now(),$5,$6)
		ON CONFLICT (rule_id) DO UPDATE
		SET rev=EXCLUDED.rev, updated_by=EXCLUDED.updated_by, updated_at=now(),
		    deleted=EXCLUDED.deleted, payload=EXCLUDED.payload`,
		ruleID, baseVersion, rev, actor, deleted, payload); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM alert_rule_draft_edges WHERE rule_id=$1`, ruleID); err != nil {
		return nil, err
	}
	if !deleted {
		for _, e := range edges {
			e.From = ruleID
			if e.From == e.To {
				return nil, &ValidationError{Err: fmt.Errorf("边自环：%s → %s", e.From, e.To)}
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO alert_rule_draft_edges (rule_id, from_rule, to_rule, kind, scope, "equal", note)
				VALUES ($1,$2,$3,$4,$5,$6,$7)
				ON CONFLICT (rule_id, from_rule, to_rule, kind) DO UPDATE
				SET scope=EXCLUDED.scope, "equal"=EXCLUDED."equal", note=EXCLUDED.note`,
				ruleID, e.From, e.To, e.Kind, e.Scope, e.Equal, e.Note); err != nil {
				return nil, err
			}
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM alert_rule_locks WHERE rule_id=$1 AND owner=$2`, ruleID, actor); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	var activeRule *RuleJSON
	if snap, _, err := s.LoadActive(ctx); err == nil {
		for i := range snap.Rules {
			if snap.Rules[i].ID == ruleID {
				activeRule = &snap.Rules[i]
				break
			}
		}
	}
	changed := diffRule(activeRule, rule)
	s.record(ctx, actor, actorID, "alert_rule.draft_save", ruleID, map[string]any{
		"rev": rev, "base_version": baseVersion, "deleted": deleted,
		"changed_fields": changed, "edges": len(edges),
	})
	return &Draft{
		RuleID: ruleID, BaseVersion: baseVersion, Rev: rev,
		UpdatedBy: actor, UpdatedAt: time.Now(), Deleted: deleted,
		Rule: rule, Edges: edges,
	}, nil
}

func diffRule(old *RuleJSON, nw RuleJSON) []string {
	if old == nil {
		return []string{"*new*"}
	}
	var out []string
	add := func(name string, changed bool) {
		if changed {
			out = append(out, name)
		}
	}
	add("name", old.Name != nw.Name)
	add("expr", old.Expr != nw.Expr)
	add("for_seconds", old.ForSeconds != nw.ForSeconds)
	add("recover_seconds", old.RecoverSeconds != nw.RecoverSeconds)
	add("severity", old.Severity != nw.Severity)
	add("team", old.Team != nw.Team)
	add("cluster", old.Cluster != nw.Cluster)
	add("datasource", old.Datasource != nw.Datasource)
	add("labels", !jsonEqual(old.Labels, nw.Labels))
	add("annotations", !jsonEqual(old.Annotations, nw.Annotations))
	add("enabled", old.Enabled != nw.Enabled)
	add("notify", old.Notify != nw.Notify)
	add("scope", old.Scope != nw.Scope)
	add("signal", old.Signal != nw.Signal)
	return out
}

// DiscardDraft 丢弃草稿（单独确认 + 审计）；只允许未检出或本人持锁时做。
func (s *Store) DiscardDraft(ctx context.Context, actor, actorID, ruleID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var owner string
	err = tx.QueryRow(ctx, `SELECT owner FROM alert_rule_locks WHERE rule_id=$1 FOR UPDATE`, ruleID).Scan(&owner)
	if err == nil && owner != actor {
		return ErrLockedByOther
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM alert_rule_draft_edges WHERE rule_id=$1`, ruleID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM alert_rule_drafts WHERE rule_id=$1`, ruleID)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.record(ctx, actor, actorID, "alert_rule.draft_discard", ruleID, map[string]any{"rows": tag.RowsAffected()})
	return nil
}

// ---------- 读模型：列表 / 详情 / 图 / 缺口 ----------

type RuleListItem struct {
	RuleJSON
	Draft *Draft `json:"draft,omitempty"`
	Lock  *Lock  `json:"lock,omitempty"`
}

func (s *Store) List(ctx context.Context, actor string) ([]RuleListItem, int, error) {
	snap, version, err := s.LoadActive(ctx)
	if err != nil {
		return nil, version, err
	}
	drafts := map[string]*Draft{}
	if tx, err := s.pool.Begin(ctx); err == nil {
		list, _ := loadDraftsTx(ctx, tx, "")
		_ = tx.Rollback(ctx)
		for i := range list {
			d := list[i]
			drafts[d.RuleID] = &d
		}
	}
	locks := map[string]*Lock{}
	rows, err := s.pool.Query(ctx, `
		SELECT rule_id, owner, holder_email, holder_name, acquired_at, expires_at
		FROM alert_rule_locks WHERE expires_at > now()`)
	if err == nil {
		for rows.Next() {
			var l Lock
			if rows.Scan(&l.RuleID, &l.Owner, &l.HolderEmail, &l.HolderName, &l.AcquiredAt, &l.ExpiresAt) == nil {
				l.Mine = l.Owner == actor
				locks[l.RuleID] = l.public(time.Now())
			}
		}
		rows.Close()
	}
	out := make([]RuleListItem, 0, len(snap.Rules))
	for _, r := range snap.Rules {
		item := RuleListItem{RuleJSON: r, Draft: drafts[r.ID], Lock: locks[r.ID]}
		out = append(out, item)
	}
	return out, version, nil
}

type RuleDetail struct {
	Rule     RuleJSON               `json:"rule"`
	Draft    *Draft                 `json:"draft,omitempty"`
	Lock     *Lock                  `json:"lock,omitempty"`
	OutEdges []alertengine.RuleEdge `json:"out_edges"`
	InEdges  []alertengine.RuleEdge `json:"in_edges"`
	Version  int                    `json:"version"`
}

func (s *Store) Detail(ctx context.Context, ruleID, actor string) (*RuleDetail, error) {
	snap, version, err := s.LoadActive(ctx)
	if err != nil {
		return nil, err
	}
	var found *RuleJSON
	for i := range snap.Rules {
		if snap.Rules[i].ID == ruleID {
			found = &snap.Rules[i]
			break
		}
	}
	if found == nil {
		return nil, ErrNotFound
	}
	d, err := s.GetDraft(ctx, ruleID)
	if err != nil {
		return nil, err
	}
	lock, err := s.GetLock(ctx, ruleID, actor)
	if err != nil {
		return nil, err
	}
	out := &RuleDetail{Rule: *found, Draft: d, Lock: lock, Version: version}
	out.OutEdges = outEdges(snap.Edges, ruleID)
	out.InEdges = []alertengine.RuleEdge{}
	for _, e := range snap.Edges {
		if e.To == ruleID {
			out.InEdges = append(out.InEdges, e)
		}
	}
	return out, nil
}

type RuleSummary struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Team   string `json:"team"`
	Notify string `json:"notify"`
	Expr   string `json:"expr,omitempty"`
}

type GapView struct {
	Version       int            `json:"version"`
	Total         int            `json:"total"`
	MissingScope  []RuleSummary  `json:"missing_scope"`
	MissingSignal []RuleSummary  `json:"missing_signal"`
	LeadNoNext    []RuleSummary  `json:"lead_no_next_stop"`
	Counts        map[string]int `json:"counts"`
}

func summarize(r RuleJSON) RuleSummary {
	return RuleSummary{ID: r.ID, Name: r.Name, Team: r.Team, Notify: r.Notify, Expr: r.Expr}
}

func (s *Store) Gaps(ctx context.Context) (*GapView, error) {
	snap, version, err := s.LoadActive(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]RuleJSON{}
	for _, r := range snap.Rules {
		byID[r.ID] = r
	}
	causes := map[string][]string{}
	for _, e := range snap.Edges {
		if e.Kind == alertengine.EdgeCauses {
			causes[e.From] = append(causes[e.From], e.To)
		}
	}
	g := &GapView{
		Version: version, Total: len(snap.Rules),
		MissingScope: []RuleSummary{}, MissingSignal: []RuleSummary{}, LeadNoNext: []RuleSummary{},
	}
	g.Counts = map[string]int{}
	for _, r := range snap.Rules {
		if strings.TrimSpace(r.Scope) == "" {
			g.MissingScope = append(g.MissingScope, summarize(r))
		}
		if strings.TrimSpace(r.Signal) == "" {
			g.MissingSignal = append(g.MissingSignal, summarize(r))
		}
		if r.Notify == "evidence" {
			// 从 causes 下游可达的 ticket 候选
			seen := map[string]bool{}
			stack := append([]string(nil), causes[r.ID]...)
			hasTicket := false
			for len(stack) > 0 {
				cur := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if cur == r.ID || seen[cur] {
					continue
				}
				seen[cur] = true
				if d, ok := byID[cur]; ok && d.Notify == "ticket" {
					hasTicket = true
					break
				}
				stack = append(stack, causes[cur]...)
			}
			if !hasTicket {
				g.LeadNoNext = append(g.LeadNoNext, summarize(r))
			}
		}
	}
	sortSummaries(g.MissingScope)
	sortSummaries(g.MissingSignal)
	sortSummaries(g.LeadNoNext)
	g.Counts["missing_scope"] = len(g.MissingScope)
	g.Counts["missing_signal"] = len(g.MissingSignal)
	g.Counts["lead_no_next_stop"] = len(g.LeadNoNext)
	return g, nil
}

func sortSummaries(list []RuleSummary) {
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
}

type GraphNode struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Team          string `json:"team"`
	Notify        string `json:"notify"`
	Scope         string `json:"scope,omitempty"`
	Signal        string `json:"signal,omitempty"`
	Enabled       bool   `json:"enabled"`
	Depth         int    `json:"depth"`
	InDegree      int    `json:"in_degree"`
	OutDegree     int    `json:"out_degree"`
	Isolated      bool   `json:"isolated"`
	HasTicketNext bool   `json:"has_ticket_next_stop"`
}

type GraphView struct {
	Version int                    `json:"version"`
	Nodes   []GraphNode            `json:"nodes"`
	Edges   []alertengine.RuleEdge `json:"edges"`
}

func computeDepths(rules []RuleJSON, edges []alertengine.RuleEdge) map[string]int {
	up := map[string][]string{}
	for _, e := range edges {
		if e.Kind == alertengine.EdgeCauses {
			up[e.To] = append(up[e.To], e.From)
		}
	}
	memo := map[string]int{}
	var dfs func(string, map[string]bool) int
	dfs = func(id string, visiting map[string]bool) int {
		if v, ok := memo[id]; ok {
			return v
		}
		if visiting[id] {
			return 0 // ValidateRules 应已拦环；防御性截断
		}
		visiting[id] = true
		best := 0
		for _, p := range up[id] {
			if d := dfs(p, visiting) + 1; d > best {
				best = d
			}
		}
		delete(visiting, id)
		memo[id] = best
		return best
	}
	for _, r := range rules {
		dfs(r.ID, map[string]bool{})
	}
	return memo
}

func (s *Store) Graph(ctx context.Context) (*GraphView, error) {
	snap, version, err := s.LoadActive(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]RuleJSON{}
	for _, r := range snap.Rules {
		byID[r.ID] = r
	}
	causesOut := map[string][]string{}
	causesIn := map[string]int{}
	for _, e := range snap.Edges {
		if e.Kind == alertengine.EdgeCauses {
			causesOut[e.From] = append(causesOut[e.From], e.To)
			causesIn[e.To]++
		}
	}
	depths := computeDepths(snap.Rules, snap.Edges)
	nodes := make([]GraphNode, 0, len(snap.Rules))
	for _, r := range snap.Rules {
		seen := map[string]bool{}
		stack := append([]string(nil), causesOut[r.ID]...)
		hasTicket := false
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if cur == r.ID || seen[cur] {
				continue
			}
			seen[cur] = true
			if d, ok := byID[cur]; ok && d.Notify == "ticket" {
				hasTicket = true
				break
			}
			stack = append(stack, causesOut[cur]...)
		}
		n := GraphNode{
			ID: r.ID, Name: r.Name, Team: r.Team, Notify: r.Notify,
			Scope: r.Scope, Signal: r.Signal, Enabled: r.Enabled,
			Depth: depths[r.ID], InDegree: causesIn[r.ID], OutDegree: len(causesOut[r.ID]),
			Isolated:      causesIn[r.ID] == 0 && len(causesOut[r.ID]) == 0,
			HasTicketNext: hasTicket,
		}
		nodes = append(nodes, n)
	}
	return &GraphView{Version: version, Nodes: nodes, Edges: snap.Edges}, nil
}

// ExportYAML 只读导出当前生效版本（留档/事故回看，不是输入）。
func (s *Store) ExportYAML(ctx context.Context, version int) ([]byte, error) {
	snap, err := s.LoadRelease(ctx, version)
	if err != nil {
		return nil, err
	}
	doc := struct {
		Version int                    `yaml:"version"`
		Rules   []RuleJSON             `yaml:"rules"`
		Edges   []alertengine.RuleEdge `yaml:"edges,omitempty"`
	}{Version: version, Rules: snap.Rules, Edges: snap.Edges}
	return yaml.Marshal(doc)
}

// ---------- 导入现有 YAML（一次性）----------

type ImportReport struct {
	Version        int      `json:"version"`
	Rules          int      `json:"rules"`
	ImpliesEdges   int      `json:"implies_edges"`
	UnmatchedGlobs []string `json:"unmatched_globs,omitempty"`
	Notes          []string `json:"notes,omitempty"`
}

// ImportYAML 从旧 YAML 目录导入 version 1，并把 fault_rule_map 的 glob 桶
// 自动转成 implies 等价簇边（低置信、待人工删改）。解析不上的进报告。
func (s *Store) ImportYAML(ctx context.Context, dir string) (*ImportReport, error) {
	rr, err := alertengine.LoadRules(dir)
	if err != nil {
		return nil, err
	}
	snap := newSnapshotFromEngine(rr, nil)
	if err := normalizeSnapshot(&snap); err != nil {
		return nil, err
	}
	rep := &ImportReport{Rules: len(snap.Rules), Notes: []string{}}
	// 已有生效版本则拒绝（导入只做一次）
	if v, err := s.ActiveVersion(ctx); err != nil {
		return nil, err
	} else if v > 0 {
		return nil, fmt.Errorf("已有生效版本 v%d，拒绝重复导入", v)
	}
	// 尝试读旧 fault_rule_map（表可能已被 drop）
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var hasMap bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('public.fault_rule_map') IS NOT NULL`).Scan(&hasMap); err != nil {
		return nil, err
	}
	edges, unmatched, err := s.globBucketEdges(ctx, tx, hasMap, snap)
	if err != nil {
		return nil, err
	}
	rep.UnmatchedGlobs = unmatched
	rep.ImpliesEdges = len(edges)
	snap.Edges = edges
	_ = normalizeSnapshot(&snap)
	engRules, engEdges := snap.engine()
	if err := alertengine.ValidateRules(engRules, engEdges); err != nil {
		return nil, &ValidationError{Err: err}
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO alert_rule_releases (version, payload, published_by, note)
		VALUES (1, $1, $2, $3)`, payload, "import", "imported from "+dir); err != nil {
		return nil, err
	}
	if err := materialize(ctx, tx, snap); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE alert_rule_state SET active_version=1, updated_at=now() WHERE id=1`); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	rep.Version = 1
	return rep, nil
}

func (s *Store) globBucketEdges(ctx context.Context, tx pgx.Tx, hasMap bool, snap Snapshot) ([]alertengine.RuleEdge, []string, error) {
	if !hasMap {
		return []alertengine.RuleEdge{}, nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT pattern, COALESCE(fault_class,''), COALESCE(notify,'') FROM fault_rule_map ORDER BY pattern`)
	if err != nil {
		return nil, nil, err
	}
	var maps []faultMapping
	for rows.Next() {
		var m faultMapping
		if err := rows.Scan(&m.pattern, &m.class, &m.notify); err != nil {
			rows.Close()
			return nil, nil, err
		}
		maps = append(maps, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	edges, unmatched := impliesClusterEdges(maps, snap.Rules)
	return edges, unmatched, nil
}

// faultMapping 是 fault_rule_map 的一行（旧收敛语义：规则名 glob → 类别 + 档位）。
type faultMapping struct{ pattern, class, notify string }

// impliesClusterEdges 把 glob 桶解析成等价簇链（ADR 0003 §3 迁移期来源）：
// 同一 class 匹配到的规则按 id 排序后相邻连 implies，低置信、待人工删改；
// 桶里声明的 notify 档位同时写回规则（fault_rule_map 是收敛语义列出现前的来源）。
//
// 同一对规则可能同时落在多个 class 桶里 —— alert_rule_edges 的主键是
// (from_rule, to_rule, kind)，不含 scope，重复链边会让物化撞主键
// （2026-12-22 预演第一次踩、修复未进 main；2027-01-01 生产导入第二次踩）。
// 这里按 (from,to,kind) 去重，保留 sort 后先出现的 class 的链边。
func impliesClusterEdges(maps []faultMapping, rules []RuleJSON) ([]alertengine.RuleEdge, []string) {
	byClass := map[string]map[string]string{} // class → ruleID → 命中的 pattern
	unmatched := []string{}
	for _, m := range maps {
		matched := false
		for i := range rules {
			ok, _ := path.Match(m.pattern, rules[i].Name)
			if !ok {
				continue
			}
			matched = true
			if m.notify == "ticket" || m.notify == "evidence" {
				rules[i].Notify = m.notify
			}
			if byClass[m.class] == nil {
				byClass[m.class] = map[string]string{}
			}
			byClass[m.class][rules[i].ID] = m.pattern
		}
		if !matched {
			unmatched = append(unmatched, m.pattern)
		}
	}
	edges := []alertengine.RuleEdge{}
	seen := map[string]bool{} // (from,to,kind)
	classes := make([]string, 0, len(byClass))
	for c := range byClass {
		classes = append(classes, c)
	}
	sort.Strings(classes)
	for _, c := range classes {
		set := byClass[c]
		if len(set) < 2 {
			continue
		}
		ids := make([]string, 0, len(set))
		for id := range set {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for i := 0; i+1 < len(ids); i++ {
			key := ids[i] + "\x00" + ids[i+1] + "\x00" + alertengine.EdgeImplies
			if seen[key] {
				continue
			}
			seen[key] = true
			edges = append(edges, alertengine.RuleEdge{
				From: ids[i], To: ids[i+1], Kind: alertengine.EdgeImplies, Scope: alertengine.ScopeGlobal,
				Note: fmt.Sprintf("migrated from fault_rule_map class %s (low confidence, review)", c),
			})
		}
	}
	return edges, unmatched
}
