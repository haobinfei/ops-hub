// Package core 是运维中枢的业务服务（模块化单体）。
//
// 现在只有审批域。后续工单/告警/资产各自一个子包，包之间只通过接口调用，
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
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/haobinfei/ops-hub/internal/core/approval"
	"github.com/haobinfei/ops-hub/internal/core/audit"
	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/faulttree"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

type Config struct {
	Addr    string
	AuthURL string // 如 http://ops-hub-auth.ops-hub.svc
}

type Server struct {
	cfg         Config
	approvals   *approval.Store
	tickets     *ticket.Store
	vm          *vmClient
	gl          *gitlabClient
	effiProject string
	dCache      deliveryCache
	rCache      rulesCache
	audit       *audit.Recorder
	authz       *authz.Engine
	groups      *authz.Store
	faultTree   *faulttree.Resolver
	mux         *http.ServeMux
	db          *pgxpool.Pool
	cache       *identityCache
	// agentNonces 防重放。进程内状态 —— 多副本时要换成共享存储，
	// 否则请求落到另一个副本就查不到重复。
	agentNonces *nonceCache
}

func New(cfg Config, pool *pgxpool.Pool) (*Server, error) {
	as := authz.NewStore(pool)
	engine, err := authz.NewEngine(as)
	if err != nil {
		return nil, err
	}
	ft := faulttree.NewResolver(pool)
	s := &Server{
		cfg:         cfg,
		approvals:   approval.NewStore(pool),
		tickets:     ticket.NewStore(pool).WithFaultTree(ft).WithSilences(ticket.NewSilenceResolver(pool)),
		vm:          newVMClient(os.Getenv("VICTORIAMETRICS_URL")),
		gl:          newGitlabClient(os.Getenv("GITLAB_URL"), os.Getenv("GITLAB_TOKEN")),
		effiProject: envOr("EFFI_PROJECT_ID", "9"),
		audit:       audit.New(pool),
		authz:       engine,
		groups:      as,
		faultTree:   ft,
		mux:         http.NewServeMux(),
		db:          pool,
		cache:       newIdentityCache(30 * time.Second),
		agentNonces: newNonceCache(),
	}
	s.routes()
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.mux }

// Start 启动后台任务（租约回收）。ctx 取消即停止。
func (s *Server) Start(ctx context.Context) { s.startReaper(ctx) }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	s.mux.HandleFunc("GET /api/v1/approvals", s.handleListApprovals)
	s.mux.HandleFunc("GET /api/v1/approvals/{id}", s.handleGetApproval)
	s.mux.HandleFunc("POST /api/v1/approvals/{id}/decide", s.handleDecide)
	s.mux.HandleFunc("GET /api/v1/audit", s.handleAudit)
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
	s.mux.HandleFunc("GET /api/v1/tickets/{id}/events", s.handleTicketEvents)
	s.mux.HandleFunc("GET /api/v1/alerts", s.handleListAlerts)
	s.mux.HandleFunc("GET /api/v1/silences", s.handleListSilences)
	s.mux.HandleFunc("POST /api/v1/silences", s.handleCreateSilence)
	s.mux.HandleFunc("DELETE /api/v1/silences/{id}", s.handleDeleteSilence)
	s.mux.HandleFunc("GET /api/v1/alerts/rules", s.handleAlertRules)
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

	// 故障树（分类 + 因果边）。读要登录，写要 iam:manage。
	s.mux.HandleFunc("GET /api/v1/fault-tree", s.handleFaultTree)
	s.mux.HandleFunc("PUT /api/v1/fault-tree/classes/{id}", s.requireIAMManage(s.faultTree.HandleUpsertClass))
	s.mux.HandleFunc("PUT /api/v1/fault-tree/edges", s.requireIAMManage(s.faultTree.HandleUpsertEdge))
	s.mux.HandleFunc("DELETE /api/v1/fault-tree/edges/{from}/{to}", s.requireIAMManage(s.faultTree.HandleDeleteEdge))
	s.mux.HandleFunc("PUT /api/v1/fault-tree/rules", s.requireIAMManage(s.faultTree.HandleUpsertRule))
	s.mux.HandleFunc("DELETE /api/v1/fault-tree/rules/{pattern}", s.requireIAMManage(s.faultTree.HandleDeleteRule))

	s.mux.HandleFunc("POST /api/v1/teams", s.handleCreateTeam)
	s.mux.HandleFunc("POST /api/v1/teams/{id}/namespaces", s.handleAttachNamespace)
	s.mux.HandleFunc("DELETE /api/v1/teams/{id}/namespaces/{ns}", s.handleDetachNamespace)
	s.mux.HandleFunc("POST /api/v1/role-bindings", s.handleAddBinding)
	s.mux.HandleFunc("DELETE /api/v1/role-bindings/{id}", s.handleDeleteBinding)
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
			log.Printf("解析身份失败: %v", err)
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

// ---------- 审批 ----------

func (s *Server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		all, err := s.approvals.ListPending(r.Context())
		if err != nil {
			log.Printf("查询审批失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		// 按「能力 + 资源归属」过滤：有 job:read 但只限某个团队的人，
		// 不该看到别的组的单子。
		out := make([]*approval.Approval, 0, len(all))
		for _, a := range all {
			ok, err := s.authz.Can(r.Context(), id.subject(), a.Cap, a.Namespace)
			if err != nil {
				log.Printf("判定失败 approval=%s: %v", a.ID, err)
				continue
			}
			if ok {
				out = append(out, a)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"approvals": out})
	})(w, r)
}

func (s *Server) handleGetApproval(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		a, err := s.approvals.Get(r.Context(), r.PathValue("id"))
		if errors.Is(err, approval.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "审批单不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		ok, err := s.authz.Can(r.Context(), id.subject(), a.Cap, a.Namespace)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "判定失败")
			return
		}
		if !ok {
			writeErr(w, http.StatusForbidden, "缺少能力 "+a.Cap)
			return
		}
		writeJSON(w, http.StatusOK, a)
	})(w, r)
}

type decideReq struct {
	Decision string `json:"decision"` // approve | reject
	Comment  string `json:"comment"`
}

func (s *Server) handleDecide(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		approvalID := r.PathValue("id")

		var req decideReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if req.Decision != "approve" && req.Decision != "reject" {
			writeErr(w, http.StatusBadRequest, "decision 只能是 approve 或 reject")
			return
		}
		if req.Decision == "reject" && len([]rune(strings.TrimSpace(req.Comment))) < 4 {
			writeErr(w, http.StatusBadRequest, "驳回要写清原因，至少 4 个字")
			return
		}

		a, err := s.approvals.Get(r.Context(), approvalID)
		if errors.Is(err, approval.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "审批单不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		ok, err := s.authz.Can(r.Context(), id.subject(), a.Cap, a.Namespace)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "判定失败")
			return
		}
		if !ok {
			writeErr(w, http.StatusForbidden, "缺少能力 "+a.Cap)
			return
		}
		// 不能批自己发的单。双人审批下这条更是硬要求：
		// 允许自批，就等于把「两个人」退化成「一个人点两次」。
		if a.RequesterID != "" && a.RequesterID == id.ID {
			writeErr(w, http.StatusForbidden, "不能审批自己发起的单子")
			return
		}

		updated, err := s.approvals.Decide(r.Context(), approvalID, req.Decision, id.Email, id.ID, req.Comment)
		if errors.Is(err, approval.ErrConflict) {
			writeErr(w, http.StatusConflict, "这张单已被处理")
			return
		}
		if errors.Is(err, approval.ErrAlreadyDecided) {
			writeErr(w, http.StatusConflict, "你已经批过这张单了（双人审批需要另一个人的票）")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "处理失败")
			return
		}

		// 票数够了 → 把单据背后的对象真正放出去。
		// 这一步放在审批域之外，是为了让 approval 包不依赖作业域（否则以后拆进程要返工）。
		if updated.Status == "approved" && updated.Ref != "" && updated.Domain == jobDomain {
			if err := s.enqueueRun(r.Context(), updated.Ref); err != nil {
				// 已批准但没发出去：状态会停在 pending/待下发，作业页能看到并重试。
				// 不能在这里回滚审批 —— 审批人的决定不能被系统撤销。
				log.Printf("审批通过但入队失败 approval=%s run=%s: %v", approvalID, updated.Ref, err)
			}
		}

		// 审计写失败不影响主流程，但要留痕到日志 —— 别让"批了但没记录"变成静默事件
		if err := s.audit.Record(r.Context(), id.Email, id.ID, "approval."+req.Decision,
			"approval", approvalID, map[string]any{
				"title": a.Title, "domain": a.Domain, "risk": a.Risk, "comment": req.Comment,
			}); err != nil {
			log.Printf("审计写入失败 approval=%s: %v", approvalID, err)
		}

		writeJSON(w, http.StatusOK, updated)
	})(w, r)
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
