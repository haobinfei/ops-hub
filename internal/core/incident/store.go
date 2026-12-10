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
	"strings"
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

// WithEventWindow 注入事件型告警的时间窗（US-503，产线传 faulttree.EventWindow）。
//
// 与 WithGate / WithRepel 同形态：Store 只做转发，判据与常量都留在 Engine 那侧，
// 避免出现"Store 有一套窗口、Engine 有另一套"。
func (s *Store) WithEventWindow(d time.Duration) *Store {
	s.engine = s.engine.WithEventWindow(d)
	return s
}

func (s *Store) Engine() *Engine { return s.engine }

// Resolved 是一次归属判定的结果。
//
// 不直接返回 ticket.IncidentResolved：`incident` 包不该认识 ticket 的类型
// （转换收在 core 的 incident_wire.go，那是它存在的理由）。
type Resolved struct {
	ID      string
	Created bool
	// IsResource 表示落下来的实例是共享资源实例（父子模型里的"父"）。
	IsResource bool
	// ParentIDs / ChildIDs 见 Decision 的同名字段。
	ParentIDs []string
	ChildIDs  []string
	// AnchorUp / AnchorFrom / AnchorTo 见 Decision 的同名字段（US-103/304）。
	AnchorUp   bool
	AnchorFrom string
	AnchorTo   string
}

// Resolve 给定告警算出 incident 并落库。
//
// ambiguous 时返回零值（ID 为空）—— 平局不该硬挑，调用方按"无归属建单"处理，
// 人工在页面上消歧。
//
// 返回值带上父子关系（PRD 05 §#2）：通知层需要知道"我这次是父还是子"
// 才能执行「只发父、抑制子」。让它自己查库反推等于把判据写第二遍。
func (s *Store) Resolve(ctx context.Context, in ResolveAlert) (Resolved, error) {
	alert := Alert{Class: in.Class, Dims: in.Dims, Scope: in.Scope, Dep: in.Dep,
		Rule: in.Rule, At: in.At, Fingerprint: in.Fingerprint, Event: in.Event}
	d, err := s.Decide(ctx, alert)
	if err != nil {
		return Resolved{}, err
	}
	if d.Action == ActionAmbiguous {
		logx.Ctx(ctx).Warn("归并平局，留人工消歧", "rule", in.Rule, "class", in.Class,
			"candidates", d.Candidates, "reason", d.Reason)
		return Resolved{}, nil
	}
	id, err := s.Apply(ctx, alert, d)
	if err != nil {
		return Resolved{}, err
	}
	out := Resolved{
		ID: id, Created: d.Action == ActionCreate,
		IsResource: IsResourceKey(d.MergeKey, d.Scope),
		ParentIDs:  d.LinkParents,
		ChildIDs:   d.LinkChildren,
		AnchorUp:   d.AnchorUp, AnchorFrom: d.AnchorFrom, AnchorTo: d.AnchorTo,
	}
	if d.Action == ActionCreate {
		logx.Ctx(ctx).Info("新建故障实例", "incident", id, "class", in.Class,
			"scope", d.Scope, "merge_key", d.MergeKey, "rule", in.Rule,
			"is_resource", out.IsResource, "children", len(d.LinkChildren))
		return out, nil
	}
	logx.Ctx(ctx).Info("告警并入已有实例", "incident", id, "class", in.Class,
		"edge", d.Edge, "anchor_up", d.AnchorUp, "rule", in.Rule,
		"parents", len(d.LinkParents))
	return out, nil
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
	// Event 表示事件型告警（US-503），合并侧据此取更短的时间窗。
	Event bool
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
//
// 父子关联（PRD 05 §#2）在**同一个事务**里写：
//   - create：先 INSERT 实例，再把它认领为父（LinkChildren）或写成子（LinkParents）
//   - merge ：事务内先并入，再补关系
//
// 为什么必须同事务：分开两次写的话，"实例建好了但关系没写"会在崩溃/重启时
// 留下一个**看起来正常、实际没有父子**的实例 —— 而这种缺失在页面上是隐形的
// （它只是没有"共同根因"那一块，与"这次故障确实只有一个实例"长得一样）。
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

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var id string
	// ON CONFLICT (merge_key) WHERE status <> 'closed'：部分唯一索引要带同样的谓词；
	// 冲突说明另一个 worker 刚建好同一个键的实例，改为并入它。
	err = tx.QueryRow(ctx, `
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
	if err := s.linkIncidents(ctx, tx, id, d); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return id, nil
}

// linkIncidents 把引擎算出的父子关系落进 core_incident_links。
//
// self 是**本次落库的实例**：LinkChildren 时它是父，LinkParents 时它是子。
// 两个方向在这里合并成一次写入 —— 表的主键是 (parent_id, child_id)，
// 无论从哪个方向认出来，落库形态完全相同，没有"父方向记一份、子方向记一份"
// 的必要（那会让同一对关系有两条记录来源，去重就得靠约束）。
//
// ON CONFLICT DO NOTHING：关系是幂等的（同一条告警重放、两个 worker 同时判），
// 重复写入不该报错 —— 报错会让上层以为"归属失败"而回退到无归属建单。
func (s *Store) linkIncidents(ctx context.Context, tx pgx.Tx, self string, d Decision) error {
	if self == "" {
		return nil
	}
	// evidence 记"凭什么判成父子"，合并错了要能复盘（US-105 同款要求）。
	// 用 jsonb 而不是文本：读侧能直接取 dep / rule 字段，不必解析字符串。
	ev, err := json.Marshal(map[string]any{
		"dep":    strings.TrimPrefix(d.MergeKey, "dep:"),
		"edge":   d.Edge,
		"reason": d.Reason,
	})
	if err != nil {
		return err
	}
	// 父方向：self 是父，LinkChildren 是子
	for _, child := range d.LinkChildren {
		if child == "" || child == self {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO core_incident_links (parent_id, child_id, role, evidence)
			VALUES ($1::uuid, $2::uuid, $3, $4)
			ON CONFLICT (parent_id, child_id) DO NOTHING`,
			self, child, roleAffected, ev); err != nil {
			return fmt.Errorf("写父子关联失败: %w", err)
		}
	}
	// 子方向：LinkParents 是父，self 是子
	for _, parent := range d.LinkParents {
		if parent == "" || parent == self {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO core_incident_links (parent_id, child_id, role, evidence)
			VALUES ($1::uuid, $2::uuid, $3, $4)
			ON CONFLICT (parent_id, child_id) DO NOTHING`,
			parent, self, roleAffected, ev); err != nil {
			return fmt.Errorf("写父子关联失败: %w", err)
		}
	}
	return nil
}

// touch 并入已有实例：计数 +1、更新活动时间；锚点升级时改类别与维度。
func (s *Store) touch(ctx context.Context, in Alert, d Decision) error {
	decision, err := json.Marshal(d)
	if err != nil {
		return err
	}
	dims, err := json.Marshal(in.Dims)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if d.AnchorUp {
		scope := in.Scope
		if scope == "" && in.Dims["cluster"] != "" {
			scope = "cluster:" + in.Dims["cluster"]
		}
		if _, err := tx.Exec(ctx, `
			UPDATE core_incidents
			SET fault_class = $2, anchor_level = $3, dims = $4, scope = $5,
			    merge_key = $6, alert_count = alert_count + 1,
			    anchor_up_count = anchor_up_count + 1,
			    updated_at = now(), merge_decision = $7
			WHERE id = $1`,
			d.IncidentID, in.Class, anchorLevel(in), dims, scope, d.MergeKey, decision); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, `
			UPDATE core_incidents
			SET alert_count = alert_count + 1, updated_at = now(), merge_decision = $2
			WHERE id = $1`, d.IncidentID, decision); err != nil {
			return err
		}
	}
	// 并入的这条实例是"自己"。它可能与某个共享资源实例有父子关系
	// （LinkParents）—— 那是与"并进哪张单"独立的另一件事，必须一起落。
	if err := s.linkIncidents(ctx, tx, d.IncidentID, d); err != nil {
		return err
	}
	return tx.Commit(ctx)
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
