package incident

// 仓储层：把决策引擎与 core_incidents 表接起来。
//
// 分两步是刻意的：
//   - Decide 只读（查活实例 + 算决策），可以在事务外跑，也可以只用于回放
//   - Apply  才写库，且只有 create / merge 两种动作
//
// 并发：merge_key 上有「未关闭唯一」部分索引，建表用 ON CONFLICT ... WHERE 兜住
// 两个 worker 同时给同一键建实例的情况 —— 不能靠先查后插，那是竞态。

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

type Store struct {
	pool   *pgxpool.Pool
	engine *Engine
}

func NewStore(pool *pgxpool.Pool, tree Tree) *Store {
	return &Store{pool: pool, engine: NewEngine(tree)}
}

// WithGate 注入依赖证据门（core 侧实现 DepLookup）。
func (s *Store) WithGate(l DepLookup) *Store {
	s.engine = s.engine.WithGate(NewGate(l))
	return s
}

// WithRepel 注入排斥门（core 侧实现 RepelLookup）：拆分过的单不再并回原实例。
func (s *Store) WithRepel(l RepelLookup) *Store {
	s.engine = s.engine.WithRepel(NewRepel(l))
	return s
}

func (s *Store) Engine() *Engine { return s.engine }

// Resolve 实现 ticket.IncidentResolver：给定告警算出 incident 并落库。
//
// 这是 ticket 包唯一的入口，返回 (id, 是否新建)。ambiguous 时返回空串 ——
// 平局不该硬挑，调用方按"无归属建单"处理，人工在页面上消歧。
func (s *Store) Resolve(ctx context.Context, in ResolveAlert) (string, bool, error) {
	alert := Alert{Class: in.Class, Dims: in.Dims, Scope: in.Scope, Dep: in.Dep,
		Rule: in.Rule, At: in.At, Fingerprint: in.Fingerprint}
	d, err := s.Decide(ctx, alert)
	if err != nil {
		return "", false, err
	}
	if d.Action == ActionAmbiguous {
		logx.Ctx(ctx).Warn("归并平局，留人工消歧", "rule", in.Rule, "class", in.Class,
			"candidates", d.Candidates, "reason", d.Reason)
		return "", false, nil
	}
	id, err := s.Apply(ctx, alert, d)
	if err != nil {
		return "", false, err
	}
	if d.Action == ActionCreate {
		logx.Ctx(ctx).Info("新建故障实例", "incident", id, "class", in.Class,
			"scope", d.Scope, "merge_key", d.MergeKey, "rule", in.Rule)
		return id, true, nil
	}
	logx.Ctx(ctx).Info("告警并入已有实例", "incident", id, "class", in.Class,
		"edge", d.Edge, "anchor_up", d.AnchorUp, "rule", in.Rule)
	return id, false, nil
}

// ResolveAlert 是 ticket 包传进来的告警信息（避免两个包互相 import）。
type ResolveAlert struct {
	Class string
	Dims  map[string]string
	Scope string
	Dep   string
	Rule  string
	At    time.Time
	// Fingerprint 只给排斥表用（拆分后的"别再并回来"）。
	Fingerprint string
}

// Decide 查活实例并给出归并判断。
func (s *Store) Decide(ctx context.Context, in Alert) (Decision, error) {
	live, err := s.live(ctx)
	if err != nil {
		return Decision{}, err
	}
	return s.engine.Decide(ctx, in, live), nil
}

// Apply 落库。返回 incident id；ambiguous 时返回空串（调用方负责记一条待人工）。
func (s *Store) Apply(ctx context.Context, in Alert, d Decision) (string, error) {
	switch d.Action {
	case ActionCreate:
		return s.create(ctx, in, d)
	case ActionMerge:
		return d.IncidentID, s.touch(ctx, in, d)
	case ActionAmbiguous:
		return "", nil
	default:
		return "", fmt.Errorf("未知决策动作 %q", d.Action)
	}
}

func (s *Store) live(ctx context.Context) ([]Incident, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, fault_class, anchor_level, dims, merge_key, scope, status,
		       opened_at, updated_at
		FROM core_incidents WHERE status = 'open'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Incident, 0, 16)
	for rows.Next() {
		var inc Incident
		var dims []byte
		if err := rows.Scan(&inc.ID, &inc.Class, &inc.AnchorLevel, &dims,
			&inc.MergeKey, &inc.Scope, &inc.Status, &inc.OpenedAt, &inc.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(dims, &inc.Dims)
		out = append(out, inc)
	}
	return out, rows.Err()
}

func (s *Store) create(ctx context.Context, in Alert, d Decision) (string, error) {
	dims, err := json.Marshal(in.Dims)
	if err != nil {
		return "", err
	}
	decision, err := json.Marshal(d)
	if err != nil {
		return "", err
	}
	level := anchorLevel(in)
	scope := in.Scope
	if scope == "" && in.Dims["cluster"] != "" {
		scope = "cluster:" + in.Dims["cluster"]
	}

	var id string
	// ON CONFLICT (merge_key) WHERE status <> 'closed'：部分唯一索引要带同样的谓词；
	// 冲突说明另一个 worker 刚建好同一个键的实例，改为并入它。
	err = s.pool.QueryRow(ctx, `
		INSERT INTO core_incidents (fault_class, anchor_level, dims, merge_key, scope, merge_decision)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (merge_key) WHERE status <> 'closed' DO UPDATE
		SET alert_count = core_incidents.alert_count + 1,
		    updated_at = now(),
		    merge_decision = EXCLUDED.merge_decision
		RETURNING id::text`,
		in.Class, level, dims, d.MergeKey, scope, decision).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("建 incident 失败: %w", err)
	}
	return id, nil
}

// touch 并入已有实例：计数 +1、更新活动时间；锚点升级时改类别与维度。
func (s *Store) touch(ctx context.Context, in Alert, d Decision) error {
	decision, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if d.AnchorUp {
		dims, err := json.Marshal(in.Dims)
		if err != nil {
			return err
		}
		scope := in.Scope
		if scope == "" && in.Dims["cluster"] != "" {
			scope = "cluster:" + in.Dims["cluster"]
		}
		_, err = s.pool.Exec(ctx, `
			UPDATE core_incidents
			SET fault_class = $2, anchor_level = $3, dims = $4, scope = $5,
			    merge_key = $6, alert_count = alert_count + 1,
			    anchor_up_count = anchor_up_count + 1,
			    updated_at = now(), merge_decision = $7
			WHERE id = $1`,
			d.IncidentID, in.Class, anchorLevel(in), dims, scope, d.MergeKey, decision)
		return err
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE core_incidents
		SET alert_count = alert_count + 1, updated_at = now(), merge_decision = $2
		WHERE id = $1`, d.IncidentID, decision)
	return err
}

// MarkResolved 把实例标为已恢复（所有告警都不再 firing 时由调用方触发）。
func (s *Store) MarkResolved(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE core_incidents SET status = 'resolved', resolved_at = now(), updated_at = now()
		WHERE id = $1 AND status = 'open'`, id)
	return err
}

// ExpireStale 把长期无活动的实例收掉 —— 共享资源没有"恢复"信号时，
// 实例会一直挂着；超过 window 的收尾，避免新告警被老实例吸走。
func (s *Store) ExpireStale(ctx context.Context, window time.Duration) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE core_incidents SET status = 'resolved', resolved_at = now(), updated_at = now()
		WHERE status = 'open' AND updated_at < now() - make_interval(secs => $1)`,
		int(window.Seconds()))
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// anchorLevel 取最强的那个维度名，作为锚点层级（写进实例便于排查）。
func anchorLevel(in Alert) string {
	if in.Scope == scopeGlobal {
		return "dep"
	}
	for _, lv := range levels {
		if in.Dims[lv] != "" {
			return lv
		}
	}
	return ""
}

// 让 pgx 的 tx 也能用（将来要在建单事务里合并时用得上）
var _ = pgx.ErrNoRows
