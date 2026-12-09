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
	"github.com/haobinfei/ops-hub/internal/core/faulttree"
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
)

const defaultTimeout = 180 * time.Second

// cst 给模型看的时间统一转东八区。容器虽设了 TZ，但显式转换能避免
// 时区配置变化时模型把 22:30 读成 14:30——这类错误在结论里看不出来，危害很大。
var cst = time.FixedZone("CST", 8*3600)

// Config 模型服务与外部数据源的连接参数。空值一律表示「该能力关闭」，
// 降级而不是报错：某个数据源没配，调查仍然能跑，只是证据少一块。
type Config struct {
	URL         string        // Holmes 地址，如 http://holmes-holmes.holmes.svc；空=关闭
	Model       string        // modelList 里的别名，如 deepseek
	Timeout     time.Duration // 单次调查上限
	MinSeverity string        // 自动触发的最低级别（S1/S2/S3）
	// MetricsURL VictoriaMetrics 的 query 端点前缀（含 /select/N/prometheus）。
	// 空 = 不做服务拓扑、preflight、症状起点反推。
	MetricsURL string
	// LokiURL Loki 根地址。空 = 不做熔断日志探测。
	LokiURL string
	// RulesDir 告警规则目录（与 alertd/core 挂同一份 ConfigMap）。
	// 症状反推需要规则的 expr 与 for；空 = 只按触发时间判断，不反推。
	RulesDir string
	// Delay 自动调查的排队延迟：等同一团队的级联告警并进来再跑。
	// 0 = 立即执行。手动触发永远立即，不受影响。
	Delay time.Duration
	// FaultTree 规则树（只读）：用来按因果边反查他队的上游告警。
	// nil = 不做跨团队上游关联（RCA 仍可用，只是证据少一块）。
	FaultTree *faulttree.Resolver
}

// Finding 一次调查的结果快照。
type Finding struct {
	ID       string `json:"id"`
	TicketID string `json:"ticket_id"`
	Trigger  string `json:"trigger"` // auto | manual
	Status   string `json:"status"`  // pending | running | done | failed
	Model    string `json:"model"`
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
}

// Accepted 是否已被采纳为结论。
func (f Finding) Accepted() bool { return f.AcceptedAt != nil }

// Summary 页面默认展示的精简结论：结论 + 各条候选根因，不含证据与验证方法。
func (f Finding) Summary() string { return condenseAnalysis(f.Analysis, summaryChars) }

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
	db        *pgxpool.Pool
	tickets   *ticket.Store
	cfg       Config
	client    *http.Client
	rules     ruleCache
	faultTree *faulttree.Resolver
	// preparing 防止症状反推的 goroutine 堆积（一轮没跑完不叠加下一轮）。
	preparing int32
}

// New 装配。URL 为空表示关闭（功能整体降级为无，不影响工单主流程）。
func New(db *pgxpool.Pool, ts *ticket.Store, cfg Config) *Service {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.Model == "" {
		cfg.Model = "deepseek"
	}
	if cfg.MinSeverity == "" {
		cfg.MinSeverity = "S2"
	}
	if cfg.RulesDir == "" {
		cfg.RulesDir = "/etc/alerts"
	}
	return &Service{
		db:        db,
		tickets:   ts,
		cfg:       cfg,
		client:    &http.Client{Timeout: cfg.Timeout},
		faultTree: cfg.FaultTree,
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

const findingCols = `id::text, ticket_id::text, trigger, status, model, analysis, evidence, error,
                     duration_ms, requested_by, started_at, finished_at, accepted_by, accepted_at,
                     alert_snapshot, verdict`

func scanFinding(row pgx.Row) (*Finding, error) {
	var f Finding
	var evidence, snapshot []byte
	err := row.Scan(&f.ID, &f.TicketID, &f.Trigger, &f.Status, &f.Model, &f.Analysis,
		&evidence, &f.Error, &f.DurationMs, &f.RequestedBy, &f.StartedAt, &f.FinishedAt,
		&f.AcceptedBy, &f.AcceptedAt, &snapshot, &f.Verdict)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(evidence, &f.Evidence)
	_ = json.Unmarshal(snapshot, &f.AlertSnapshot)
	if f.Evidence == nil {
		f.Evidence = []map[string]any{}
	}
	if f.AlertSnapshot == nil {
		f.AlertSnapshot = []map[string]any{}
	}
	return &f, nil
}

// List 一张单的全部调查记录，最新的在前。
func (s *Service) List(ctx context.Context, ticketID string) ([]Finding, error) {
	rows, err := s.db.Query(ctx, `SELECT `+findingCols+`
		FROM rca_finding WHERE ticket_id = $1 ORDER BY started_at DESC, id DESC`, ticketID)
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
	return out, rows.Err()
}

func (s *Service) get(ctx context.Context, id string) (*Finding, error) {
	return scanFinding(s.db.QueryRow(ctx, `SELECT `+findingCols+` FROM rca_finding WHERE id = $1`, id))
}

// Trigger 手动触发一次调查。
//
// 与自动触发的区别只有两点：触发人记进 requested_by、不受 RCA_MIN_SEVERITY
// 限制（值班人自己判断这次值得查）。防连点靠 rca_finding 上的唯一索引。
func (s *Service) Trigger(ctx context.Context, ticketID, actor string) (string, error) {
	return s.trigger(ctx, ticketID, "manual", actor, 0)
}

func (s *Service) trigger(ctx context.Context, ticketID, trigger, actor string, delay time.Duration) (string, error) {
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
	err = s.db.QueryRow(ctx, `
		INSERT INTO rca_finding (ticket_id, trigger, model, requested_by, status, not_before, started_at)
		VALUES ($1, $2, $3, $4, 'pending', $5, now()) RETURNING id::text`,
		ticketID, trigger, s.cfg.Model, actor, notBefore).Scan(&id)
	if err != nil {
		// 唯一索引冲突 = 已经有调查在排队或在跑。
		// 手动触发时把排队中的那条提升为立即，而不是干等它到期——
		// 值班人点「分析根因」就是在说「现在就要」。
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			if trigger == "manual" {
				var promoted string
				if e := s.db.QueryRow(ctx, `
					UPDATE rca_finding SET not_before = now(), trigger = 'manual', requested_by = $2
					WHERE ticket_id = $1 AND status = 'pending'
					RETURNING id::text`, ticketID, actor).Scan(&promoted); e == nil {
					return promoted, nil
				}
			}
			return "", ErrBusy
		}
		return "", err
	}
	return id, nil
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
	if _, err := s.db.Exec(ctx, `
		UPDATE rca_finding
		SET status = 'failed', error = 'rcad 重启，调查中断', finished_at = now()
		WHERE status = 'running' AND started_at < now() - interval '30 minutes'`); err != nil {
		logx.Error("清理中断的根因分析失败", "err", err)
	}

	logx.Infof("根因分析执行器已启动：模型 %s，排队延迟 %s，症状反推 %v",
		s.cfg.Model, s.cfg.Delay, s.cfg.MetricsURL != "" && s.cfg.RulesDir != "")

	go func() {
		// 启动先跑一轮：重启期间新建的单也要被补上
		s.enqueueNew(ctx)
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
			s.enqueueNew(ctx)
			s.runDue(ctx)
		}
	}()
}

// enqueueNew 给「还没有任何调查记录」的新工单排上自动调查。
//
// 不在建单路径里做：建单发生在 alertd 进程，那里不该懂 RCA 的策略
// （级别门槛、排队延迟、模型名）。放这里，改策略只动 rcad 一处，
// 也避免 alertd 因为 RCA 表不存在而建单失败。
//
// 只对「从没有过调查」的单入队：手动查过的单不再自动补一遍，
// 免得值班人刚看完结论又被一次自动重跑覆盖注意力。
func (s *Service) enqueueNew(ctx context.Context) {
	if !s.Enabled() {
		return
	}
	sevs := s.eligibleSeverities()
	if len(sevs) == 0 {
		return
	}
	tag, err := s.db.Exec(ctx, `
		INSERT INTO rca_finding (ticket_id, trigger, model, status, not_before, started_at)
		SELECT t.id, 'auto', $1, 'pending',
		       now() + CASE WHEN t.severity = 'S1' THEN interval '0'
		                    ELSE make_interval(secs => $2::double precision) END,
		       now()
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
	if s.cfg.MetricsURL == "" || s.cfg.RulesDir == "" {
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
		RETURNING id::text, ticket_id::text`)
	if err != nil {
		return
	}
	type job struct{ id, ticketID string }
	var jobs []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.id, &j.ticketID); err != nil {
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
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		s.ResolveSymptomStart(rctx, j.ticketID)
		cancel()
	}
}

// runDue 取出到期任务并执行。FOR UPDATE SKIP LOCKED 保证多副本不重复领取。
func (s *Service) runDue(ctx context.Context) {
	rows, err := s.db.Query(ctx, `
		WITH due AS (
			SELECT id FROM rca_finding
			WHERE status = 'pending' AND not_before <= now()
			ORDER BY not_before
			LIMIT 5
			FOR UPDATE SKIP LOCKED
		)
		UPDATE rca_finding f
		SET status = 'running', started_at = now()
		FROM due WHERE f.id = due.id
		RETURNING f.id::text, f.ticket_id::text`)
	if err != nil {
		logx.Error("领取待执行的根因分析失败", "err", err)
		return
	}
	type job struct{ id, ticketID string }
	var jobs []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.id, &j.ticketID); err != nil {
			logx.Error("读取待执行任务失败", "err", err)
			break
		}
		jobs = append(jobs, j)
	}
	rows.Close()
	for _, j := range jobs {
		go s.run(j.id, j.ticketID)
	}
}

// run 组装证据 → 调模型 → 落结果。全程不返回错误（失败写进记录）。
func (s *Service) run(findingID, ticketID string) {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Timeout+30*time.Second)
	defer cancel()
	started := time.Now()

	fail := func(msg string) {
		_, _ = s.db.Exec(ctx, `
			UPDATE rca_finding SET status='failed', error=$2, duration_ms=$3, finished_at=now()
			WHERE id=$1`, findingID, msg, time.Since(started).Milliseconds())
		// 失败也进时间线：否则用户只看到「调查中」一直不结束，不知道为什么
		_ = s.tickets.SystemEvent(ctx, ticketID, "rca_failed",
			"根因分析未完成："+truncate(msg, 120))
		logx.Infof("根因分析失败 ticket=%s finding=%s: %s", ticketID, findingID, msg)
	}

	ask, meta, alerts, err := s.buildAsk(ctx, ticketID)
	if err != nil {
		fail("组装证据失败：" + err.Error())
		return
	}
	// 冻结「这次结论基于哪几条告警」：即使模型调用失败也留档，
	// 复盘时能看到当时到底看到了多少证据。
	if snap, e := json.Marshal(alertSnapshotRows(alerts)); e == nil {
		_, _ = s.db.Exec(ctx, `UPDATE rca_finding SET alert_snapshot = $2 WHERE id = $1`, findingID, snap)
	}

	res, err := s.callHolmes(ctx, ask, meta)
	if err != nil && errors.Is(err, errToolMarkup) {
		// 两种方言成因不同，修法也不同：
		//  - tool_calls == 0：provider 格式漂移，本轮一个工具都没跑，重跑大概率正常；
		//  - tool_calls > 0：步数预算耗尽，最后一次响应还在请求工具，**重跑会原样
		//    再撞一次墙**，必须带历史让它收口——证据已在历史里，它只差写结论。
		// 只处理这一种错误：超时/连接失败重试只是白花时间。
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
	_, err = s.db.Exec(ctx, `
		UPDATE rca_finding
		SET status='done', analysis=$2, evidence=$3, duration_ms=$4, finished_at=now(), verdict=$5
		WHERE id=$1`, findingID, res.Analysis, evidence, time.Since(started).Milliseconds(), res.Verdict)
	if err != nil {
		logx.Errorf("保存根因分析结果失败 finding=%s: %v", findingID, err)
		return
	}

	body := fmt.Sprintf("根因分析完成（%s，%d 条工具调用，耗时 %.0fs）",
		s.cfg.Model, res.toolCallCount(), time.Since(started).Seconds())
	_ = s.tickets.SystemEvent(ctx, ticketID, "rca", body)
	logx.Infof("根因分析完成 ticket=%s finding=%s 耗时=%s", ticketID, findingID, time.Since(started))
}

// Accept 把某条候选根因采纳为工单的根因结论。
//
// 这是一个显式的人工动作：写 ticket.root_cause + 记事件。不做成「自动填」——
// 模型给的是线索，不是结论。
func (s *Service) Accept(ctx context.Context, ticketID, findingID, email, name string) error {
	f, err := s.get(ctx, findingID)
	if err != nil {
		return err
	}
	if f.TicketID != ticketID {
		return ErrNotFound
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
	if err := s.tickets.SetRootCause(ctx, ticketID, email, name,
		condenseAnalysis(f.Analysis, rootCauseChars)); err != nil {
		// 撤回占位，让用户可以重试
		_, _ = s.db.Exec(ctx, `UPDATE rca_finding SET accepted_by='', accepted_at=NULL WHERE id=$1`, findingID)
		return err
	}
	return nil
}

// ---------------------------------------------------------------- 规则缓存

// ruleCache 缓存告警规则（症状反推与手册匹配都要用）。
//
// 不每次现读：LoadRules 要读目录 + 解析全部 YAML，rcad 每 5 秒一轮，
// 每轮几十条告警再各读一遍纯属浪费。60 秒足够新规则生效。
type ruleCache struct {
	mu    sync.Mutex
	at    time.Time
	rules []alertengine.Rule
	err   error
}

func (s *Service) loadRules() ([]alertengine.Rule, error) {
	s.rules.mu.Lock()
	defer s.rules.mu.Unlock()
	if s.rules.rules != nil && time.Since(s.rules.at) < 60*time.Second {
		return s.rules.rules, s.rules.err
	}
	rules, err := alertengine.LoadRules(s.cfg.RulesDir)
	s.rules.at = time.Now()
	s.rules.err = err
	// 读失败保留上一份：配置笔误不该让整轮反推集体失效
	if err == nil || s.rules.rules == nil {
		s.rules.rules = rules
	}
	return s.rules.rules, s.rules.err
}
