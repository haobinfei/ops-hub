// Package rca 是工单的根因分析：把平台已经掌握的事实拼成一次提问，
// 交给 Holmes（带工具集的模型服务）去查指标、日志、链路，产出候选根因。
//
// 与 portal 的分工保持一致，因为长任务和 API 进程不该共命运：
//
//	core  只做短动作：手动触发（插一行 pending）、读结果、采纳
//	rcad  常驻 worker：自动入队、反推症状起点、调模型、写结果
//
// 两个进程通过 PG 通信，不引入消息队列。rcad 挂了只会让调查堆在 pending，
// 建单和工单接口不受影响；代价是「pending 堆积」需要监控（见 README）。
//
// 分析失败绝不回滚工单：模型是增强项，不是入口的依赖。
package rca

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/alertengine"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

var (
	// ErrDisabled 未配置模型服务（HOLMES_URL 为空）。
	ErrDisabled = errors.New("未配置根因分析服务")
	// ErrBusy 同一张单已有调查在跑。手动触发靠它防连点。
	ErrBusy = errors.New("该工单已有调查在进行")
	// ErrNotFound 调查记录不存在。
	ErrNotFound = errors.New("调查记录不存在")
	// ErrNoConclusion 还没出结论（pending/running/failed）却被要求采纳。
	ErrNoConclusion = errors.New("该调查没有可用结论")
	// ErrAccepted 这条候选根因已经被采纳过。
	ErrAccepted = errors.New("该候选根因已被采纳")
	// ErrScopeMismatch 调查的作用域与入口不匹配（工单入口 ↔ 实例入口）。
	//
	// 典型场景：拿工单入口（Accept）去采纳一条**实例级**调查 —— 那会把
	// 「覆盖整组」的结论只写到一张单上，其余成员工单还是空根因，而页面
	// 上看不出区别。反向同理。
	// 与 ErrNotFound 分开：这是「用法不对」不是「记录不存在」。
	ErrScopeMismatch = errors.New("调查的作用域与入口不匹配")
	// ErrVerifyUnsupported 当前引擎（Holmes）没有自愈验收能力。
	// 与「服务调用失败」分开：这是配置事实，重试多少次都一样。
	ErrVerifyUnsupported = errors.New("当前引擎不支持自愈验收")
	// ErrVerifyNoActions 没有任何已批准的动作却要求验收。
	// 这不是「没问题」，是上游状态不一致（approved_actions 空），
	// 放给模型只会得到一个凭空编出来的结论。
	ErrVerifyNoActions = errors.New("没有已执行的动作，无法验收")
	// ErrRemediationNotFound 该调查没有可审批/可执行的自愈提案。
	ErrRemediationNotFound = errors.New("该调查没有自愈提案")
	// ErrRemediationState 生命周期状态不允许这个操作（重复批准、已拒绝后再批等）。
	ErrRemediationState = errors.New("自愈提案当前状态不允许该操作")
)

// 执行引擎标识。Engine 决定 run() 调 Holmes 还是独立的多 Agent 服务。
const (
	// EngineHolmes 调 Holmes /api/chat（默认，保持现有行为）。
	EngineHolmes = "holmes"
	// EngineMultiAgent 调 ops-rca-agent（白泽/烛阴/谛听/后土/獬豸/神农/司命）。
	EngineMultiAgent = "multi_agent"
)

// 自愈生命周期状态。与 0059 迁移的 CHECK 约束逐字对应 ——
// 这里多一个、那里少一个，写库时会直接报约束冲突，而不是静静漂移。
//
// 状态机的形状（谁写、谁读）：
//
//	proposed  → 神农出了方，rcad 落状态；cored 的审批接口是唯一出口
//	approved  → cored 批准后先写、再派作业；派失败转 failed
//	executing → rcad 的 sweep 在等作业终态（每 5 秒看一次）
//	verifying → 作业已终态，正在等司命（它自己会 sleep wait_seconds）
//	succeeded / rolled_back / escalated / failed / rejected → 终态，sweep 不再碰
//
// 终态一律带 remediation_finished_at：sweep 与页面都靠它区分
// 「卡住了」和「结束了」—— 没有它的话，失败态和运行态在页面上长得一样。
const (
	RemediationProposed   = "proposed"
	RemediationApproved   = "approved"
	RemediationExecuting  = "executing"
	RemediationVerifying  = "verifying"
	RemediationSucceeded  = "succeeded"
	RemediationRolledBack = "rolled_back"
	RemediationEscalated  = "escalated"
	RemediationFailed     = "failed"
	RemediationRejected   = "rejected"
)

// RemediationSettled 该状态是不是终态（终态不再需要 sweep 推进）。
//
// 单独一个函数而不是散落各处比字符串：判断口径只能有一处，
// 否则「加了个新状态但 sweep 忘了把它算作终态」会让那些行每 5 秒被扫一遍、
// 永远查不到作业，最后被超时兜底转 failed —— 一个已经在等人工处理的单
// 被系统改写成「执行失败」。
func RemediationSettled(status string) bool {
	switch status {
	case RemediationSucceeded, RemediationRolledBack, RemediationEscalated,
		RemediationFailed, RemediationRejected:
		return true
	}
	return false
}

// RemediationActive 该状态是「正在走流程」的中间态（sweep 要管的就是这些）。
func RemediationActive(status string) bool {
	switch status {
	case RemediationApproved, RemediationExecuting, RemediationVerifying:
		return true
	}
	return false
}

const defaultTimeout = 180 * time.Second

// cst 给模型看的时间统一转东八区。容器虽设了 TZ，但显式转换能避免
// 时区配置变化时模型把 22:30 读成 14:30——这类错误在结论里看不出来，危害很大。
var cst = time.FixedZone("CST", 8*3600)

// RuleSource 是 RCA 对规则中心的只读依赖（避免包间循环）。
type RuleSource interface {
	Rules(ctx context.Context) []alertengine.Rule
	UpstreamRules(ctx context.Context, ruleID string) []string
}

// Config 模型服务与外部数据源的连接参数。空值一律表示「该能力关闭」，
// 降级而不是报错：某个数据源没配，调查仍然能跑，只是证据少一块。
type Config struct {
	URL         string        // 分析服务地址；空=关闭（Holmes 或多 Agent 服务共用这一处）
	Model       string        // modelList 里的别名，如 deepseek
	Timeout     time.Duration // 单次调查上限
	MinSeverity string        // 自动触发的最低级别（S1/S2/S3）
	// Engine 选择执行引擎：EngineHolmes（默认）或 EngineMultiAgent。
	// 空 = EngineHolmes，保证老部署升级后行为不变（Holmes 仍是可回退的兜底）。
	Engine string
	// AgentToken 调多 Agent 服务时的共享密钥（Header: X-Agent-Token）。
	// 仅 Engine=multi_agent 时使用；空 = 不校验（服务端也留空才行）。
	AgentToken string
	// ShadowEngine 影子引擎：与正式引擎并行跑一遍、只落 rca_shadow_finding
	// 供对照验证，不影响正式结论/采纳/自愈/通知。
	// 取 EngineHolmes 或 EngineMultiAgent；空/其他值 = 不跑影子。
	// 与正式引擎相同的组合会被 New 清掉（自己跟自己比没有意义）。
	ShadowEngine string
	// ShadowURL 影子引擎服务地址（holmes / rca-agent 各自地址）。空 = 不跑影子。
	ShadowURL string
	// ShadowModel 影子引擎的模型（Holmes 裸别名 / 多 Agent 的 litellm 全名）。
	ShadowModel string
	// ShadowToken 调影子引擎的共享密钥（仅多 Agent 影子使用）。
	ShadowToken string
	// MetricsURL VictoriaMetrics 的 query 端点前缀（含 /select/N/prometheus）。
	// 空 = 不做服务拓扑、preflight、症状起点反推。
	MetricsURL string
	// LokiURL Loki 根地址。空 = 不做熔断日志探测。
	LokiURL string
	// Rules 规则中心只读来源（DB 生效版本）。
	// 症状反推需要规则的 expr 与 for；nil = 只按触发时间判断，不反推。
	Rules RuleSource
	// Delay 自动调查的排队延迟：等同一团队的级联告警并进来再跑。
	// 0 = 立即执行。手动触发永远立即，不受影响。
	Delay time.Duration
	// RerunDebounce / RerunWindow / RerunMaxPerWindow 是重跑配额（US-405，
	// 见 rerun.go 的 DefaultBudget）。0 = 用默认值（90s / 30min / 2 次）。
	// 允许配置是因为合适值取决于告警密度与模型预算，写死会两头不讨好。
	RerunDebounce     time.Duration
	RerunWindow       time.Duration
	RerunMaxPerWindow int
}

// Finding 一次调查的结果快照。
type Finding struct {
	ID       string `json:"id"`
	TicketID string `json:"ticket_id"`
	// IncidentID 非空 = 这条调查覆盖整个故障实例（ADR 0002 Q6）：一次分析
	// 覆盖该实例下全部成员工单的告警，不按工单重复跑。TicketID 此时只是
	// 宿主单（该实例下最早那张未关闭的单），不是覆盖面。
	IncidentID string `json:"incident_id,omitempty"`
	Trigger    string `json:"trigger"` // auto | manual
	Status     string `json:"status"`  // pending | running | done | failed
	// Model 实际使用的模型别名（Holmes 的 modelList 别名 / 多 Agent 的 DEFAULT_MODEL）。
	Model string `json:"model"`
	// Engine 本次调查实际使用的执行引擎：holmes | multi_agent。
	//
	// 必须落库逐条记录而不是只存全局配置：同一张单可能先用了 Holmes、后来切到
	// 多 Agent，复盘时「这条结论是谁给的」只能看记录本身。
	Engine   string `json:"engine"`
	Analysis string `json:"analysis"`
	// Brief 摘要（结论 + 各条候选），由 Summary() 生成。
	// 单独一个字段是因为方法不会被 encoding/json 序列化，
	// 让前端自己正则抠「**结论**」既脆弱又重复。
	Brief       string           `json:"summary"`
	Evidence    []map[string]any `json:"evidence"`
	Error       string           `json:"error"`
	DurationMs  int              `json:"duration_ms"`
	RequestedBy string           `json:"requested_by"`
	StartedAt   time.Time        `json:"started_at"`
	FinishedAt  *time.Time       `json:"finished_at,omitempty"`
	AcceptedBy  string           `json:"accepted_by"`
	AcceptedAt  *time.Time       `json:"accepted_at,omitempty"`
	// AlertSnapshot 调查开始那一刻看到的告警集合。
	// 让「这条结论是基于哪几条告警得出的」可追溯，也方便对比重跑前后
	// 证据多了哪些。
	AlertSnapshot []map[string]any `json:"alert_snapshot"`
	// Verdict 模型对「这是不是真故障」的判断：
	// real_incident / threshold / data_missing。
	//
	// 空串表示老数据或模型没给——**不能当 real_incident 用**，两者语义相反：
	// 前者含义不明，后者是「确认要处理」。
	Verdict string `json:"verdict"`
	// Stale：调查跑起来之后证据又变了，跑完会补一次（场景 C）。
	// 页面要显示出来 —— 否则用户看到「又跑了一遍」，不知道是被什么触发的。
	Stale bool `json:"stale"`
	// RerunReason 本次重跑的触发原因（merge / anchor_up / stale / manual）。
	RerunReason string `json:"rerun_reason"`
	// RerunOf 上一次调查的 id。非空表示这是一次重跑，可用于「上次 N 条 /
	// 这次 M 条」的证据对比（US-406）。
	RerunOf string `json:"rerun_of"`
	// NeedsReview：已采纳的结论遇上锚点升级，结论可能过时，等人工复核。
	// 它是**不自动覆盖**这条约束在界面上的落点 —— 必须显眼。
	NeedsReview bool `json:"needs_review"`
	// ReviewSkipReason 系统评估过这次锚点升级、判定**无需**复核的理由
	// （资源/容量类结论，US-404 / 决策 #21）。空 = 没做过这个判断。
	//
	// 必须暴露到前端：豁免是系统主动做的一个判断，页面要说清「这条结论
	// 系统看过，判的是资源/容量类，所以没标待复核」—— 只显示「什么都没发生」
	// 的话，值班人分不清是判过还是漏了。它与 NeedsReview 互斥。
	ReviewSkipReason string `json:"review_skip_reason"`
	// Remediation 神农（shennong）产出的自愈提案快照（JSONB）。
	//
	// nil 有两种含义，页面上必须区分：本次以 Holmes 为引擎（无自愈能力），
	// 或裁决为非真实故障。前端要显示的是「有没有提案」，不是「字段在不在」。
	Remediation *RemediationPlan `json:"remediation,omitempty"`
	// ---------------------------------------------------------------- 自愈生命周期
	//
	// 下面这一段与 Remediation 严格分开：上面是**当时怎么说**（神农的原始提案，
	// 写入后永不改动），这里是**后来做了什么**（谁的批、派了哪些作业、验收如何）。
	// 混在一起的话，「神农原本建议回滚、人只批了第一步」这个复盘时最该看到的事实
	// 会被后来的处置覆盖掉。
	//
	// RemediationStatus 见 RemediationProposed 等常量；空 = 无提案或老数据。
	RemediationStatus string `json:"remediation_status,omitempty"`
	// RemediationApprovedActions 人**实际批准并下发**的动作子集。
	// 司命验收时必须拿它而不是拿提案原文 —— 提案里没批的步骤根本没执行过，
	// 让它进 executed_actions 等于对模型撒谎。
	RemediationApprovedActions []RemediationAction `json:"remediation_approved_actions,omitempty"`
	RemediationApprovedBy      string              `json:"remediation_approved_by,omitempty"`
	RemediationApprovedAt      *time.Time          `json:"remediation_approved_at,omitempty"`
	// RemediationJobIDs 这次自愈派出的核心作业 run id，供追溯与 sweep 判终态。
	RemediationJobIDs []string `json:"remediation_job_ids,omitempty"`
	// RemediationVerify 司命的验收回执。succeeded / rolled_back / escalated
	// 三种终态下非空。
	RemediationVerify *VerifyResponse `json:"remediation_verify,omitempty"`
	RemediationError  string          `json:"remediation_error,omitempty"`
	// RemediationFinishedAt 生命周期走到终态的时刻。
	RemediationFinishedAt *time.Time `json:"remediation_finished_at,omitempty"`
	// RemediationNotifiedAt 终态是否已通知过人（cored 的 sweep 写）。
	// 页面用它区分「刚结束、还没通知」与「通知过了」。
	RemediationNotifiedAt *time.Time `json:"remediation_notified_at,omitempty"`
	// AlertCount 本次调查冻结的告警条数（alert_snapshot 的长度）。
	// 单独给一个数是为了让列表页不必解析整个快照就能显示「基于 N 条告警」。
	AlertCount int `json:"alert_count"`
	// NewRules 相比上一次调查**新增**的告警规则名（US-406 的「上次 N 条 /
	// 这次 M 条」里，真正有价值的是「多了什么」而不是两个数字）。
	//
	// 在服务端算：前端要拿它得遍历两个快照做集合差，纯前端做会让
	// 「第一次调查」和「重跑」两条路径的逻辑分叉，容易只在其中一条上出错。
	NewRules []string `json:"new_rules,omitempty"`
	// Shadow 影子引擎对同一次调查的并行结论（只读对照，不参与采纳/自愈/通知）。
	// nil = 没配影子引擎，或影子还没跑出/没写入。正式结论永远只看上面的字段。
	Shadow *ShadowFinding `json:"shadow,omitempty"`
}

// computeNewRules 对比两次调查的告警快照，返回本次新增的规则名。
//
// 用规则名而不是 fingerprint 做键：快照里只存了 rule/target/severity
// （见 alertSnapshotRows），而且运维关心的是「多了一种告警」而非
// 「多了哪一条实例」。同规则多条时去重。
//
// 首次调查（prev 为空）：返回 nil —— 不是"新增了全部"，那会把
// 首次调查显示成一屏红色。
func computeNewRules(prev, cur []map[string]any) []string {
	if len(prev) == 0 || len(cur) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(prev))
	for _, a := range prev {
		if r, _ := a["rule"].(string); r != "" {
			seen[r] = true
		}
	}
	var out []string
	added := make(map[string]bool)
	for _, a := range cur {
		r, _ := a["rule"].(string)
		if r == "" || seen[r] || added[r] {
			continue
		}
		added[r] = true
		out = append(out, r)
	}
	return out
}

// Accepted 是否已被采纳为结论。
func (f Finding) Accepted() bool { return f.AcceptedAt != nil }

// Summary 页面默认展示的精简结论：结论 + 各条候选根因，不含证据与验证方法。
func (f Finding) Summary() string { return condenseAnalysis(f.Analysis, summaryChars) }

// askSnapshotChars 事实包落库的字数上限。
//
// 12000 是个实测值：本地拼出来的完整 ask 通常在 3~8 千字，含手册与拓扑的
// 复杂单能到 2 万字左右。司命判断「原来坏的是什么」只需要开头那段
// （工单标题/级别/告警/症状起点），截到 12k 覆盖得到，也不至于让
// rca_finding 变成一个存长文本的表。
const askSnapshotChars = 12000

// summaryChars 摘要区的字数上限（自由文本降级时用；结构化输出通常远低于它）。
const summaryChars = 600

// EvidenceRow 证据链里的一条，供页面展示。
//
// 只取「查了什么」（工具、查询语句、成败），不带返回原文——返回内容动辄
// 几十 KB，塞进页面既撑爆渲染也看不清重点。
type EvidenceRow struct {
	Toolset string  `json:"toolset"`
	Tool    string  `json:"tool"`
	Desc    string  `json:"desc"`
	Query   string  `json:"query"`
	Status  string  `json:"status"`
	Elapsed float64 `json:"elapsed"`
}

// Failed 该次工具调用是否失败。失败的调用值得在页面上标出来——
// 模型用错函数（如对 gauge 用 increase）会在这里留下痕迹。
func (r EvidenceRow) Failed() bool { return r.Status != "" && r.Status != "success" }

// EvidenceRows 把 evidence 摊平成可展示的行。
func (f Finding) EvidenceRows() []EvidenceRow {
	rows := make([]EvidenceRow, 0, len(f.Evidence))
	for _, e := range f.Evidence {
		var r EvidenceRow
		r.Toolset, _ = e["toolset_name"].(string)
		r.Tool, _ = e["tool_name"].(string)
		r.Desc, _ = e["description"].(string)
		if r.Desc == "" {
			r.Desc = r.Tool
		}
		if res, ok := e["result"].(map[string]any); ok {
			r.Status, _ = res["status"].(string)
			r.Elapsed, _ = res["elapsed_seconds"].(float64)
			if params, ok := res["params"].(map[string]any); ok {
				for _, k := range []string{"query", "q", "promql", "command"} {
					if v, ok := params[k].(string); ok && strings.TrimSpace(v) != "" {
						r.Query = v
						break
					}
				}
			}
		}
		rows = append(rows, r)
	}
	return rows
}

// TriggerLabel 触发方式的中文标签。
func (f Finding) TriggerLabel() string {
	if f.Trigger == "manual" {
		return "手动触发"
	}
	return "自动触发"
}

// DurationStr 耗时展示。running 时返回「—」。
func (f Finding) DurationStr() string {
	if f.DurationMs <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.1fs", float64(f.DurationMs)/1000)
}

// Service 根因分析服务。未配置 URL 时 Enabled() 为 false，所有入口都是空操作。
type Service struct {
	db       *pgxpool.Pool
	tickets  *ticket.Store
	cfg      Config
	client   *http.Client
	rulesSrc RuleSource
	// preparing 防止症状反推的 goroutine 堆积（一轮没跑完不叠加下一轮）。
	preparing int32
	// runnerID 本 rcad 实例的租约身份（领取调查 / 心跳 / 条件写回都用它）。
	runnerID string
	// wg 跟踪在跑调查 goroutine，优雅退出时等它们收尾。
	wg sync.WaitGroup
	// rtMu/rtCache/rtAt 缓存 rca_runtime_config（30s），避免每 tick 查库。
	rtMu    sync.Mutex
	rtCache RuntimeConfig
	rtAt    time.Time
}

// New 装配。URL 为空表示关闭（功能整体降级为无，不影响工单主流程）。
func New(db *pgxpool.Pool, ts *ticket.Store, cfg Config) *Service {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.MinSeverity == "" {
		cfg.MinSeverity = "S2"
	}
	// 引擎默认为 Holmes：老部署没配 RCA_ENGINE 时行为与升级前完全一致。
	if cfg.Engine != EngineMultiAgent {
		cfg.Engine = EngineHolmes
	}
	// 「deepseek」是 Holmes 的 modelList 别名，不是 litellm 的模型名。
	// 只有 Holmes 才补这个默认值；multi_agent 留空走 rca-agent 的 DEFAULT_MODEL，
	// 否则切主引擎后 rcad 会把裸别名 deepseek 传给 litellm → BadRequestError
	// "GetLLMProvider Exception - list index out of range"（2026-12-22 实测）。
	if cfg.Engine == EngineHolmes && cfg.Model == "" {
		cfg.Model = "deepseek"
	}
	// 影子引擎：只接受 holmes / multi_agent 两种，且不能和正式引擎相同
	// （自己跟自己比毫无意义，白白多花一倍模型额度）；地址没配也视为关闭。
	if (cfg.ShadowEngine != EngineHolmes && cfg.ShadowEngine != EngineMultiAgent) ||
		cfg.ShadowURL == "" || cfg.ShadowEngine == cfg.Engine {
		cfg.ShadowEngine = ""
	}
	return &Service{
		db:       db,
		tickets:  ts,
		cfg:      cfg,
		client:   &http.Client{Timeout: cfg.Timeout},
		rulesSrc: cfg.Rules,
		runnerID: newRunnerID(),
	}
}

// Enabled 是否已配置可用。
func (s *Service) Enabled() bool { return s != nil && s.cfg.URL != "" }

var severityRank = map[string]int{"S1": 1, "S2": 2, "S3": 3, "S4": 4}

// SeverityEligible 该级别是否达到自动调查门槛。
func (s *Service) SeverityEligible(sev string) bool {
	min, ok := severityRank[strings.ToUpper(strings.TrimSpace(s.cfg.MinSeverity))]
	if !ok {
		min = 2
	}
	got, ok := severityRank[strings.ToUpper(strings.TrimSpace(sev))]
	if !ok {
		return false
	}
	return got <= min
}

// eligibleSeverities 自动入队时接受的级别集合（与 SeverityEligible 同源）。
func (s *Service) eligibleSeverities() []string {
	min, ok := severityRank[strings.ToUpper(strings.TrimSpace(s.cfg.MinSeverity))]
	if !ok {
		min = 2
	}
	out := make([]string, 0, 3)
	for _, sev := range []string{"S1", "S2", "S3", "S4"} {
		if severityRank[sev] <= min {
			out = append(out, sev)
		}
	}
	return out
}

const findingCols = `id::text, ticket_id::text, incident_id::text, trigger, status, model, analysis, evidence, error,
                     duration_ms, requested_by, started_at, finished_at, accepted_by, accepted_at,
                     alert_snapshot, verdict, stale, rerun_reason, rerun_of::text, needs_review,
                     review_skip_reason, remediation, engine, jsonb_array_length(alert_snapshot),
                     remediation_status, remediation_approved_actions, remediation_approved_by,
                     remediation_approved_at, remediation_job_ids, remediation_verify,
                     remediation_error, remediation_finished_at, remediation_notified_at`

func scanFinding(row pgx.Row) (*Finding, error) {
	var f Finding
	var evidence, snapshot, remediation, approvedActions, jobIDs, verify []byte
	var rerunOf, incidentID *string
	err := row.Scan(&f.ID, &f.TicketID, &incidentID, &f.Trigger, &f.Status, &f.Model, &f.Analysis,
		&evidence, &f.Error, &f.DurationMs, &f.RequestedBy, &f.StartedAt, &f.FinishedAt,
		&f.AcceptedBy, &f.AcceptedAt, &snapshot, &f.Verdict,
		&f.Stale, &f.RerunReason, &rerunOf, &f.NeedsReview, &f.ReviewSkipReason,
		&remediation, &f.Engine, &f.AlertCount,
		&f.RemediationStatus, &approvedActions, &f.RemediationApprovedBy,
		&f.RemediationApprovedAt, &jobIDs, &verify,
		&f.RemediationError, &f.RemediationFinishedAt, &f.RemediationNotifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if rerunOf != nil {
		f.RerunOf = *rerunOf
	}
	if incidentID != nil {
		f.IncidentID = *incidentID
	}
	_ = json.Unmarshal(evidence, &f.Evidence)
	_ = json.Unmarshal(snapshot, &f.AlertSnapshot)
	// 自愈提案：NULL / 空 JSON 都表示「没有提案」。解析失败不该让整条查询失败——
	// 那会把一条已完成的调查显示成「查询失败」。
	if len(remediation) > 0 && string(remediation) != "null" {
		var plan RemediationPlan
		if e := json.Unmarshal(remediation, &plan); e == nil {
			f.Remediation = &plan
		}
	}
	// 已批准的动作子集：同样的容错口径（解析失败只是这一段缺失，
	// 不能让整条调查读不出来）
	if len(approvedActions) > 0 && string(approvedActions) != "null" {
		_ = json.Unmarshal(approvedActions, &f.RemediationApprovedActions)
	}
	// 作业 id：NULL 与 [] 都表示「没派作业」。扫进 []byte 后置 nil 数组
	// 是为了让前端拿到 [] 而不是 null（少一处 null 判断）。
	if len(jobIDs) > 0 && string(jobIDs) != "null" {
		_ = json.Unmarshal(jobIDs, &f.RemediationJobIDs)
	}
	if f.RemediationJobIDs == nil {
		f.RemediationJobIDs = []string{}
	}
	if len(verify) > 0 && string(verify) != "null" {
		var v VerifyResponse
		if e := json.Unmarshal(verify, &v); e == nil {
			f.RemediationVerify = &v
		}
	}
	if f.Evidence == nil {
		f.Evidence = []map[string]any{}
	}
	if f.AlertSnapshot == nil {
		f.AlertSnapshot = []map[string]any{}
	}
	return &f, nil
}

// List 一张单的全部调查记录，最新的在前。
//
// 顺带算两件列表页需要、但只看单条记录算不出来的事：
//   - NewRules：相比**上一次**调查新增了哪些规则（依赖上一条的记录，见下）
//   - Brief：精简结论
//
// 为什么在这里算而不是让前端做：前端拿到的是一个数组，它可以自己两两比较。
// 但那意味着同样的逻辑要在前端再写一遍（还容易写成「和最新比」而不是
// 「和上一次比」）。服务端本来就握有完整序列，顺手算掉。
//
// 只看**工单级**调查（incident_id IS NULL）：实例级调查的 ticket_id 只是宿主单，
// 把它列回工单页会带来一个静默陷阱 —— 那页的「采纳」走 Accept（只写这一张单），
// 于是一次覆盖整组的结论被缩成一张单的根因，页面上看不出区别。
// 实例级调查只在实例视图（ListByIncident）下可见、在那里采纳。
func (s *Service) List(ctx context.Context, ticketID string) ([]Finding, error) {
	return s.listBy(ctx, "ticket_id", ticketID)
}

// ListByIncident 一个故障实例的全部调查记录（ADR 0002 Q6：实例级入口）。
//
// 与 List 同形（最新在前、逐条算 NewRules）：两条入口的页面表现必须一致，
// 否则「实例上做过几次分析」与「这张单做过几次分析」长得不一样。
func (s *Service) ListByIncident(ctx context.Context, incidentID string) ([]Finding, error) {
	return s.listBy(ctx, "incident_id", incidentID)
}

func (s *Service) listBy(ctx context.Context, col, id string) ([]Finding, error) {
	// col 只来自上面两个白名单调用点，不是用户输入。
	extra := ""
	if col == "ticket_id" {
		// 工单视图只列工单级调查（见 List 的注释：实例级在工单页会被误采纳）
		extra = " AND incident_id IS NULL"
	}
	rows, err := s.db.Query(ctx, `SELECT `+findingCols+`
		FROM rca_finding WHERE `+col+` = $1`+extra+` ORDER BY started_at DESC, id DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Finding, 0, 2)
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		f.Brief = f.Summary()
		out = append(out, *f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 列表是最新在前，所以「上一次」是 index+1。
	// 比「上一次」而不是「最新」：重跑链上每一跳都该显示它自己那一步
	// 新增了什么，否则历史记录上的差异标注会全部相同、失去意义。
	for i := 0; i+1 < len(out); i++ {
		out[i].NewRules = computeNewRules(out[i+1].AlertSnapshot, out[i].AlertSnapshot)
	}
	// 影子结论是附加展示信息：查不到/查询失败都不该让正式列表失败（attachShadows
	// 内部吞错只记日志）。
	s.attachShadows(ctx, out)
	return out, nil
}

// listBy 的影子挂载见 shadow.go 的 attachShadows。

func (s *Service) get(ctx context.Context, id string) (*Finding, error) {
	return scanFinding(s.db.QueryRow(ctx, `SELECT `+findingCols+` FROM rca_finding WHERE id = $1`, id))
}

// Trigger 手动触发一次调查。
//
// 与自动触发的区别只有两点：触发人记进 requested_by、不受 RCA_MIN_SEVERITY
// 限制（值班人自己判断这次值得查）。防连点靠 rca_finding 上的唯一索引。
func (s *Service) Trigger(ctx context.Context, ticketID, actor string) (string, error) {
	id, err := s.trigger(ctx, ticketID, "manual", actor, 0)
	if err != nil {
		return id, err
	}
	// 人点了「重新分析」= 回应了「结论待复核」这个请求，把标记清掉。
	//
	// 注意清的是**这张单上已有的**标记，不是刚新建的这条（那条的
	// needs_review 本来就是 false）—— 写在新 id 上等于什么都没做，
	// 是那种"代码在这、永远不生效"的错。
	//
	// 不清的后果：标记只能加不能减，这张单一辈子挂着「待复核」，
	// 很快就会被无视，也就失去了提醒作用。
	if _, e := s.db.Exec(ctx, `
		UPDATE rca_finding SET needs_review = false
		WHERE ticket_id = $1 AND needs_review = true`, ticketID); e != nil {
		logx.Error("清除待复核标记失败", "err", e, "ticket", ticketID)
	}
	return id, nil
}

// TriggerIncident 手动触发一次**实例级**调查（ADR 0002 Q6）。
//
// 一次分析覆盖该实例下全部成员工单的告警，不按工单重复跑。
// 落库仍挂在一张宿主单上（该实例下最早那张未关闭的单），因为调查的其余
// 机制（重跑/待复核/自愈/症状反推）全都按「一条 finding 挂一张工单」写的；
// IncidentID 标记它的覆盖面是整组（见迁移 0062 的理由）。
//
// 防连点靠 rca_incident_active_uniq（同实例同时只允许一条活跃调查）。
func (s *Service) TriggerIncident(ctx context.Context, incidentID, actor string) (string, error) {
	if !s.Enabled() {
		return "", ErrDisabled
	}
	if strings.TrimSpace(incidentID) == "" {
		return "", ErrNotFound
	}
	var host string
	err := s.db.QueryRow(ctx, `
		SELECT id::text FROM core_tickets
		WHERE incident_id = $1::uuid AND status <> 'closed'
		ORDER BY created_at, id
		LIMIT 1`, incidentID).Scan(&host)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// 没有未关闭的工单 = 这个实例没有可以分析的告警载体
			return "", ErrNotFound
		}
		return "", err
	}
	id, err := s.triggerScoped(ctx, host, incidentID, "manual", actor, 0)
	if err != nil {
		return id, err
	}
	// 人点「重新分析」= 回应了「结论待复核」，把这组上已有的标记清掉
	// （口径同 Trigger：清的是已有的，不是刚新建的那条）。
	if _, e := s.db.Exec(ctx, `
		UPDATE rca_finding SET needs_review = false
		WHERE incident_id = $1 AND needs_review = true`, incidentID); e != nil {
		logx.Error("清除待复核标记失败", "err", e, "incident", incidentID)
	}
	return id, nil
}

func (s *Service) trigger(ctx context.Context, ticketID, trigger, actor string, delay time.Duration) (string, error) {
	return s.triggerScoped(ctx, ticketID, "", trigger, actor, delay)
}

// triggerScoped 是 trigger 的实现：incidentID 非空即实例级调查（覆盖整组）。
func (s *Service) triggerScoped(ctx context.Context, ticketID, incidentID, trigger, actor string, delay time.Duration) (string, error) {
	if !s.Enabled() {
		return "", ErrDisabled
	}
	if trigger != "manual" {
		trigger = "auto"
	}
	// 工单必须存在；顺便拿级别做一次兜底判断
	t, err := s.tickets.Get(ctx, ticketID)
	if err != nil {
		return "", err
	}
	if trigger == "auto" && !s.SeverityEligible(t.Severity) {
		return "", nil
	}

	// 一律先入队，由 rcad 领取执行。
	//
	// 不能在调用方进程里 go s.run()：手动触发是从 cored 发起的，那样会把
	// 几十秒到几分钟的模型调查放回 API 进程——正好又变回拆分要解决的问题。
	// 手动触发只是 not_before=now()，rcad 下一轮（≤5s）就领走。
	notBefore := time.Now()
	if trigger == "auto" && delay > 0 && t.Severity != "S1" {
		notBefore = notBefore.Add(delay)
	}

	var id string
	// anchor_up_seen 必须在这里也记上（enqueueNew / enqueueRerun 都记了）。
	//
	// 漏了它的后果不是「少一次重跑」而是「多一堆假待复核」：默认 0 意味着
	// 「这条调查看到的锚点升级次数是 0」，而只要这单挂着的实例升级过一次，
	// 下一轮 rerunDue 就会判成 anchorUp = true —— 手动重跑刚出来的结论立刻
	// 被标「待复核」，值班人点「重新分析」又触发同样的循环。
	// 判据是「与这次调查看到的比」，所以每一条新建的调查都得记下它看到的基准。
	//
	// incident_id：空串转 NULL —— 唯一索引 rca_active_uniq 只看 ticket_id，
	// 而 rca_incident_active_uniq 带 `WHERE incident_id IS NOT NULL`，
	// 插空串会直接报 uuid 语法错误（不是撞唯一键）。
	err = s.db.QueryRow(ctx, `
		INSERT INTO rca_finding (ticket_id, incident_id, trigger, model, requested_by, status, not_before,
		                         started_at, anchor_up_seen)
		VALUES ($1, NULLIF($6::text, '')::uuid, $2, $3, $4, 'pending', $5, now(),
		        COALESCE((SELECT anchor_up_count FROM core_incidents i
		                  WHERE i.id = NULLIF($6::text, '')::uuid), 0))
		RETURNING id::text`,
		ticketID, trigger, s.cfg.Model, actor, notBefore, nullableText(incidentID)).Scan(&id)
	if err != nil {
		// 唯一索引冲突 = 已经有调查在排队或在跑。
		// 手动触发时把排队中的那条提升为立即，而不是干等它到期——
		// 值班人点「分析根因」就是在说「现在就要」。
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			if trigger == "manual" {
				var promoted string
				// 实例级调查的活跃键是 incident_id，不能按 ticket_id 找
				// （同一张宿主单上可能有别的工单级调查在排队）。
				scopeCol, scopeVal := "ticket_id", ticketID
				if incidentID != "" {
					scopeCol, scopeVal = "incident_id", incidentID
				}
				if e := s.db.QueryRow(ctx, `
					UPDATE rca_finding SET not_before = now(), trigger = 'manual', requested_by = $2
					WHERE `+scopeCol+` = $1 AND status = 'pending'
					RETURNING id::text`, scopeVal, actor).Scan(&promoted); e == nil {
					return promoted, nil
				}
			}
			return "", ErrBusy
		}
		return "", err
	}
	return id, nil
}

// nullableText 空串转 NULL（用于可空的 uuid 列：插空串是语法错误而非 NULL）。
func nullableText(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// StartWorker 启动排队任务的执行循环。进程重启不丢任务：状态在库里。
//
// 启动时把「明显已经死了」的 running 记录置为 failed——否则那些调查永远
// 停在「调查中」，前端只能一直转圈。
//
// 只清理超过 30 分钟的：单次调查最长 Timeout+30s，更早的必然已经中断；
// 而当前正在跑的不能碰——rcad 多副本时，新副本启动会把别的副本手上的
// 调查误判成失败。
func (s *Service) StartWorker(ctx context.Context, interval time.Duration) {
	if !s.Enabled() {
		return
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	// 旧的兜底清理只负责非 multi_agent 的历史数据（Holmes 不续跑）；
	// multi_agent 的 running 由租约 + reaper 接管（见 resume.go/reclaimOrphans）。
	if _, err := s.db.Exec(ctx, `
		UPDATE rca_finding
		SET status = 'failed', error = 'rcad 重启，调查中断', finished_at = now()
		WHERE status = 'running' AND COALESCE(engine, '') <> 'multi_agent'
		  AND started_at < now() - interval '30 minutes'`); err != nil {
		logx.Error("清理中断的根因分析失败", "err", err)
	}
	// 影子结论不参与续跑：启动时把遗留 running 标 failed（单副本下安全），
	// 免得页面一直显示「影子调查中…」。
	if _, err := s.db.Exec(ctx, `
		UPDATE rca_shadow_finding
		SET status = 'failed', error = 'rcad 重启，影子调查中断', finished_at = now()
		WHERE status = 'running'`); err != nil {
		logx.Error("清理中断的影子调查失败", "err", err)
	}

	logx.Infof("根因分析执行器已启动：模型 %s，排队延迟 %s，症状反推 %v",
		s.cfg.Model, s.cfg.Delay, s.cfg.MetricsURL != "" && s.rulesSrc != nil)

	// 自愈推进另起一个循环，**不**塞进下面这个 tick：它的节奏与失败模式不同。
	// 那里有一次最长几十秒的验收调用（司命会 sleep 后再查指标），塞进主循环
	// 会让「到期的调查」白等一轮 —— 那是 RCA 的主路径，不能因为一个验收请求被推后。
	//
	// 在这里启动而不是让调用方另调一次 StartXxx：那种写法一旦漏掉接线
	// （这个仓库踩过好几次「纯函数写了没人调」），自愈就永远停在 executing。
	// 放在这里，接线不可能漏。
	s.startRemediationSweep(ctx)

	go func() {
		// 启动先回收孤儿（上一进程/其它副本留下的心跳超时调查）再入队/领取
		s.reclaimOrphans(ctx)
		// 启动先跑一轮：重启期间新建的单也要被补上
		s.enqueueNew(ctx)
		s.rerunDue(ctx)
		s.runDue(ctx)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			// 反推症状起点比较重（每条告警一次 range query），放独立 goroutine，
			// 别阻塞到期的调查；用 CAS 防止堆积。
			if atomic.CompareAndSwapInt32(&s.preparing, 0, 1) {
				go func() {
					defer atomic.StoreInt32(&s.preparing, 0)
					s.preparePending(ctx)
				}()
			}
			s.reclaimOrphans(ctx)
			s.enqueueNew(ctx)
			// 重跑扫描放在 runDue 之前：它只插 pending、不跑模型，
			// 轻且快。排在前面能让「证据刚变的单」尽早进入这一轮的领取范围，
			// 而不是白等 5 秒下一轮。
			s.rerunDue(ctx)
			s.runDue(ctx)
		}
	}()
}

// enqueueNew 给「还没有任何调查记录」的新工单 / 新故障实例排上自动调查。
//
// 不在建单路径里做：建单发生在 alertd 进程，那里不该懂 RCA 的策略
// （级别门槛、排队延迟、模型名）。放这里，改策略只动 rcad 一处，
// 也避免 alertd 因为 RCA 表不存在而建单失败。
//
// 只对「从没有过调查」的单入队：手动查过的单不再自动补一遍，
// 免得值班人刚看完结论又被一次自动重跑覆盖注意力。
//
// 两段式（ADR 0002 Q6：RCA 按实例整组一次）：
//  1. 先按**实例**入队（incident_id 非空，挂宿主单）：一次调查覆盖整组；
//  2. 再补**不在实例里**的工单（手工单/未分组单），以及「实例级没入队但
//     单张单够格」的兜底。第 2 步排除已有实例级 finding 的实例 —— 否则
//     同一次故障会被跑两遍（实例级 + 每张单各一次），结论互相打架。
func (s *Service) enqueueNew(ctx context.Context) {
	if !s.Enabled() {
		return
	}
	sevs := s.eligibleSeverities()
	if len(sevs) == 0 {
		return
	}
	// 1) 实例级：一次故障只查一次。
	//
	// 宿主单（最早那张未关闭的告警单）用来承载 finding 的 ticket_id（NOT NULL），
	// 级别门槛看它；没有未关闭告警单的实例跳过（没有可调查的载体）。
	tag, err := s.db.Exec(ctx, `
		INSERT INTO rca_finding (ticket_id, incident_id, trigger, model, status,
		                         not_before, started_at, anchor_up_seen)
		SELECT h.id, i.id, 'auto', $1, 'pending',
		       now() + CASE WHEN h.severity = 'S1' THEN interval '0'
		                    ELSE make_interval(secs => $2::double precision) END,
		       now(),
		       COALESCE(i.anchor_up_count, 0)
		FROM core_incidents i
		JOIN LATERAL (
			SELECT t.id, t.severity
			FROM core_tickets t
			WHERE t.incident_id = i.id AND t.status <> 'closed' AND t.source = 'alert'
			ORDER BY t.created_at, t.id
			LIMIT 1
		) h ON true
		WHERE i.status <> 'closed'
		  AND h.severity = ANY($3)
		  -- 只看最近 30 分钟（同工单级的理由：避免首次上线回填历史）
		  AND i.updated_at > now() - interval '30 minutes'
		  AND NOT EXISTS (
			SELECT 1 FROM rca_finding f WHERE f.incident_id = i.id
		  )
		ORDER BY i.updated_at DESC
		LIMIT 20
		ON CONFLICT DO NOTHING`, s.cfg.Model, int(s.cfg.Delay.Seconds()), sevs)
	if err != nil {
		logx.Error("实例级自动入队失败", "err", err)
	} else if n := tag.RowsAffected(); n > 0 {
		logx.Infof("实例级自动入队 %d 个故障实例（级别门槛 %s，延迟 %s）",
			n, s.cfg.MinSeverity, s.cfg.Delay)
	}

	// 2) 工单级：不在实例里的单，以及实例级没入队（比如实例超出 30 分钟窗口
	//    但单刚建）的兜底。
	tag, err = s.db.Exec(ctx, `
		INSERT INTO rca_finding (ticket_id, trigger, model, status, not_before, started_at, anchor_up_seen)
		SELECT t.id, 'auto', $1, 'pending',
		       now() + CASE WHEN t.severity = 'S1' THEN interval '0'
		                    ELSE make_interval(secs => $2::double precision) END,
		       now(),
		       -- 记下此刻的锚点升级次数：判定「锚点后来升级过没有」要与这个基准比，
		       -- 不能与全局比（否则升级过一次之后所有老调查都被判成"变了"）
		       COALESCE((SELECT anchor_up_count FROM core_incidents i WHERE i.id = t.incident_id), 0)
		FROM core_tickets t
		WHERE t.status <> 'closed'
		  -- 只自动分析告警建的工单：手工单没有指标/日志可查，调模型是纯浪费
		  AND t.source = 'alert'
		  AND t.severity = ANY($3)
		  -- 只看最近 30 分钟：回填历史单会在首次上线时把过去两天的 S1/S2
		  -- 一次性全部送进模型（几十次调用，账单和额度都不可控）。
		  -- 代价是 rcad 停机超过 30 分钟的那批单不会自动补——需要时手动点。
		  AND t.created_at > now() - interval '30 minutes'
		  AND NOT EXISTS (SELECT 1 FROM rca_finding f WHERE f.ticket_id = t.id)
		  -- 该单所属实例已有实例级调查 → 整组由那一条覆盖，别再给单张单排一条
		  AND NOT EXISTS (
			SELECT 1 FROM rca_finding f
			WHERE f.incident_id IS NOT NULL AND f.incident_id = t.incident_id
		  )
		ORDER BY t.created_at DESC
		LIMIT 20
		ON CONFLICT DO NOTHING`, s.cfg.Model, int(s.cfg.Delay.Seconds()), sevs)
	if err != nil {
		logx.Error("自动入队失败", "err", err)
		return
	}
	if n := tag.RowsAffected(); n > 0 {
		logx.Infof("自动入队 %d 张工单（级别门槛 %s，延迟 %s）", n, s.cfg.MinSeverity, s.cfg.Delay)
	}
}

// preparePending 给还没准备过的待执行调查补上症状起点。
//
// 建单那一刻只插一行 pending，不碰规则和 VM；真正的证据准备由 worker
// 在排队期间完成，Holmes 开跑时时间线已经在库里了。
//
// 每轮最多处理 3 条，避免一批新单同时打爆 VM。
func (s *Service) preparePending(ctx context.Context) {
	if s.cfg.MetricsURL == "" || s.rulesSrc == nil {
		return
	}
	// 领取与标记一步完成：多副本时两个 rcad 不会同时反推同一张单，
	// 也避免「标记失败 → 下一轮重复查同一批规则」。
	rows, err := s.db.Query(ctx, `
		UPDATE rca_finding SET prepared_at = now()
		WHERE id IN (
			SELECT id FROM rca_finding
			WHERE status = 'pending' AND prepared_at IS NULL
			ORDER BY not_before
			LIMIT 3
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id::text, ticket_id::text, COALESCE(incident_id::text, '')`)
	if err != nil {
		return
	}
	type job struct{ id, ticketID, incidentID string }
	var jobs []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.id, &j.ticketID, &j.incidentID); err != nil {
			continue
		}
		jobs = append(jobs, j)
	}
	rows.Close()

	for _, j := range jobs {
		// 反推内部会顺带校准 not_before（按规则的 for + eval）。
		// 单张单给 30 秒上限：告警多、VM 慢的时候不能把整轮 prepare 拖死，
		// 到期的调查还要跑；没反推出来的按触发时间估算，不影响主流程。
		//
		// 失败也保持 prepared_at 已置：规则源临时不可用时这一单就退化成
		// 按触发时间判断，下轮重试只会反复查同一批失败的规则。
		//
		// 实例级调查反推整组告警的起点（不是宿主单那几条）。
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		s.resolveSymptomStartScoped(rctx, j.ticketID, j.incidentID)
		cancel()
	}
}

// runDue 取出到期任务并执行。FOR UPDATE SKIP LOCKED 保证多副本不重复领取。
func (s *Service) runDue(ctx context.Context) {
	// 领取即写租约与引擎：runner_id/heartbeat_at 供孤儿回收判断持有者是否还活着，
	// attempt+1 记本次是第几次尝试；engine 当场落库（不再等跑完），reaper 才能
	// 只回收 multi_agent 的调查。
	rows, err := s.db.Query(ctx, `
		WITH due AS (
			SELECT id FROM rca_finding
			WHERE status = 'pending' AND not_before <= now()
			ORDER BY not_before
			LIMIT 5
			FOR UPDATE SKIP LOCKED
		)
		UPDATE rca_finding f
		SET status = 'running', started_at = now(),
		    runner_id = $1, heartbeat_at = now(),
		    attempt = f.attempt + 1, engine = $2
		FROM due WHERE f.id = due.id
		RETURNING f.id::text, f.ticket_id::text, COALESCE(f.incident_id::text, '')`,
		s.runnerID, s.cfg.Engine)
	if err != nil {
		logx.Error("领取待执行的根因分析失败", "err", err)
		return
	}
	type job struct{ id, ticketID, incidentID string }
	var jobs []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.id, &j.ticketID, &j.incidentID); err != nil {
			logx.Error("读取待执行任务失败", "err", err)
			break
		}
		jobs = append(jobs, j)
	}
	rows.Close()
	for _, j := range jobs {
		s.wg.Add(1)
		go func(j job) {
			defer s.wg.Done()
			s.run(j.id, j.ticketID, j.incidentID)
		}(j)
	}
}

// Wait 等所有在跑调查 goroutine 结束（优雅退出用；调用方负责设等待上限）。
func (s *Service) Wait() { s.wg.Wait() }

// run 组装证据 → 调模型 → 落结果。全程不返回错误（失败写进记录）。
//
// incidentID 非空 = 实例级调查（ADR 0002 Q6）：证据包取该实例下全部成员工单的告警，
// 时间线写回实例下的所有未关闭工单（而不是宿主那一张）。
func (s *Service) run(findingID, ticketID, incidentID string) {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Timeout+30*time.Second)
	defer cancel()
	started := time.Now()

	// 心跳：每 10s 证明这个调查还有人跑；孤儿回收靠它区分「真的死了」和
	// 「另一个副本还在跑」。调查结束（无论成败）停止心跳。
	stopHeartbeat := s.startHeartbeat(findingID)
	defer stopHeartbeat()

	// 留痕落点：实例级调查写整组时间线，工单级写那一张单。
	note := func(kind, body string) {
		if incidentID != "" {
			_ = s.tickets.IncidentSystemEventAs(ctx, incidentID, kind, "根因分析", body)
			return
		}
		_ = s.tickets.SystemEvent(ctx, ticketID, kind, body)
	}

	fail := func(msg string) {
		// 条件写回：只有仍由本实例持有且仍 running 时才落 failed ——
		// 已被 reaper 回收重领的调查不能被慢半拍的旧进程改写成失败。
		tag, err := s.db.Exec(ctx, `
			UPDATE rca_finding SET status='failed', error=$2, duration_ms=$3, finished_at=now()
			WHERE id=$1 AND runner_id=$4 AND status='running'`,
			findingID, msg, time.Since(started).Milliseconds(), s.runnerID)
		if err != nil {
			logx.Errorf("记录根因分析失败状态失败 finding=%s: %v", findingID, err)
			return
		}
		if tag.RowsAffected() == 0 {
			logx.Warnf("调查已不再由本实例持有，丢弃失败结果 finding=%s ticket=%s", findingID, ticketID)
			return
		}
		// 失败也进时间线：否则用户只看到「调查中」一直不结束，不知道为什么
		note("rca_failed", "根因分析未完成："+truncate(msg, 120))
		logx.Infof("根因分析失败 ticket=%s finding=%s incident=%s: %s", ticketID, findingID, incidentID, msg)
	}

	ask, meta, alerts, err := s.buildAskScoped(ctx, ticketID, incidentID)
	if err != nil {
		fail("组装证据失败：" + err.Error())
		return
	}
	// 冻结「这次结论基于哪几条告警」：即使模型调用失败也留档，
	// 复盘时能看到当时到底看到了多少证据。
	if snap, e := json.Marshal(alertSnapshotRows(alerts)); e == nil {
		_, _ = s.db.Exec(ctx, `UPDATE rca_finding SET alert_snapshot = $2
			WHERE id = $1 AND runner_id = $3 AND status = 'running'`, findingID, snap, s.runnerID)
	}
	// 同时冻结事实包本身：司命验收时要拿它当「原故障背景」，而那时告警
	// 多半已经恢复，现拼一份只会显示「一切正常」。与 alert_snapshot 一起写、
	// 也一起失败 —— 两者说的是同一件事的两种粒度。
	//
	// 逐个截断：事实包是几百 KB 级的文本，整个落库会让这条 UPDATE 变成大写入。
	// 截到 askSnapshotChars 够司命判断「原来坏的是什么」，也不至于把库撑起来。
	_, _ = s.db.Exec(ctx, `UPDATE rca_finding SET original_ask = $2
		WHERE id = $1 AND runner_id = $3 AND status = 'running'`,
		findingID, truncate(ask, askSnapshotChars), s.runnerID)

	// 影子引擎：正式调查开始的同时并行跑一遍多 Agent 服务。它在独立 goroutine
	// 里、有自己的超时，结果只落 rca_shadow_finding，不碰这里的任何状态
	// （正式的 analysis/verdict/remediation/通知/重跑链全不受影响）。
	if s.ShadowEnabled() {
		go s.runShadow(findingID, ticketID, incidentID, ask, meta)
	}

	res, plan, err := s.invoke(ctx, findingID, ticketID, ask, meta)
	if err != nil && errors.Is(err, errToolMarkup) {
		// 两种方言成因不同，修法也不同：
		//  - tool_calls == 0：provider 格式漂移，本轮一个工具都没跑，重跑大概率正常；
		//  - tool_calls > 0：步数预算耗尽，最后一次响应还在请求工具，**重跑会原样
		//    再撞一次墙**，必须带历史让它收口——证据已在历史里，它只差写结论。
		// 只处理这一种错误：超时/连接失败重试只是白花时间。
		//
		// 这类方言只出现在 Holmes 引擎（DeepSeek 直连）；多 Agent 服务在内部
		// 归一化输出，不会把 DSML 漏到这里。
		if res != nil && res.toolCallCount() > 0 && len(res.ConversationHistory) > 0 {
			logx.Infof("步数预算耗尽（tool_calls=%d），改发收口请求 ticket=%s", res.toolCallCount(), ticketID)
			res, err = s.callHolmesClosure(ctx, res.ConversationHistory, systemPrompt, closureAsk)
			if err != nil && errors.Is(err, errToolMarkup) {
				err = fmt.Errorf("收口请求仍返回工具调用方言：%w", err)
			}
		} else {
			logx.Warnf("模型返回工具调用方言（本轮未消耗工具预算），重试一次 ticket=%s", ticketID)
			res, err = s.callHolmes(ctx, ask, meta)
			if err != nil && errors.Is(err, errToolMarkup) {
				err = fmt.Errorf("重试一次后仍然失败：%w", err)
			}
		}
	}
	if err != nil {
		fail(err.Error())
		return
	}

	evidence, _ := json.Marshal(res.evidence())
	// 自愈提案：nil 时写 NULL 而不是 "null" 字符串，否则 scanFinding 里的
	// len(...)>0 判据会把 "null" 当成有值。
	var remediationJSON []byte
	// 提案一落库就同时落生命周期状态 proposed，而不是留给审批接口去"首次创建"：
	// 两处都写的话，一定会分叉成「有的行有状态、有的行没有」，
	// 而页面判断「有没有待我批的自愈」只能有一种口径。
	// 只有 eligible=true 的提案才进 proposed —— eligible=false 是神农明确说
	// 「查不出可安全执行的动作」，给它一个待审批态会让页面出现批不动的卡片。
	var remediationStatus string
	if plan != nil && (plan.Eligible || len(plan.Actions) > 0) {
		remediationJSON, _ = json.Marshal(plan)
		// 工单级与实例级（incidentID 非空）都进 proposed（2026-12-21 放开）：
		// 审批入口按作用域分开（工单入口 GetFinding / 实例入口 GetIncidentFinding，
		// 跨作用域返回 ErrScopeMismatch），结算也按 f.IncidentID 分流到整组写回
		// （SetRootCauseByIncident / ResolveByIncident / IncidentSystemEventAs）。
		// 曾经的门是「实例级不进 proposed」，理由是结算按 ticket_id 走会静默缩窄；
		// 现在两半都补齐了，门就没有保留的理由 —— 留着它反而是能力缺失。
		if plan.Eligible && len(plan.Actions) > 0 {
			remediationStatus = RemediationProposed
		}
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding
		SET status='done', analysis=$2, evidence=$3, duration_ms=$4, finished_at=now(),
		    verdict=$5, remediation=$6, engine=$7, remediation_status=$8
		WHERE id=$1 AND runner_id=$9 AND status='running'`,
		findingID, res.Analysis, evidence, time.Since(started).Milliseconds(),
		res.Verdict, remediationJSON, s.cfg.Engine, remediationStatus, s.runnerID)
	if err != nil {
		logx.Errorf("保存根因分析结果失败 finding=%s: %v", findingID, err)
		return
	}
	if tag.RowsAffected() == 0 {
		// 跑的过程中已被 reaper 回收并重领（本实例的心跳断过）：旧结果丢弃，
		// 不写时间线、不触发补跑，避免覆盖新一次调查的结论。
		logx.Warnf("调查已不再由本实例持有，丢弃结论 finding=%s ticket=%s", findingID, ticketID)
		return
	}

	body := fmt.Sprintf("根因分析完成（%s，%d 条工具调用，耗时 %.0fs）",
		s.cfg.Model, res.toolCallCount(), time.Since(started).Seconds())
	if incidentID != "" {
		body += "\n本次分析覆盖该故障实例下的全部成员工单的告警。"
	}
	note("rca", body)
	logx.Infof("根因分析完成 ticket=%s finding=%s incident=%s 耗时=%s",
		ticketID, findingID, incidentID, time.Since(started))

	// 跑完看一圈：跑的过程中证据又变了就补一次（场景 C 的下半段）。
	// 放在最后：补跑失败不该影响已经写好的结果。
	s.makeUpIfStale(ctx, findingID, ticketID, incidentID)
}

// makeUpIfStale 检查这条调查是不是在跑的过程中被标了 stale，是就补一次。
//
// accepted 要现查：调查刚写完成，人在这一瞬间可能已经点了「采纳」——
// 那种情况补跑等于推翻人的决定，makeUpStale 会转成标待复核。
func (s *Service) makeUpIfStale(ctx context.Context, findingID, ticketID, incidentID string) {
	var stale, accepted bool
	if err := s.db.QueryRow(ctx, `
		SELECT stale, accepted_at IS NOT NULL FROM rca_finding WHERE id = $1`,
		findingID).Scan(&stale, &accepted); err != nil {
		return
	}
	if !stale {
		return
	}
	s.makeUpStale(ctx, findingID, ticketID, incidentID, accepted)
}

// Accept 把某条候选根因采纳为工单的根因结论。
//
// 这是一个显式的人工动作：写 ticket.root_cause + 记事件。不做成「自动填」——
// 模型给的是线索，不是结论。
func (s *Service) Accept(ctx context.Context, ticketID, findingID, email, name string) error {
	return s.acceptScoped(ctx, ticketID, "", findingID, email, name)
}

// AcceptIncident 采纳一条**实例级**调查的候选根因（ADR 0002 Q6）。
//
// 结论写回该实例下全部未关闭工单（SetRootCauseByIncident）：一次实例级调查
// 的结论是「这次故障的原因」，值班从任意一张单点进去都该读到同一个原因。
func (s *Service) AcceptIncident(ctx context.Context, incidentID, findingID, email, name string) error {
	return s.acceptScoped(ctx, "", incidentID, findingID, email, name)
}

func (s *Service) acceptScoped(ctx context.Context, ticketID, incidentID, findingID, email, name string) error {
	f, err := s.get(ctx, findingID)
	if err != nil {
		return err
	}
	// 归属校验：实例入口要确认这条调查确实是本实例的，工单入口确认是本单的。
	// 宽松一点（只看 finding 存在）等于允许拿 A 实例的结论写到 B 实例上。
	if incidentID != "" {
		if f.IncidentID != incidentID {
			// 工单级调查（IncidentID 为空）在实例入口被拿来采纳：
			// 报「作用域不对」而不是「不存在」—— 那条记录确实在，只是
			// 归属另一张单/另一套口径（见 ErrScopeMismatch）。
			if f.IncidentID == "" {
				return ErrScopeMismatch
			}
			return ErrNotFound
		}
	} else if f.TicketID != ticketID {
		return ErrNotFound
	}
	// 反过来的静默缩窄：工单入口不能采纳实例级调查 —— 那会把「覆盖整组」的
	// 结论只写到这一张单上，其余成员工单还是空根因，而页面上看不出区别。
	// 实例级结论只能在实例视图（AcceptIncident）采纳。
	if incidentID == "" && f.IncidentID != "" {
		return ErrScopeMismatch
	}
	if f.Status != "done" || strings.TrimSpace(f.Analysis) == "" {
		return ErrNoConclusion
	}
	if f.Accepted() {
		return fmt.Errorf("%w: 已采纳过", ErrAccepted)
	}

	// 先原子占位，避免双击产生两次写回；写根因失败再把占位撤回。
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding SET accepted_by=$2, accepted_at=now()
		WHERE id=$1 AND accepted_at IS NULL`, findingID, email)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: 已被采纳", ErrAccepted)
	}

	// 写精简版（结论 + 各条候选），不是 analysis 全文：root_cause 是结论字段，
	// 全文 900~1400 字会把工单页塞满。全文仍在 rca_finding.analysis。
	rootCause := condenseAnalysis(f.Analysis, rootCauseChars)
	var writeErr error
	if incidentID != "" {
		writeErr = s.tickets.SetRootCauseByIncident(ctx, incidentID, email, name, rootCause)
	} else {
		writeErr = s.tickets.SetRootCause(ctx, ticketID, email, name, rootCause)
	}
	if writeErr != nil {
		// 撤回占位，让用户可以重试
		_, _ = s.db.Exec(ctx, `UPDATE rca_finding SET accepted_by='', accepted_at=NULL WHERE id=$1`, findingID)
		return writeErr
	}
	return nil
}

// ---------------------------------------------------------------- 规则缓存

// loadRules 读规则中心生效版本（经 RuleSource 缓存；本服务不再挂目录）。
func (s *Service) loadRules(ctx context.Context) ([]alertengine.Rule, error) {
	if s.rulesSrc == nil {
		return nil, errors.New("未配置规则来源")
	}
	return s.rulesSrc.Rules(ctx), nil
}
