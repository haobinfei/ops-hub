// Package core 是运维中枢的业务服务（模块化单体）。
//
// 工单/告警/资产各自一个子包，包之间只通过接口调用，
// 不跨包读表 —— 这样将来要拆进程时是搬运，不是重写。
//
// 认证：core 不自己管登录。它拿浏览器带来的会话 cookie 去问 authd「这是谁」，
// 结果缓存 30 秒（同一个会话的连续请求不打 authd）。授权在本进程内判定。
package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/iac/cloudauth"

	"github.com/haobinfei/ops-hub/internal/core/alertkind"
	"github.com/haobinfei/ops-hub/internal/core/audit"
	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/incident"
	"github.com/haobinfei/ops-hub/internal/core/notify"
	"github.com/haobinfei/ops-hub/internal/core/release"
	"github.com/haobinfei/ops-hub/internal/core/rules"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/iac"
	"github.com/haobinfei/ops-hub/internal/iac/artifact"
	"github.com/haobinfei/ops-hub/internal/model"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
	"github.com/haobinfei/ops-hub/internal/rca"
)

type Config struct {
	Addr    string
	AuthURL string // 如 http://ops-hub-auth.ops-hub.svc
	// 云凭据（与 runner 共用同一个 OIDC 客户端），只用于清单采集。
	OIDCTokenURL     string
	OIDCClientID     string
	OIDCClientSecret string
	OIDCProviderARN  string
	// GitToken 用于扫描仓库（GitLab PRIVATE-TOKEN），只读。
	GitToken string

	// ScanToken 是定时漂移扫描的共享令牌（CronJob 没有登录态）。
	// 为空时扫描接口直接 503，而不是默默放行。
	ScanToken string

	// TeamlessAlerts 表示「告警层没有团队」：所有告警进同一个运维值班面，
	// 不看 team_name 过滤。默认 false —— 打开它会让跨团队合并成为可能，
	// 代价是失去 team 这层业务隔离，所以必须配合依赖证据门使用。
	TeamlessAlerts bool

	// 通知渠道。全部留空时只记日志（本地开发与灰度期不打扰人）。
	//
	// 一线与研发是两个群：升级通知发进运维群的话，研发根本看不到 ——
	// 那"上升研发"这件事就没发生。Dev 留空时退化到 Oncall（至少不丢消息），
	// 但那只是兜底，不该当常态用。
	FeishuOncallWebhook string // 一线运维值班群
	FeishuDevWebhook    string // 研发群（升级用）
	FeishuSecret        string // 机器人开启签名校验时的密钥
	SMTPHost            string
	SMTPPort            int
	SMTPUser            string
	SMTPPass            string
	SMTPFrom            string
	SMTPStartTLS        bool
	// NotifyLogOnly 为 true 时所有渠道只记日志、不真发。
	NotifyLogOnly bool
	// NotifyOncall 是一线值班的 IM 群地址（研发升级走 FeishuWebhook 之外的群）。
	NotifyBaseURL string // 拼故障实例链接用，如 https://ops.example.com

	// 发布域（PRD 07 v0.13 / ADR 0006）：仓库凭据的加密主密钥（32 字节 base64）
	// 与版本号。主密钥只从 env 注入（ops-hub-secret），**不进库、不进页面**；
	// 为空时不阻断启动，只禁用「明文加密入库」路径（只能填环境变量引用）。
	ReleaseSecretKey        string
	ReleaseSecretKeyVersion int
	// Argo CD：读 token（状态轮询）+ 写 token（仅 sync）；URL 为空时相关动作返回「未配置」。
	ArgoCDURL       string
	ArgoCDToken     string
	ArgoCDSyncToken string
	// GitOpsCommitter 是 git commit 的 committer 身份，形如 "ops-hub <release-bot@ss-vip.cn>"。
	GitOpsCommitter string
	// HelmRepoURL 是版本发现器读的 helm 仓库地址（Nexus，匿名；为空时 refresh 返回 503）。
	HelmRepoURL string
	// 版本发现器的 git / image 源凭据（可选，空则匿名）与周期（默认 5m）。
	// image 源：Token 是静态 Bearer；Username/Password 走 Basic → token 服务（ACR 需要后者）。
	ReleaseGitHubToken      string
	ReleaseRegistryToken    string
	ReleaseRegistryUsername string
	ReleaseRegistryPassword string
	ReleaseScanInterval     time.Duration
	// 发布域平台固定 key（v0.14）：应用未填凭据时的兜底，等价 PRD 的「平台级 git 凭据」。
	// SSH 用 RELEASE_GITOPS_SSH_KEY（gitops 仓写 deploy key）；HTTPS 用 RELEASE_GITOPS_TOKEN。
	ReleaseGitopsSSHKey string
	ReleaseGitopsToken  string
}

type Server struct {
	cfg         Config
	tickets     *ticket.Store
	vm          *vmClient
	gl          *gitlabClient
	effiProject string
	dCache      deliveryCache
	aMetrics    alertMetricsCache
	audit       *audit.Recorder
	authz       *authz.Engine
	groups      *authz.Store
	rules       *rules.Store
	ruleCatalog *rules.Catalog
	incidents   *incident.Store
	notifier    *notify.Dispatcher
	// 通知接收地址（一线 / 研发两个群），由配置注入，供 dispatchNotify 用。
	oncallWebhook string
	devWebhook    string
	rca           *rca.Service
	// model 是「模型建议」域（PRD 05 #18 / US-801~809）。
	// 与 rca 分开：那个跑**调查**（多轮带工具、几分钟），这个出**建议**
	// （一次问答、十几秒）。两者失败模式与成本完全不同，不该共命运。
	model     *model.Service
	iac       *iac.Store
	exchange  *cloudauth.Exchange
	exOnce    sync.Once
	artifacts artifact.Store
	mux       *http.ServeMux
	db        *pgxpool.Pool
	cache     *identityCache
	// agentNonces 防重放。进程内状态 —— 多副本时要换成共享存储，
	// 否则请求落到另一个副本就查不到重复。
	agentNonces *nonceCache
	// 发布域：存储接口（测试注入 fake）、主密钥、单号生成器（测试注入确定性单号）、仓库读取。
	nfIdent             *netflowIdentity // 四元组拓扑的身份快照（VM kube-state-metrics）
	relStore            releaseStore
	relKey              *release.MasterKey
	nextOrderID         func() string
	repoSource          release.RepoSource
	helmFetcher         release.HelmIndexFetcher
	gitTagFetcher       release.GitTagFetcher
	imageTagFetcher     release.ImageTagFetcher
	releaseScanInterval time.Duration
	// 执行器依赖（测试注入 fake）与时序（测试调小；正常值见 release_exec.go 默认）
	gitWriter              release.GitWriter
	argoClient             release.ArgoClient
	argoPoll               time.Duration
	releaseConvergeTimeout time.Duration
	releaseObserveWindow   time.Duration
	now                    func() time.Time
	// releaseWG 跟踪发布执行段的后台 goroutine（start/release/retry/rollback 的等收敛段）；
	// 测试用它等收尾，生产不读。
	releaseWG sync.WaitGroup
}

func New(cfg Config, pool *pgxpool.Pool) (*Server, error) {
	as := authz.NewStore(pool)
	engine, err := authz.NewEngine(as)
	if err != nil {
		return nil, err
	}
	auditRec := audit.New(pool)
	ruleStore := rules.NewStore(pool, auditRec)
	ruleCatalog := rules.NewCatalog(ruleStore)
	// 归属判定（方案 B）：默认开启；INCIDENTS_ENABLED=false 时回到旧的
	// findHost 路径 —— 灰度期间发现合并有问题，改环境变量重启即可回退。
	//
	// 事件窗从 alertkind 注入（US-503）：窗口只能有一处定义，incident 包
	// 保持可单测、可回放，所以由这里把常量喂过去。
	incStore := incident.NewStore(pool, ruleCatalog).
		WithEventWindow(alertkind.EventWindow)
	tsBuilder := ticket.NewStore(pool).WithRules(ruleCatalog).WithSilences(ticket.NewSilenceResolver(pool))
	if envOr("INCIDENTS_ENABLED", "true") != "false" {
		tsBuilder = tsBuilder.WithIncidents(incidentAdapter{incStore})
	}
	// 告警层无团队：与证据门同时开才有意义（没有隔离就得有依赖证据）
	tsBuilder = tsBuilder.WithTeamlessAlerts(cfg.TeamlessAlerts)
	ts := tsBuilder
	s := &Server{
		cfg:         cfg,
		tickets:     ts,
		vm:          newVMClient(os.Getenv("VICTORIAMETRICS_URL")),
		gl:          newGitlabClient(os.Getenv("GITLAB_URL"), os.Getenv("GITLAB_TOKEN")),
		effiProject: envOr("EFFI_PROJECT_ID", "9"),
		audit:       auditRec,
		authz:       engine,
		groups:      as,
		rules:       ruleStore,
		ruleCatalog: ruleCatalog,
		incidents:   incStore,
		rca:         rca.New(pool, ts, rcaConfig(ruleCatalog)),
		// 模型建议：生成器不可用时（HOLMES_URL 空）传 nil，
		// Service.CanGenerate() 为 false，页面把生成按钮置灰并说明原因。
		// **列表与采纳不受影响** —— 已生成的建议还等着人看。
		model:         model.New(pool, newModelGenerator()),
		iac:           iac.NewStore(pool),
		artifacts:     openArtifacts(),
		mux:           http.NewServeMux(),
		db:            pool,
		cache:         newIdentityCache(30 * time.Second),
		agentNonces:   newNonceCache(),
		relStore:      release.NewStore(pool),
		nextOrderID:   defaultOrderID,
		repoSource:    &release.GitRepoSource{},
		helmFetcher:   &release.HTTPHelmIndexFetcher{},
		gitTagFetcher: &release.GitCLITagFetcher{Token: cfg.ReleaseGitHubToken},
		imageTagFetcher: &release.HTTPRegistryTagFetcher{
			Token:    cfg.ReleaseRegistryToken,
			Username: cfg.ReleaseRegistryUsername,
			Password: cfg.ReleaseRegistryPassword,
		},
		releaseScanInterval: cfg.ReleaseScanInterval,
		now:                 time.Now,
	}
	cname, cemail := parseCommitter(cfg.GitOpsCommitter)
	s.gitWriter = &release.GitCLIWriter{CommitterName: cname, CommitterEmail: cemail}
	if cfg.ArgoCDURL != "" {
		s.argoClient = &release.HTTPArgoClient{
			BaseURL:   cfg.ArgoCDURL,
			ReadToken: cfg.ArgoCDToken,
			SyncToken: cfg.ArgoCDSyncToken,
		}
	}
	// 发布域主密钥：缺失/格式不对都不阻断启动（v0.10 降级），只是「明文加密入库」不可用。
	if mk, err := release.ParseMasterKey(cfg.ReleaseSecretKey, cfg.ReleaseSecretKeyVersion); err == nil {
		s.relKey = mk
	} else if !errors.Is(err, release.ErrMasterKeyMissing) {
		logx.Error("RELEASE_SECRET_KEY 格式不对：凭据加密入库不可用（只能填环境变量引用）", "err", err)
	}
	// 依赖证据门：用 core 自己的查询能力实现 —— 依赖表在 core 库里。
	s.incidents.WithGate(depLookup{s})
	// 排斥门：拆分过的单不再并回原实例（US-105）。查的是 core_merge_feedback，
	// 同样在 core 库里 —— **接线必须在建 Server 之后立刻做**，
	// 否则第一条告警进来时引擎已经判过一次了（纯函数写了没接线的老毛病）。
	s.incidents.WithRepel(s)
	// 归属回调 → 通知（只对新建的实例叫人）
	s.tickets.WithIncidentHook(s.onIncidentEvent)

	// 通知分发：渠道全留空时只记日志（本地/灰度期不打扰人）
	// 研发群留空时退化到运维群：至少不丢消息，但这是兜底不是常态 ——
	// "上升研发"却发进运维群，等于这次升级没发生。
	s.oncallWebhook = cfg.FeishuOncallWebhook
	s.devWebhook = cfg.FeishuDevWebhook
	if s.devWebhook == "" {
		s.devWebhook = s.oncallWebhook
	}
	s.notifier = &notify.Dispatcher{
		Sender: &notify.MultiSender{
			IM: &notify.FeishuSender{
				Webhook: cfg.FeishuOncallWebhook,
				Secret:  cfg.FeishuSecret,
			},
			Email: &notify.EmailSender{
				Host: cfg.SMTPHost, Port: cfg.SMTPPort,
				User: cfg.SMTPUser, Pass: cfg.SMTPPass,
				From: cfg.SMTPFrom, StartTLS: cfg.SMTPStartTLS,
				LogOnly: cfg.NotifyLogOnly,
			},
		},
		Dedup:           pgDedup{s},
		PhoneOnlyOncall: true,
	}
	s.routes()
	return s, nil
}

// Handler 返回带请求级日志的入口。所有 HTTP 请求都从这里进，
// 保证下游日志能带上 request_id（见 middleware.go）。
func (s *Server) Handler() http.Handler { return withRequestLog(s.mux) }

// Start 启动后台任务（租约回收、过期待办回收）。ctx 取消即停止。
func (s *Server) Start(ctx context.Context) {
	s.startReaper(ctx)
	s.startIncidentExpire(ctx)
	s.startFactEndSweep(ctx)
	s.startScopeUpdateSweep(ctx)
	s.startDepCollect(ctx)
	s.startEscalationSweep(ctx)
	s.startQualityAlertSweep(ctx)
	s.startRemediationNotifySweep(ctx)
	s.startOrphanAbsorb(ctx)
	s.startReleaseScan(ctx)
	s.startReleaseStaleSweep(ctx)
	s.startNetflowPrune(ctx)
	s.startNetflowIdentity(ctx)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	s.mux.HandleFunc("GET /api/v1/audit", s.handleAudit)
	s.mux.HandleFunc("GET /api/v1/overview", s.handleOverview)
	s.mux.HandleFunc("GET /api/v1/tickets", s.handleListTickets)
	s.mux.HandleFunc("GET /api/v1/tickets/{id}", s.handleGetTicket)
	s.mux.HandleFunc("POST /api/v1/tickets", s.handleCreateTicket)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/claim", s.handleClaimTicket)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/assign", s.handleAssignTicket)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/ack", s.handleAcknowledgeTicket)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/reopen", s.handleReopenTicket)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/resolve", s.handleResolveTicket)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/close", s.handleCloseTicket)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/comments", s.handleCommentTicket)
	// 申请接手（US-302）：与 /claim 分开 —— 它不改状态、不停升级倒计时。
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/claim-request", s.handleClaimRequestTicket)
	s.mux.HandleFunc("GET /api/v1/tickets/{id}/events", s.handleTicketEvents)
	// 根因分析：读/触发/采纳。执行在 rcad，这里只做短动作。
	s.mux.HandleFunc("GET /api/v1/tickets/{id}/rca", s.handleListRCA)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/rca", s.handleTriggerRCA)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/rca/{fid}/accept", s.handleAcceptRCA)
	// 自愈审批：批准（派作业）与拒绝。执行在 rcad，这里只做「人按下按钮」那一下。
	// 需要 rca:analyze + job:execute 两级（理由见 rca_remediate.go 的头注释）。
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/rca/{fid}/remediate", s.handleRemediateRCA)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/rca/{fid}/reject", s.handleRejectRemediate)
	s.mux.HandleFunc("GET /api/v1/alerts", s.handleListAlerts)
	s.mux.HandleFunc("GET /api/v1/silences", s.handleListSilences)
	s.mux.HandleFunc("POST /api/v1/silences", s.handleCreateSilence)
	s.mux.HandleFunc("DELETE /api/v1/silences/{id}", s.handleDeleteSilence)
	s.mux.HandleFunc("GET /api/v1/alerts/rules", s.handleAlertRules)
	s.mux.HandleFunc("GET /api/v1/alerts/metrics", s.handleAlertMetrics)
	// 分诊与升级策略：页面可配（升级时长/渠道），重启分档与冷却期只读
	s.mux.HandleFunc("GET /api/v1/alert-policies", s.handleGetAlertPolicies)
	s.mux.HandleFunc("PUT /api/v1/alert-policies", s.handlePutAlertPolicies)
	// 数据质量阈值告警（US-205）：阈值/样本门/冷却期可配，另附当前判定结论。
	// 与升级策略分开的理由见 quality_alert_api.go 的头注释。
	s.mux.HandleFunc("GET /api/v1/quality-alerts", s.handleGetQualityPolicies)
	s.mux.HandleFunc("PUT /api/v1/quality-alerts", s.handlePutQualityPolicies)
	// 值班表（PRD 02 · E3 / #7）：谁在 now 值班、按班次维护
	s.mux.HandleFunc("GET /api/v1/oncall-shifts", s.handleListOncallShifts)
	s.mux.HandleFunc("POST /api/v1/oncall-shifts", s.handleCreateOncallShift)
	s.mux.HandleFunc("DELETE /api/v1/oncall-shifts/{id}", s.handleDeleteOncallShift)
	// 轮换规则（#7 后半）：写一条规则，平台按固定间隔把班次铺出来。
	// 保存时**同一个事务里铺一次班** —— 规则配好了但班次没铺出来的话，
	// 页面显示成功、通知却永远叫不到人（原因与症状离得很远）。
	s.mux.HandleFunc("GET /api/v1/oncall-rosters", s.handleListOncallRosters)
	s.mux.HandleFunc("POST /api/v1/oncall-rosters", s.handleUpsertOncallRoster)
	s.mux.HandleFunc("POST /api/v1/oncall-rosters/{id}/apply", s.handleApplyOncallRoster)
	s.mux.HandleFunc("DELETE /api/v1/oncall-rosters/{id}", s.handleDeleteOncallRoster)
	// 故障实例（方案 B）：只读，供工单页显示"这次故障还有哪些单"
	s.mux.HandleFunc("GET /api/v1/incidents", s.handleListIncidents)
	s.mux.HandleFunc("GET /api/v1/incidents/{id}", s.handleGetIncident)
	// 实例级一次确认接手整组（ADR 0002 Q6）
	s.mux.HandleFunc("POST /api/v1/incidents/{id}/ack", s.handleAcknowledgeIncident)
	// 实例级根因分析（ADR 0002 Q6 第三条）：一次调查覆盖整组，入口挂在实例上
	s.mux.HandleFunc("GET /api/v1/incidents/{id}/rca", s.handleListIncidentRCA)
	s.mux.HandleFunc("POST /api/v1/incidents/{id}/rca", s.handleTriggerIncidentRCA)
	s.mux.HandleFunc("POST /api/v1/incidents/{id}/rca/{fid}/accept", s.handleAcceptIncidentRCA)
	// 实例级自愈审批（ADR 0002 Q6 自愈整组化）：提案覆盖整组，入口挂实例上；
	// 结算写回整组（root_cause / resolve / 提级 / 时间线）。与工单入口同档两级权限。
	s.mux.HandleFunc("POST /api/v1/incidents/{id}/rca/{fid}/remediate", s.handleIncidentRemediateRCA)
	s.mux.HandleFunc("POST /api/v1/incidents/{id}/rca/{fid}/reject", s.handleIncidentRejectRemediate)
	// 订阅视图（US-301）：研发只读"我团队名下的 app 受影响的故障"。
	// 与上面的 /incidents 是两个视角：那个给值班（全量 + 该先看哪个），
	// 这个给研发（只我的 + 只读）。刻意分开，避免一个接口同时服务两种权限档。
	s.mux.HandleFunc("GET /api/v1/my-incidents", s.handleMyIncidents)
	// 人工反馈与拆分（US-702 / US-105）：标记「并错了 / 不该抑制」、把单拆出实例
	s.mux.HandleFunc("GET /api/v1/merge-feedback", s.handleListFeedback)
	s.mux.HandleFunc("POST /api/v1/merge-feedback", s.handleCreateFeedback)
	s.mux.HandleFunc("DELETE /api/v1/merge-feedback/{id}", s.handleRevokeFeedback)
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/split", s.handleSplitTicket)
	// 并回：拆分是可逆的。没有它，拆分是个"点了就没法回头"的按钮，
	// 人不敢用 —— 而敢随手纠正引擎正是 US-105 的目的（见 PlanMergeBack）。
	s.mux.HandleFunc("POST /api/v1/tickets/{id}/merge-back", s.handleMergeBackTicket)
	// 应用依赖：合并证据门的可见化（采集自 pg_stat_activity 等）
	s.mux.HandleFunc("GET /api/v1/assets/dependencies", s.handleListDependencies)
	// 通知模板预览：配置阶段就能看到飞书卡片与邮件长什么样
	s.mux.HandleFunc("GET /api/v1/notify/preview", s.handleNotifyPreview)
	s.mux.HandleFunc("GET /api/v1/assets", s.handleListAssets)
	s.mux.HandleFunc("GET /api/v1/assets/middleware", s.handleListMiddleware)
	s.mux.HandleFunc("GET /api/v1/assets/nodes", s.handleListNodes)
	s.mux.HandleFunc("GET /api/v1/assets/owners", s.handleListOwners)
	s.mux.HandleFunc("GET /api/v1/assets/idcs", s.handleListIDCs)
	s.mux.HandleFunc("PUT /api/v1/assets/idcs/{name}", s.handleUpsertIDC)
	s.mux.HandleFunc("DELETE /api/v1/assets/idcs/{name}", s.handleDeleteIDC)
	s.mux.HandleFunc("PUT /api/v1/assets/servers/{hostname}", s.handleUpsertServer)
	s.mux.HandleFunc("DELETE /api/v1/assets/servers/{hostname}", s.handleDeleteServer)

	// agent 注册（token 认证，不走用户会话）；列表与删除走正常权限
	s.mux.HandleFunc("POST /api/v1/agents/register", s.handleAgentRegister)
	s.mux.HandleFunc("GET /api/v1/agents", s.handleListAgents)
	s.mux.HandleFunc("GET /api/v1/agents/install-command", s.handleAgentInstallCommand)
	s.mux.HandleFunc("DELETE /api/v1/agents/{hostname}", s.handleDeleteAgent)

	// agent 下发通道：全部出站，用每机 HMAC 凭据（enroll 除外，它用加入令牌换凭据）
	s.mux.HandleFunc("POST /api/v1/agent/enroll", s.handleAgentEnroll)
	s.mux.HandleFunc("POST /api/v1/agent/heartbeat", s.handleAgentHeartbeat)
	s.mux.HandleFunc("POST /api/v1/agent/poll", s.handleAgentPoll)
	s.mux.HandleFunc("POST /api/v1/agent/tasks/{id}/log", s.handleAgentTaskLog)
	s.mux.HandleFunc("POST /api/v1/agent/tasks/{id}/finish", s.handleAgentTaskFinish)
	// 节点四元组上报（ADR 0010），最小只读查询与业务拓扑聚合
	s.mux.HandleFunc("POST /api/v1/agent/netflows", s.handleAgentNetflows)
	s.mux.HandleFunc("GET /api/v1/netflows", s.handleListNetflows)
	s.mux.HandleFunc("GET /api/v1/netflow-topology", s.handleNetflowTopology)

	// 作业域
	s.mux.HandleFunc("GET /api/v1/jobs", s.handleListJobs)
	s.mux.HandleFunc("GET /api/v1/jobs/templates", s.handleListTemplates)
	s.mux.HandleFunc("POST /api/v1/jobs/templates", s.handleCreateTemplate)
	s.mux.HandleFunc("PATCH /api/v1/jobs/templates/{id}", s.handlePatchTemplate)
	s.mux.HandleFunc("POST /api/v1/jobs", s.handleCreateJob)
	s.mux.HandleFunc("GET /api/v1/jobs/{id}", s.handleGetJob)
	s.mux.HandleFunc("GET /api/v1/jobs/{id}/logs", s.handleJobLogs)
	s.mux.HandleFunc("POST /api/v1/jobs/{id}/cancel", s.handleCancelJob)
	s.mux.HandleFunc("GET /api/v1/effi/apps", s.handleEffiApps)
	s.mux.HandleFunc("GET /api/v1/effi/delivery", s.handleEffiDelivery)
	s.mux.HandleFunc("GET /api/v1/me", s.handleMe)
	s.mux.HandleFunc("GET /api/v1/access", s.handleAccess)
	s.mux.HandleFunc("GET /api/v1/users/search", s.handleFindUsers)
	s.mux.HandleFunc("GET /api/v1/users", s.handleProxyUsers)
	s.mux.HandleFunc("POST /api/v1/users", s.handleProxyUsers)
	s.mux.HandleFunc("PATCH /api/v1/users/{id}", s.handleProxyUsers)
	s.mux.HandleFunc("POST /api/v1/users/{id}/password", s.handleProxyUsers)
	s.mux.HandleFunc("GET /api/v1/teams", s.handleListTeams)
	s.mux.HandleFunc("POST /api/v1/teams/{id}/members", s.handleAddTeamMember)
	s.mux.HandleFunc("DELETE /api/v1/teams/{id}/members/{user_id}", s.handleRemoveTeamMember)

	// 规则中心（ADR 0003）：/api/v1/rules 系列。读要 alert:read，写要 alert:write。
	s.registerRuleRoutes()

	// 配置管理页（PRD 05 #17 / M6）：排查手册 / 维度回退链。
	// 读只要求登录（页面要渲染），写要求 iam:manage —— 与规则中心同档。
	s.mux.HandleFunc("GET /api/v1/config/playbooks", s.handleListPlaybooks)
	s.mux.HandleFunc("PUT /api/v1/config/playbooks", s.handleSavePlaybook)
	s.mux.HandleFunc("DELETE /api/v1/config/playbooks/{name}", s.handleDeletePlaybook)
	s.mux.HandleFunc("GET /api/v1/config/dimensions", s.handleListDimensions)
	// 根因调查运行期配置（断点续跑参数）：读登录、写 iam:manage
	s.mux.HandleFunc("GET /api/v1/config/rca", s.handleGetRuntimeConfig)
	s.mux.HandleFunc("PUT /api/v1/config/rca", s.handleSaveRuntimeConfig)
	// 节点四元组采集全局开关（ADR 0010）：读登录、写 iam:manage，心跳下发给 agent
	s.mux.HandleFunc("GET /api/v1/config/netflow", s.handleGetNetflowConfig)
	s.mux.HandleFunc("PUT /api/v1/config/netflow", s.handleSaveNetflowConfig)

	// 模型建议域已下线（ADR 0005）：前端入口与页面已删除，历史数据保留。
	// GET 只读接口仍可查看历史建议 / 离线评估集；所有写入口统一返回 410，
	// 文案只在 model_offline.go 一处定义，后续重开时替换这里的路由映射即可。
	s.mux.HandleFunc("GET /api/v1/model/suggestions", s.handleListSuggestions)
	s.mux.HandleFunc("GET /api/v1/model/eval-cases", s.handleListEvalCases)
	s.mux.HandleFunc("POST /api/v1/model/suggestions/{id}/accept", s.handleModelDomainGone)
	s.mux.HandleFunc("POST /api/v1/model/suggestions/{id}/reject", s.handleModelDomainGone)
	s.mux.HandleFunc("POST /api/v1/model/generate", s.handleModelDomainGone)
	s.mux.HandleFunc("POST /api/v1/model/eval-cases/seed", s.handleModelDomainGone)
	s.mux.HandleFunc("PUT /api/v1/model/eval-cases/{ticketID}", s.handleModelDomainGone)

	s.mux.HandleFunc("POST /api/v1/teams", s.handleCreateTeam)
	s.mux.HandleFunc("POST /api/v1/teams/{id}/namespaces", s.handleAttachNamespace)
	s.mux.HandleFunc("DELETE /api/v1/teams/{id}/namespaces/{cluster}/{ns}", s.handleDetachNamespace)
	s.mux.HandleFunc("POST /api/v1/role-bindings", s.handleAddBinding)
	s.mux.HandleFunc("DELETE /api/v1/role-bindings/{id}", s.handleDeleteBinding)

	// 基础设施域（Terraform）。注意 apply 不是独立接口：它必须引用一条 plan run。
	s.mux.HandleFunc("GET /api/v1/iac/accounts", s.handleIACAccounts)
	s.mux.HandleFunc("POST /api/v1/iac/accounts", s.handleIACAccounts)
	s.mux.HandleFunc("GET /api/v1/iac/workspaces", s.handleIACWorkspaces)
	s.mux.HandleFunc("POST /api/v1/iac/workspaces", s.handleIACWorkspaces)
	s.mux.HandleFunc("PATCH /api/v1/iac/workspaces/{id}", s.handleIACPatchWorkspace)
	s.mux.HandleFunc("GET /api/v1/iac/runs", s.handleIACRuns)
	s.mux.HandleFunc("POST /api/v1/iac/runs", s.handleIACRuns)
	s.mux.HandleFunc("GET /api/v1/iac/runs/{id}", s.handleIACRun)
	s.mux.HandleFunc("GET /api/v1/iac/runs/{id}/logs", s.handleIACRunLogs)
	s.mux.HandleFunc("POST /api/v1/iac/runs/{id}/cancel", s.handleIACCancelRun)
	s.mux.HandleFunc("GET /api/v1/iac/resources", s.handleIACResources)
	s.mux.HandleFunc("GET /api/v1/iac/drift", s.handleIACDrift)
	// 定时任务入口：不经过登录态，靠共享令牌
	s.mux.HandleFunc("POST /api/v1/iac/drift/scan", s.handleIACDriftScan)
	s.mux.HandleFunc("POST /api/v1/iac/drift/check", s.handleIACDriftCheck)
	s.mux.HandleFunc("POST /api/v1/iac/discover", s.handleIACDiscover)
	s.mux.HandleFunc("POST /api/v1/iac/repairs", s.handleIACRepairs)
	s.mux.HandleFunc("GET /api/v1/iac/inventory", s.handleIACInventory)
	s.mux.HandleFunc("POST /api/v1/iac/inventory/sync", s.handleIACInventory)
	s.mux.HandleFunc("GET /api/v1/iac/inventory/catalog", s.handleIACInventoryCatalog)
	s.mux.HandleFunc("GET /api/v1/iac/topology", s.handleIACTopology)
	s.mux.HandleFunc("PATCH /api/v1/iac/accounts/{id}", s.handleIACPatchAccount)

	// 发布域（PRD 07 v0.13 / ADR 0006-0007）。slice 2：发布应用 CRUD + 凭据 + 发布单读写/跃迁。
	s.mux.HandleFunc("GET /api/v1/release-apps", s.handleListReleaseApps)
	s.mux.HandleFunc("POST /api/v1/release-apps", s.handleCreateReleaseApp)
	s.mux.HandleFunc("GET /api/v1/release-apps/{id}", s.handleGetReleaseApp)
	s.mux.HandleFunc("PUT /api/v1/release-apps/{id}", s.handleUpdateReleaseApp)
	s.mux.HandleFunc("DELETE /api/v1/release-apps/{id}", s.handleArchiveReleaseApp)
	s.mux.HandleFunc("PUT /api/v1/release-apps/{id}/credential", s.handlePutReleaseCredential)
	s.mux.HandleFunc("GET /api/v1/releases", s.handleListReleases)
	s.mux.HandleFunc("POST /api/v1/releases", s.handleCreateRelease)
	s.mux.HandleFunc("GET /api/v1/releases/{id}", s.handleGetRelease)
	s.mux.HandleFunc("GET /api/v1/releases/{id}/events", s.handleReleaseEvents)
	s.mux.HandleFunc("POST /api/v1/releases/{id}/submit", s.handleReleaseAction(release.ActionSubmit))
	s.mux.HandleFunc("POST /api/v1/releases/{id}/approve", s.handleReleaseAction(release.ActionApprove))
	s.mux.HandleFunc("POST /api/v1/releases/{id}/reject", s.handleReleaseAction(release.ActionReject))
	s.mux.HandleFunc("POST /api/v1/releases/{id}/cancel", s.handleReleaseAction(release.ActionCancel))
	// slice 3：连接仓库（repo-files）/ 读组件（scan）/ 落地检查（check）/ 可用版本（delivery/versions）
	s.mux.HandleFunc("POST /api/v1/release-apps/repo-files", s.handleReleaseRepoFiles)
	s.mux.HandleFunc("POST /api/v1/release-apps/scan", s.handleReleaseScan)
	s.mux.HandleFunc("POST /api/v1/release-apps/check", s.handleCheckReleaseApp)
	s.mux.HandleFunc("GET /api/v1/delivery/versions", s.handleListDeliveryVersions)
	s.mux.HandleFunc("GET /api/v1/delivery/sides", s.handleDeliverySides)
	s.mux.HandleFunc("POST /api/v1/delivery/versions/refresh", s.handleRefreshDeliveryVersions)
	// Argo CD Application 列表（向导「绑定 Argo CD 应用」下拉；不再手填猜名）
	s.mux.HandleFunc("GET /api/v1/delivery/argo-apps", s.handleListArgoApps)
	// slice 4b：执行器动作（一次 commit 写两侧 key + 两次 sync、回滚、重试、重判）
	s.mux.HandleFunc("POST /api/v1/releases/{id}/start", s.handleReleaseStart)
	s.mux.HandleFunc("POST /api/v1/releases/{id}/release", s.handleReleaseRelease)
	s.mux.HandleFunc("POST /api/v1/releases/{id}/rollback", s.handleReleaseRollback)
	s.mux.HandleFunc("POST /api/v1/releases/{id}/retry", s.handleReleaseRetry)
	s.mux.HandleFunc("POST /api/v1/releases/{id}/judge", s.handleReleaseJudge)
}

// openArtifacts 打开日志/plan 存储。cored 只读它，写由 tfrun 负责。
// 配置缺失时返回 nil：日志接口会如实报「未配置」，而不是让整个 cored 起不来。
func openArtifacts() artifact.Store {
	st, err := artifact.Open(artifact.Config{
		Dir:       envOr("ARTIFACT_DIR", "/var/lib/ops-hub/tf"),
		Endpoint:  os.Getenv("ARTIFACT_S3_ENDPOINT"),
		Bucket:    os.Getenv("ARTIFACT_S3_BUCKET"),
		AccessKey: os.Getenv("ARTIFACT_S3_ACCESS_KEY"),
		SecretKey: os.Getenv("ARTIFACT_S3_SECRET_KEY"),
		UseSSL:    os.Getenv("ARTIFACT_S3_USE_SSL") == "true",
		Region:    os.Getenv("ARTIFACT_S3_REGION"),
	})
	if err != nil {
		logx.Error("日志存储不可用（日志页将显示为空）", "err", err)
		return nil
	}
	return st
}

// ---------- 身份 ----------

// Identity 只回答「你是谁」。能不能做什么由 authz.Engine 按绑定算，
// 不采信 authd 下发的占位 caps —— 一份真相源，避免两边各说各话。
type Identity struct {
	ID     string        `json:"id"`
	Email  string        `json:"email"`
	Name   string        `json:"name"`
	Role   string        `json:"role"`
	Groups []string      `json:"groups"` // 我所属的团队名（group_members），与「有权限看」正交
	Caps   []string      `json:"caps"`   // 全局能力（Resolve 的结果）
	Scopes []authz.Scope `json:"scopes"` // 按团队细分的能力
}

func (i *Identity) Can(cap string) bool {
	if cap == "" {
		return true
	}
	for _, c := range i.Caps {
		if c == authz.Wildcard || c == cap {
			return true
		}
	}
	return false
}

// DisplayName 优先显示姓名，没有则用邮箱 —— 执行记录里要能认出「谁发的」。
func (i *Identity) DisplayName() string {
	if n := strings.TrimSpace(i.Name); n != "" {
		return n
	}
	return i.Email
}

// subject 是给 authz 用的主体标识
func (i *Identity) subject() authz.Subject {
	return authz.Subject{Type: "user", ID: i.ID}
}

type cacheEntry struct {
	id  *Identity
	exp time.Time
}

type identityCache struct {
	mu  sync.RWMutex
	ttl time.Duration
	m   map[string]cacheEntry
}

func newIdentityCache(ttl time.Duration) *identityCache {
	return &identityCache{ttl: ttl, m: map[string]cacheEntry{}}
}

func (c *identityCache) get(key string) (*Identity, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.m[key]
	if !ok || time.Now().After(e.exp) {
		return nil, false
	}
	return e.id, true
}

func (c *identityCache) put(key string, id *Identity) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) > 4096 { // 简单的容量保护
		c.m = map[string]cacheEntry{}
	}
	c.m[key] = cacheEntry{id: id, exp: time.Now().Add(c.ttl)}
}

// identity 用请求里的 cookie 去 authd 换身份。没有会话返回 (nil, nil)。
func (s *Server) identity(r *http.Request) (*Identity, error) {
	cookie, err := r.Cookie("opshub_sid")
	if err != nil || cookie.Value == "" {
		return nil, nil
	}
	sum := sha256.Sum256([]byte(cookie.Value))
	key := string(sum[:])

	if id, ok := s.cache.get(key); ok {
		return id, nil
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, s.cfg.AuthURL+"/api/v1/auth/me", nil)
	if err != nil {
		return nil, err
	}
	req.AddCookie(cookie)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, errors.New("authd 返回 " + resp.Status + ": " + string(b))
	}

	var payload struct {
		User struct {
			ID     string   `json:"id"`
			Email  string   `json:"email"`
			Name   string   `json:"name"`
			Role   string   `json:"role"`
			Groups []string `json:"groups"`
		} `json:"user"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	id := &Identity{
		ID: payload.User.ID, Email: payload.User.Email,
		Name: payload.User.Name, Role: payload.User.Role,
		Groups: payload.User.Groups,
	}
	// 能力从绑定算，不取 authd 的值
	caps, scopes, err := s.authz.Resolve(r.Context(), id.subject())
	if err != nil {
		return nil, err
	}
	id.Caps, id.Scopes = caps, scopes
	s.cache.put(key, id)
	return id, nil
}

// requireIdentity 包一层：未登录 401，回调拿到身份。
func (s *Server) requireIdentity(next func(http.ResponseWriter, *http.Request, *Identity)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := s.identity(r)
		if err != nil {
			logx.Ctx(r.Context()).Error("解析身份失败", "err", err)
			writeErr(w, http.StatusBadGateway, "认证服务不可用")
			return
		}
		if id == nil {
			writeErr(w, http.StatusUnauthorized, "未登录")
			return
		}
		next(w, r, id)
	}
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can("audit:read") {
			writeErr(w, http.StatusForbidden, "缺少能力 audit:read")
			return
		}
		events, err := s.audit.List(r.Context(), 50)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": events})
	})(w, r)
}

// ---------- 杂项 ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// writeErrCtx 在响应里带上 request_id。
//
// 起因：工单页报"查询失败"而真实原因（可空列扫进 string）只在日志里，
// 用户能给的只有一句"打不开"，排查要从数据库往上翻。
// 带上 request_id 后，用户截图里的 id 就能直接定位日志那一条。
func writeErrCtx(ctx context.Context, w http.ResponseWriter, code int, msg string) {
	body := map[string]string{"error": msg}
	if rid := RequestID(ctx); rid != "" {
		body["request_id"] = rid
	}
	writeJSON(w, code, body)
}

func readJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// pool 给同包内需要直接查询的 handler 用（告警这类还没有独立领域包的）。
func (s *Server) pool() *pgxpool.Pool { return s.db }

// envOr 取环境变量，空则用默认值。
func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
