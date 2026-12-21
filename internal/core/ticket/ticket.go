// Package ticket 是 core 的工单域。
//
// 数据从 portal 迁入（id 沿用原 UUID），此后只由本服务读写。
// 与 portal 的关系：迁完之后各写各的，不再有数据交集。
package ticket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/core/faulttree"
)

type Ticket struct {
	ID            string `json:"id"`
	Code          string `json:"code"`
	Title         string `json:"title"`
	Description   string `json:"description"`
	Status        string `json:"status"`
	Severity      string `json:"severity"`
	Source        string `json:"source"`
	TeamName      string `json:"team_name"`
	AppID         string `json:"app_id"`
	AppService    string `json:"app_service"`
	AppTier       string `json:"app_tier"`
	CreatorEmail  string `json:"creator_email"`
	CreatorName   string `json:"creator_name"`
	AssigneeEmail string `json:"assignee_email"`
	AssigneeName  string `json:"assignee_name"`
	RootCause     string `json:"root_cause"`
	// FaultClass 由规则树按整单求值写入；空 = 未能判定（或还没到求值时间）。
	FaultClass   string `json:"fault_class"`
	FaultRunbook string `json:"fault_runbook"`
	// IncidentID 是所属故障实例（方案 B）。空 = 未归属：历史单、
	// 人工建的单、或合并层失败时按无归属落的单。
	IncidentID  string     `json:"incident_id,omitempty"`
	AssignedAt  *time.Time `json:"assigned_at,omitempty"`
	ReopenCount int        `json:"reopen_count"`
	// FlapCount / Flapping 是抖动治理的可见化（US-203）：冷却期内被压下的
	// 复发次数，以及"一小时内抖动 ≥3 次"的标记。只压制不标记等于把噪音藏起来。
	FlapCount int  `json:"flap_count"`
	Flapping  bool `json:"flapping"`
	// 关联告警统计，列表页显示「1/3 在响」。不落库，列表时批量算。
	AlertTotal  int        `json:"alert_total"`
	AlertFiring int        `json:"alert_firing"`
	Resolution  string     `json:"resolution"`
	Review      string     `json:"review"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	AckedAt     *time.Time `json:"acknowledged_at,omitempty"`
	ResolvedAt  *time.Time `json:"resolved_at,omitempty"`
	ClosedAt    *time.Time `json:"closed_at,omitempty"`
}

var ErrNotFound = errors.New("工单不存在")

type Store struct {
	pool *pgxpool.Pool
	// faultTree 分类器（可选）。nil 时不做分类，fault_class/role 留默认。
	faultTree *faulttree.Resolver
	// silences 静默匹配器（可选）。nil 表示不判断静默。
	silences *SilenceResolver
	// crossTeamEvidence 找证据宿主时按 cluster 关联而不是团队。
	// 默认关闭：infra 单不该把业务告警吞走。
	crossTeamEvidence bool
	// incidents 是归属判定（方案 B）。为 nil 时行为与改造前完全一致 ——
	// 这是刻意的：合并逻辑出问题时，把注入去掉就能回到旧路径，不必回滚代码。
	incidents IncidentResolver
	// incidentHook 在归属确定后回调（见 IncidentHook）。nil 时什么都不做。
	incidentHook IncidentHook
	// teamless 表示"告警层没有团队"：一线只有一个运维值班面，所有告警进这里，
	// 研发只在升级时被通知（见 PRD 02 §0 #9）。
	//
	// 打开后 findHost / absorbHosts 不再按 team_name 限制，改为按 cluster
	// （没有 cluster 时不限制）。**风险**：team 原本是天然的业务隔离，
	// 去掉后全靠维度 + 因果边 + 依赖证据门兜住误并，所以默认关闭。
	teamless bool
}

// IncidentHook 在 incident 归属确定后回调一次（含"新建"还是"并入"）。
//
// 用回调而不是让 ticket import notify：ticket 是数据库写路径，
// 通知是编排层的事；把两者绑在一起会让"发通知失败"有机会影响建单。
// core 注入实现，hook 里的错误只记录、不向上抛。
type IncidentHook func(ctx context.Context, ev IncidentEvent)

// IncidentEvent 是归属结果，回调方据此决定发不发、发什么通知。
type IncidentEvent struct {
	IncidentID string
	Created    bool // true = 本次新建了实例（只有这时才"叫人"）
	Class      string
	Title      string
	Severity   string
	// IsResource 表示这个实例是共享资源实例（父子模型里的"父"）。
	//
	// 它决定通知正文怎么拼受影响清单（父自己常没有工单，清单要来自子实例）。
	// 注意 ADR 0002 Q3 已取消「只发父、抑制子」——父与子各自按五类必发通知，
	// 所以这个字段**不再**用于抑制谁叫人。没有这一位的话，通知层只能自己
	// 查库反推 "这个 id 是不是父" —— 那是把同一份判据写第二遍（PRD 02 §0 #11）。
	IsResource bool
	// ParentIDs 是本次挂上的父（非空表示它是某个共享资源故障的症状）。
	// ADR 0002 Q3 起不再用它抑制本条 firing；保留用于日志留痕与展示。
	ParentIDs []string
	// ChildIDs 是本次认领的子（仅资源实例会有）。父的 firing 通知要用它
	// 拼"影响了谁"，否则共享资源实例自己没有工单，清单会是空的。
	ChildIDs []string

	// AnchorUp 表示本次并入把锚点上移了（US-103）；From/To 是升级前后的类别。
	//
	// US-304 要"锚点升级时通知新老双方"，通知里必须说清"由 X 升为 Y"。
	// 类别 id 是英文，翻中文是 core 层的事（FaultClassLabel）。
	AnchorUp   bool
	AnchorFrom string
	AnchorTo   string

	// Round 是本次故障的代际（第几轮），进通知去重键（ADR 0001 障碍 1）。
	Round int
	// Recur 表示这是「此前已恢复、现在又回来」的复发（ADR 0001 §2）。
	Recur bool
}

// IncidentResolved 是归属判定的结果。
//
// 用一个结构而不是多个返回值：父子关系要带回来给通知层用，
// 而 `(id, created, parentIDs, childIDs, isResource, err)` 这种签名
// 调用方一定会写错顺序（而且加字段就得改所有实现）。
type IncidentResolved struct {
	ID      string
	Created bool
	// IsResource / ParentIDs / ChildIDs / AnchorUp / AnchorFrom / AnchorTo
	// 见 IncidentEvent 的同名字段。
	IsResource bool
	ParentIDs  []string
	ChildIDs   []string
	AnchorUp   bool
	AnchorFrom string
	AnchorTo   string
	Round      int
	Recur      bool
}

// IncidentResolver 是 ticket 需要的归属于口，由 incident 包实现。
//
// 用接口而不是直接依赖，是为了让老路径（findHost / 孤儿单）保留可用：
// 灰度期间把 WithIncidents 去掉即可回退，不用改这里的一行。
type IncidentResolver interface {
	// Resolve 返回这条告警应该挂到哪个 incident；没有合适的会新建。
	// Created 是"是否新建"（前端要区分「新故障」与「又一条告警」）。
	Resolve(ctx context.Context, in IncidentAlert) (IncidentResolved, error)
}

// IncidentAlert 是提交给归属判定的告警信息（与 incident 包解耦的基本字段）。
type IncidentAlert struct {
	Class  string
	Dims   map[string]string
	Scope  string
	Dep    string
	Rule   string
	At     time.Time
	Team   string
	Labels map[string]string
	// Fingerprint 只用于排斥表：拆分过的单，同指纹不再并回原实例（US-105）。
	Fingerprint string
	// Event 表示这是事件型告警（点事件：重启 / OOM / CrashLoop / 探针失败），
	// 合并侧据此用更短的时间窗（US-503）。
	//
	// 判据由 Ingest 用 faulttree.IsEventRule 算出后填入 —— 引擎不认识规则名，
	// 只看这个结论；而"哪些规则算事件型"只应该有一处实现。
	Event bool
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// WithCrossTeamEvidence 打开「跨团队找证据宿主」。
//
// 打开后 findHost / absorbHosts 按 cluster 关联（不看团队）。适合
// 「infra 和业务分两个团队、但希望只保留一张上游单」的组织；
// 默认关闭，保证工单归属不跨团队。
// WithTeamlessAlerts 打开「告警层无团队」。
//
// ADLERT_TEAMLESS=true 时启用。它的收益是跨团队合并（infra 的 DB 故障
// 能吸收业务 5xx），代价是失去 team 这层隔离 —— 所以必须与依赖证据门
// 一起开，别单独开。
func (s *Store) WithTeamlessAlerts(on bool) *Store {
	s.teamless = on
	return s
}

// WithIncidents 注入归属判定（方案 B）。不注入时走旧的 findHost 路径。
// absorbScopeMode 把两个开关折算成三档作用域，供 absorbHosts 用。
// 单独抽出来是为了让 findHost 与 absorbHosts 的口径不可能漂移。
func (s *Store) absorbScopeMode() int {
	switch {
	case s.teamless:
		return 2
	case s.crossTeamEvidence:
		return 1
	default:
		return 0
	}
}

// WithIncidentHook 注入归属回调（通知在 core 侧实现）。
func (s *Store) WithIncidentHook(h IncidentHook) *Store {
	s.incidentHook = h
	return s
}

func (s *Store) WithIncidents(r IncidentResolver) *Store {
	s.incidents = r
	return s
}

func (s *Store) WithCrossTeamEvidence(on bool) *Store {
	s.crossTeamEvidence = on
	return s
}

// WithFaultTree 注入故障树分类器，让告警建单时自动填 fault_class 和 role。
func (s *Store) WithFaultTree(r *faulttree.Resolver) *Store {
	s.faultTree = r
	return s
}

// WithSilences 注入静默匹配器。命中静默的 firing 事件只记事件、不建单。
func (s *Store) WithSilences(r *SilenceResolver) *Store {
	s.silences = r
	return s
}

// columnList 是工单的标准列清单。改它必须同步改 scan() —— 有测试锁住这两处的一致。
const columnList = `id::text, code, title, description, status, severity, source, team_name, app_id, app_service, app_tier,
              creator_email, creator_name, assignee_email, assignee_name,
              root_cause, resolution, review, assigned_at, reopen_count,
              flap_count, flapping,
              created_at, updated_at,
              acknowledged_at, resolved_at, closed_at,
              fault_class, fault_runbook, COALESCE(incident_id::text, '')`

// scanArity 是 scan() 扫描的字段个数，供一致性测试比对。
const scanArity = 31

func scan(row pgx.Row) (*Ticket, error) {
	var t Ticket
	err := row.Scan(&t.ID, &t.Code, &t.Title, &t.Description, &t.Status, &t.Severity, &t.Source,
		&t.TeamName, &t.AppID, &t.AppService, &t.AppTier, &t.CreatorEmail, &t.CreatorName, &t.AssigneeEmail, &t.AssigneeName,
		&t.RootCause, &t.Resolution, &t.Review, &t.AssignedAt, &t.ReopenCount,
		&t.FlapCount, &t.Flapping,
		&t.CreatedAt, &t.UpdatedAt,
		&t.AckedAt, &t.ResolvedAt, &t.ClosedAt,
		&t.FaultClass, &t.FaultRunbook, &t.IncidentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// List 按团队过滤并分页。allowed 为空表示「什么组都不能看」。
//
// 排序带 id 做次级键：只按 created_at 排，同一秒的多条记录在翻页时
// 会重复或漏掉（Postgres 不保证等值行的稳定顺序）。
func (s *Store) List(ctx context.Context, allowed []string, status string, limit, offset int) ([]*Ticket, error) {
	if len(allowed) == 0 {
		return []*Ticket{}, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	q := `SELECT ` + columnList + ` FROM core_tickets WHERE team_name = ANY($1)`
	args := []any{allowed, limit, offset}
	if status != "" {
		args = append(args, status)
		q += fmt.Sprintf(` AND status = $%d`, len(args))
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT $2 OFFSET $3`

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*Ticket, 0, limit)
	for rows.Next() {
		t, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) Get(ctx context.Context, id string) (*Ticket, error) {
	return scan(s.pool.QueryRow(ctx, `SELECT `+columnList+` FROM core_tickets WHERE id = $1`, id))
}

// CountVisible 是分页需要的总数（同一个过滤条件）。
func (s *Store) CountVisible(ctx context.Context, allowed []string, status string) (int, error) {
	if len(allowed) == 0 {
		return 0, nil
	}
	q := `SELECT count(*) FROM core_tickets WHERE team_name = ANY($1)`
	args := []any{allowed}
	if status != "" {
		args = append(args, status)
		q += fmt.Sprintf(` AND status = $%d`, len(args))
	}
	var n int
	err := s.pool.QueryRow(ctx, q, args...).Scan(&n)
	return n, err
}

func (s *Store) Count(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM core_tickets`).Scan(&n)
	return n, err
}

// CountAssignedOpen 统计「分给我、还没关」的工单（概览页的「待我处理」）。
//
// 按 email 匹配而不是用户 uuid：core_tickets 里存的就是 email，
// 迁库时对不上的账号也不会丢信息。
func (s *Store) CountAssignedOpen(ctx context.Context, allowed []string, email string) (int, error) {
	if len(allowed) == 0 || email == "" {
		return 0, nil
	}
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM core_tickets
		WHERE team_name = ANY($1)
		  AND assignee_email = $2
		  AND status IN ('open', 'in_progress')`, allowed, email).Scan(&n)
	return n, err
}
