package incident

// 仓储层：把决策引擎与 core_incidents 表接起来。
//
// 分两步是刻意的：
//   - Decide 只读（查活实例 + 算决策），可以在事务外跑，也可以只用于回放
//   - Apply  才写库，且只有 create / merge 两种动作
//
// 并发：merge_key 上**没有**唯一索引了（0060 删除，ADR 0002 Q5）。同键建组靠
// 事务内 advisory lock（按 merge_key 哈希取锁）+ 锁内重查保证不双写 —— 不能靠
// 先查后插，那是竞态；也不能靠 ON CONFLICT upsert，那个写法会把"resolved 占键时
// 的新告警"静默吞成 alert_count+1、状态却仍是 resolved。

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

// WithEventWindow 注入事件型告警的时间窗（US-503，产线传 alertkind.EventWindow）。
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
	// Round 是这次故障的代际（第几轮）。复发新建一组时 +1，
	// 进通知去重键（ADR 0001 障碍 1 / ADR 0002 Q3）。
	Round int
	// Recur 表示这个组是「此前已恢复、现在又回来」的复发，而不是全新的第一次。
	Recur bool
}

// Resolve 给定告警算出 incident 并落库。
//
// 平局时不再返回空值：引擎已改为新建一组（ADR 0002 Q2）。只有库出错才返回零值。
//
// 返回值带上父子关系与代际号：通知层据此决定发哪一类通知（ADR 0002 Q3：
// 父子各自通知，不再有抑制分支）。让它自己查库反推等于把判据写第二遍。
func (s *Store) Resolve(ctx context.Context, in ResolveAlert) (Resolved, error) {
	alert := Alert{RuleID: in.RuleID, Dims: in.Dims, Scope: in.Scope, Dep: in.Dep,
		Rule: in.Rule, At: in.At, Fingerprint: in.Fingerprint, Event: in.Event}
	d, err := s.Decide(ctx, alert)
	if err != nil {
		return Resolved{}, err
	}
	if d.Action == ActionAmbiguous {
		// 兜底：引擎现已不再产出 ambiguous（平局改为新建一组，ADR 0002 Q2）。
		// 万一有别的实现产出了它，也按"新建一组"处理，绝不静默丢单。
		logx.Ctx(ctx).Warn("归并平局，按新建一组处理", "rule", in.Rule, "rule_id", in.RuleID,
			"candidates", d.Candidates, "reason", d.Reason)
		d.Action = ActionCreate
	}
	id, round, recur, err := s.ApplyWithMeta(ctx, alert, d)
	if err != nil {
		return Resolved{}, err
	}
	out := Resolved{
		ID: id, Created: d.Action == ActionCreate,
		IsResource: IsResourceKey(d.MergeKey, d.Scope),
		ParentIDs:  d.LinkParents,
		ChildIDs:   d.LinkChildren,
		AnchorUp:   d.AnchorUp, AnchorFrom: d.AnchorFrom, AnchorTo: d.AnchorTo,
		Round: round, Recur: recur,
	}
	if d.Action == ActionCreate {
		logx.Ctx(ctx).Info("新建故障实例", "incident", id, "rule_id", in.RuleID,
			"scope", d.Scope, "merge_key", d.MergeKey, "rule", in.Rule,
			"is_resource", out.IsResource, "children", len(d.LinkChildren))
		return out, nil
	}
	logx.Ctx(ctx).Info("告警并入已有实例", "incident", id, "rule_id", in.RuleID,
		"edge", d.Edge, "anchor_up", d.AnchorUp, "rule", in.Rule,
		"parents", len(d.LinkParents))
	return out, nil
}

// ResolveAlert 是 ticket 包传进来的告警信息（避免两个包互相 import）。
type ResolveAlert struct {
	RuleID string
	Dims   map[string]string
	Scope  string
	Dep    string
	Rule   string
	At     time.Time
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
	id, _, _, err := s.ApplyWithMeta(ctx, in, d)
	return id, err
}

// ApplyWithMeta 同 Apply，额外返回本轮的代际号与是否复发（ADR 0002 Q3）。
//
// 代际号来自 core_incidents.round；复发判定 = 同一 merge_key 在时间窗内
// 存在过 status='resolved' 的旧组（「已恢复又回来」），此时新组的 round = 旧组 max(round)+1。
// 它进通知去重键，解决「同一实例第二次 firing 被永久丢弃」（ADR 0001 障碍 1）。
func (s *Store) ApplyWithMeta(ctx context.Context, in Alert, d Decision) (string, int, bool, error) {
	switch d.Action {
	case ActionCreate:
		return s.create(ctx, in, d)
	case ActionMerge:
		return d.IncidentID, s.roundOf(ctx, d.IncidentID), false, s.touch(ctx, in, d)
	case ActionAmbiguous:
		return "", 0, false, nil
	default:
		return "", 0, false, fmt.Errorf("未知决策动作 %q", d.Action)
	}
}

// roundOf 读实例当前代际号；读不到（库不可用/单测）回退 1。
func (s *Store) roundOf(ctx context.Context, id string) int {
	if s.pool == nil || id == "" {
		return 1
	}
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT round FROM core_incidents WHERE id = $1::uuid`, id).Scan(&n); err != nil || n <= 0 {
		return 1
	}
	return n
}

func (s *Store) live(ctx context.Context) ([]Incident, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, anchor_rule_id, anchor_level, dims, merge_key, scope, status,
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
		if err := rows.Scan(&inc.ID, &inc.RuleID, &inc.AnchorLevel, &dims,
			&inc.MergeKey, &inc.Scope, &inc.Status, &inc.OpenedAt, &inc.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(dims, &inc.Dims)
		out = append(out, inc)
	}
	return out, rows.Err()
}

// create 新建一组实例。
//
// ADR 0002 Q5：去掉了 core_incidents_live_key 唯一索引与 ON CONFLICT 的 upsert 语义
// （那个 upsert 只 alert_count+1、不改 status，于是"resolved 占着键"时重开实际没发生）。
// 并发安全改为：同一 merge_key 的建组在事务内取 advisory lock，再在锁内**重查一次**
// —— 另一个 worker 刚建好同一个键的实例就并入它（走 touch），不再静默 upsert。
//
// 同时算「复发」：同键在时间窗内存在过 status='resolved' 的旧组 → 这是复发，
// 新组 round = 旧组 max(round)+1、recur_count=1（进通知去重键，跨轮必发）。
func (s *Store) create(ctx context.Context, in Alert, d Decision) (string, int, bool, error) {
	dims, err := json.Marshal(in.Dims)
	if err != nil {
		return "", 0, false, err
	}
	decision, err := json.Marshal(d)
	if err != nil {
		return "", 0, false, err
	}
	level := anchorLevel(in)
	scope := in.Scope
	if scope == "" && in.Dims["cluster"] != "" {
		scope = "cluster:" + in.Dims["cluster"]
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", 0, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 同键串行化：merge_key 的哈希做 advisory lock（xact 级，事务结束自动释放）。
	// 没有唯一索引兜底后，这里是唯一能防两个 worker 同时建同键双写的地方。
	if d.MergeKey != "" {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "incident:"+d.MergeKey); err != nil {
			return "", 0, false, fmt.Errorf("取 merge_key 锁失败: %w", err)
		}
	}

	// 锁内重查：另一个 worker 可能刚建好同一个键的活实例 → 并入它，不再 upsert。
	if d.MergeKey != "" {
		var liveID string
		err := tx.QueryRow(ctx, `
			SELECT id::text FROM core_incidents
			WHERE merge_key = $1 AND status = 'open'
			ORDER BY updated_at DESC LIMIT 1`, d.MergeKey).Scan(&liveID)
		if err == nil && liveID != "" {
			if err := s.linkIncidents(ctx, tx, liveID, d); err != nil {
				return "", 0, false, err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE core_incidents
				SET alert_count = alert_count + 1, updated_at = now(), merge_decision = $2
				WHERE id = $1::uuid`, liveID, decision); err != nil {
				return "", 0, false, err
			}
			var round int
			_ = tx.QueryRow(ctx, `SELECT round FROM core_incidents WHERE id = $1::uuid`, liveID).Scan(&round)
			if round <= 0 {
				round = 1
			}
			if err := tx.Commit(ctx); err != nil {
				return "", 0, false, err
			}
			logx.Ctx(ctx).Info("并发建组撞同键，已并入既有实例", "incident", liveID, "merge_key", d.MergeKey)
			return liveID, round, false, nil
		}
	}

	// 复发判定：同键在时间窗内有过 resolved 的旧组（"已恢复又回来"）。
	round, recur := 1, false
	if d.MergeKey != "" {
		var prevRound int
		var prevID string
		err := tx.QueryRow(ctx, `
			SELECT id::text, round FROM core_incidents
			WHERE merge_key = $1 AND status = 'resolved'
			  AND updated_at >= now() - make_interval(secs => $2)
			ORDER BY round DESC LIMIT 1`, d.MergeKey, int(s.engine.windowFor(in).Seconds())).Scan(&prevID, &prevRound)
		if err == nil && prevRound > 0 {
			round = prevRound + 1
			recur = true
		}
	}
	recurCount := 0
	if recur {
		recurCount = 1
	}

	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO core_incidents (anchor_rule_id, anchor_level, dims, merge_key, scope, merge_decision, round, recur_count)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id::text`,
		in.RuleID, level, dims, d.MergeKey, scope, decision, round, recurCount).Scan(&id)
	if err != nil {
		return "", 0, false, fmt.Errorf("建 incident 失败: %w", err)
	}
	if err := s.linkIncidents(ctx, tx, id, d); err != nil {
		return "", 0, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", 0, false, err
	}
	return id, round, recur, nil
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
			SET anchor_rule_id = $2, anchor_level = $3, dims = $4, scope = $5,
			    merge_key = $6, alert_count = alert_count + 1,
			    anchor_up_count = anchor_up_count + 1,
			    updated_at = now(), merge_decision = $7
			WHERE id = $1`,
			d.IncidentID, in.RuleID, anchorLevel(in), dims, scope, d.MergeKey, decision); err != nil {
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
