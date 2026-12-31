package core

// 服务器 agent 的下行通道（作业下发）。
//
// 设计取向：**连接方向永远是 agent → 平台**。平台不主动连任何被管机器，所以没有
// SSH、没有反向隧道、没有跳板机，也不需要能路由到业务网。
//
// 传输层用「出站长轮询 + 租约」而不是长连接：agent 每 25 秒挂一个请求，拿到任务就走。
// 好处是断了重连不用重建状态、跨机房丢包不影响执行、也不需要维护连接表。
//
// 三个必须守住的约束：
//   1. 心跳与执行分离 —— 长作业期间心跳不能停，否则被判离线后任务被重派
//   2. 派发前先看「agent 自己说在跑什么」—— 只按租约超时重派等于让作业跑两遍
//   3. 非幂等作业失联只能标 unknown —— 重跑的代价可能是钱

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

const (
	// agentLeaseSec 租约时长，agentStaleSec 多久没心跳算「不可信」。
	//
	// 这两个值必须显著大于心跳间隔：**丢一次心跳不能判失联**。
	// 原来定 90s，而 install.sh 写的 OPS_HUB_INTERVAL=60 —— 丢一个心跳就是 120s，
	// 直接越过门槛，正在跑的作业会被当成失联重派（幂等作业重复执行一次，
	// 非幂等作业变成 unknown 要人工确认）。取 120s：60s 间隔下能容忍丢一次，
	// 30s 间隔下有 4 倍余量。
	agentLeaseSec = 120
	agentStaleSec = 120
	// agentPollMaxWait 单次长轮询最长挂多久。nginx / istio 的空闲超时都在 30s 以上，
	// 25s 留出余量；再长会被中间层掐断，agent 看到的是「莫名 504」。
	agentPollMaxWait = 25 * time.Second
	// agentClockSkew 允许的时钟偏差。服务器和机器不同步是常态，但不能无限宽。
	agentClockSkew = 5 * time.Minute
	// agentMaxBody agent 请求体上限（一批日志也就几十 KB）。
	agentMaxBody = 512 << 10
)

// ---------- 每机凭据 ----------

// nonceCache 防重放。只在单副本内有效 —— 多副本部署时要换成 Redis 或带唯一约束
// 的表，否则请求落到另一个副本就检查不到重复。
type nonceCache struct {
	mu sync.Mutex
	m  map[string]time.Time
}

func newNonceCache() *nonceCache { return &nonceCache{m: make(map[string]time.Time)} }

// seen 记录 nonce，返回 true 表示这是重放。
func (c *nonceCache) seen(nonce string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) > 8192 { // 容量保护：超过就整表清空，最坏情况是短暂失去防重放
		c.m = make(map[string]time.Time, 1024)
	}
	if exp, ok := c.m[nonce]; ok && now.Before(exp) {
		return true
	}
	c.m[nonce] = now.Add(agentClockSkew)
	return false
}

// agentAuth 校验 Authorization 头。返回 agent_id。
//
//	Authorization: Agent id=<agent_id>, ts=<unix>, nonce=<hex>, sig=<hex>
//	sig = HMAC-SHA256(secret, method \n path \n ts \n nonce \n sha256hex(body))
//
// 为什么不是 Bearer：签名把「时间 + 一次性随机数 + 请求体」绑在一起，即使 TLS 在
// 某一层被解开、日志被留档，抓到的头也不能拿去重放别的请求。
func (s *Server) agentAuth(r *http.Request, body []byte) (string, error) {
	raw := r.Header.Get("Authorization")
	if !strings.HasPrefix(raw, "Agent ") {
		return "", errors.New("缺少 Agent 凭据")
	}
	var id, tsStr, nonce, sig string
	for _, part := range strings.Split(strings.TrimPrefix(raw, "Agent "), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "id":
			id = strings.TrimSpace(v)
		case "ts":
			tsStr = strings.TrimSpace(v)
		case "nonce":
			nonce = strings.TrimSpace(v)
		case "sig":
			sig = strings.TrimSpace(v)
		}
	}
	if id == "" || tsStr == "" || nonce == "" || sig == "" {
		return "", errors.New("Agent 凭据不完整")
	}

	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return "", errors.New("ts 不是数字")
	}
	now := time.Now()
	if d := now.Sub(time.Unix(ts, 0)); d > agentClockSkew || d < -agentClockSkew {
		return "", fmt.Errorf("时间偏差过大（%s），检查机器时间同步", d.Round(time.Second))
	}

	var secret string
	err = s.db.QueryRow(r.Context(), `SELECT secret FROM core_agents WHERE agent_id = $1`, id).Scan(&secret)
	if err != nil || secret == "" {
		return "", errors.New("agent 未注册或凭据已失效")
	}

	key, err := hex.DecodeString(secret)
	if err != nil {
		return "", errors.New("服务端凭据损坏")
	}
	want := signAgentRequest(key, r.Method, r.URL.Path, tsStr, nonce, body)
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return "", errors.New("签名不正确")
	}
	if s.agentNonces.seen(nonce, now) {
		return "", errors.New("重放的请求")
	}
	return id, nil
}

// agentRequestBody 读请求体并带上限。不用 readJSON：那个带 DisallowUnknownFields，
// 而 agent 的请求体必须能向前兼容（老 agent 连新服务端时多带的字段不该报错）。
func agentRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, agentMaxBody))
	if err != nil {
		return nil, err
	}
	return body, nil
}

// requireAgent 包一层：验签失败直接 401，回调拿到 agent_id 和原始 body。
func (s *Server) requireAgent(next func(http.ResponseWriter, *http.Request, string, []byte)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := agentRequestBody(w, r)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "读取请求体失败")
			return
		}
		agentID, err := s.agentAuth(r, body)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		next(w, r, agentID, body)
	}
}

// ---------- enroll ----------

type agentEnrollReq struct {
	Hostname     string            `json:"hostname"`
	IP           string            `json:"ip"`
	OS           string            `json:"os"`
	Kernel       string            `json:"kernel"`
	Arch         string            `json:"arch"`
	CPUCores     int               `json:"cpu_cores"`
	MemBytes     int64             `json:"mem_bytes"`
	MemUsedBytes int64             `json:"mem_used_bytes"`
	Labels       map[string]string `json:"labels"`
	AgentVersion string            `json:"agent_version"`
	Capabilities []string          `json:"capabilities"`
	MaxParallel  int               `json:"max_parallel"`
}

// handleAgentEnroll POST /api/v1/agent/enroll
//
// 用「加入令牌」（环境变量 AGENT_TOKEN，就是原来那个全局 token）换一对
// 每机独立的 agent_id + secret。旧的全局 token 从此只在这个接口上有效 ——
// 它不该继续具备「领任务」的能力。
//
// 按 hostname 幂等：重装、重跑 install.sh 时换发新 secret，agent_id 保持不变，
// 这样历史执行记录里的 agent_id 不会断。
func (s *Server) handleAgentEnroll(w http.ResponseWriter, r *http.Request) {
	want := strings.TrimSpace(os.Getenv("AGENT_TOKEN"))
	if want == "" {
		writeErr(w, http.StatusServiceUnavailable, "服务端未配置 AGENT_TOKEN，拒绝注册")
		return
	}
	if r.Header.Get("X-Agent-Token") != want {
		writeErr(w, http.StatusUnauthorized, "加入令牌不正确")
		return
	}

	var req agentEnrollReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, agentMaxBody)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	host := strings.TrimSpace(req.Hostname)
	if host == "" {
		writeErr(w, http.StatusBadRequest, "hostname 必填")
		return
	}

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		writeErr(w, http.StatusInternalServerError, "生成凭据失败")
		return
	}
	secret := hex.EncodeToString(buf)

	caps, _ := json.Marshal(nonEmptyStrings(req.Capabilities))
	labels, _ := json.Marshal(req.Labels)
	if len(labels) == 0 || string(labels) == "null" {
		labels = []byte("{}")
	}
	maxPar := req.MaxParallel
	if maxPar <= 0 {
		maxPar = 1
	}

	// agent_id 复用已有的（按 hostname 找），否则生成新的。
	var agentID string
	_ = s.db.QueryRow(r.Context(),
		`SELECT agent_id FROM core_agents WHERE hostname = $1 AND agent_id <> ''`, host).Scan(&agentID)
	if agentID == "" {
		agentID = "ag_" + secret[:16]
	}

	_, err := s.db.Exec(r.Context(), `
		INSERT INTO core_agents (hostname, ip, os, kernel, arch, cpu_cores, mem_bytes, mem_used_bytes,
		                         labels, agent_version, agent_id, secret, capabilities, max_parallel,
		                         enrolled_at, last_seen)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10,$11,$12,$13::jsonb,$14, now(), now())
		ON CONFLICT (hostname) DO UPDATE SET
			ip=$2, os=$3, kernel=$4, arch=$5, cpu_cores=$6, mem_bytes=$7, mem_used_bytes=$8,
			labels=$9::jsonb, agent_version=$10, agent_id=$11, secret=$12, capabilities=$13::jsonb,
			max_parallel=$14, enrolled_at=now(), last_seen=now()`,
		host, req.IP, req.OS, req.Kernel, req.Arch, req.CPUCores, req.MemBytes, req.MemUsedBytes,
		string(labels), req.AgentVersion, agentID, secret, string(caps), maxPar)
	if err != nil {
		logx.Ctx(r.Context()).Errorf("agent enroll 失败 host=%s: %v", host, err)
		writeErr(w, http.StatusInternalServerError, "保存失败")
		return
	}
	logx.Ctx(r.Context()).Infof("agent 已登记 host=%s id=%s ver=%s", host, agentID, req.AgentVersion)
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_id": agentID,
		"secret":   secret,
		"hostname": host,
		// 服务端接受的租约/心跳参数，agent 不用自己猜
		"lease_seconds":     agentLeaseSec,
		"heartbeat_seconds": int(agentLeaseSec / 3),
	})
}

func nonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// ---------- heartbeat ----------

type agentHeartbeatReq struct {
	MemUsedBytes int64    `json:"mem_used_bytes"`
	AgentVersion string   `json:"agent_version"`
	Capabilities []string `json:"capabilities"`
	MaxParallel  int      `json:"max_parallel"`
	RunningTasks []string `json:"running_tasks"`
}

// signAgentRequest 是签名算法本身，抽出来单独放，因为它是**跨语言的契约**：
// Rust 侧 agent/src/http.rs 必须算出同一个值。两边各写一遍，靠测试向量锁住。
//
//	HMAC-SHA256(secret, method \n path \n ts \n nonce \n sha256hex(body))
//
// path 不含 query —— 否则 wait=25 这类参数一变，签名就对不上。
func signAgentRequest(key []byte, method, path, ts, nonce string, body []byte) string {
	sum := sha256.Sum256(body)
	canonical := strings.Join([]string{
		method, path, ts, nonce, hex.EncodeToString(sum[:]),
	}, "\n")
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

// handleAgentHeartbeat POST /api/v1/agent/heartbeat
//
// 三件事：续命（last_seen）、上报「我在跑什么」（running_tasks，reaper 的判断依据）、
// 顺手带回需要中止的任务（agent 不用等下一次 poll 才知道）。
func (s *Server) handleAgentHeartbeat(w http.ResponseWriter, r *http.Request) {
	s.requireAgent(func(w http.ResponseWriter, r *http.Request, agentID string, body []byte) {
		var req agentHeartbeatReq
		if len(body) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				writeErr(w, http.StatusBadRequest, "请求格式错误")
				return
			}
		}
		running, _ := json.Marshal(nonEmptyStrings(req.RunningTasks))
		if len(running) == 0 || string(running) == "null" {
			running = []byte("[]")
		}
		caps, _ := json.Marshal(nonEmptyStrings(req.Capabilities))
		if len(caps) == 0 || string(caps) == "null" {
			caps = []byte("[]")
		}
		maxPar := req.MaxParallel
		if maxPar <= 0 {
			maxPar = 1
		}

		// 心跳写失败必须让 agent 知道。
		// 之前这里只记服务端日志、照样返回 200 —— 结果是 agent 认为自己活得好好的、
		// 而平台眼里它已经离线，两边日志都「正常」，排查会绕很久。
		tag, err := s.db.Exec(r.Context(), `
			UPDATE core_agents
			SET last_seen = now(),
			    -- 必须显式 ::bigint：比较式里的 0 是 int4，PG 会据此把 $2 也推断成 int4，
			    -- 内存超过 2GB 的机器编码就会失败（greater than maximum value for int4）。
			    mem_used_bytes = CASE WHEN $2::bigint > 0 THEN $2::bigint ELSE mem_used_bytes END,
			    agent_version = CASE WHEN $3 <> '' THEN $3 ELSE agent_version END,
			    capabilities = CASE WHEN $4::jsonb <> '[]'::jsonb THEN $4::jsonb ELSE capabilities END,
			    max_parallel = $5,
			    running_tasks = $6::jsonb
			WHERE agent_id = $1`,
			agentID, req.MemUsedBytes, req.AgentVersion, string(caps), maxPar, string(running))
		if err != nil {
			logx.Ctx(r.Context()).Errorf("agent 心跳写入失败 id=%s: %v", agentID, err)
			writeErr(w, http.StatusInternalServerError, "心跳写入失败")
			return
		}
		if tag.RowsAffected() == 0 {
			logx.
				// agent_id 在库里不存在：本地凭据是旧的（换过库、被清理过）。让 agent 重新登记。
				Ctx(r.Context()).Infof("心跳命中 0 行 id=%s —— agent_id 与库不一致，要求重新登记", agentID)
			writeErr(w, http.StatusConflict, "agent_id 与库不一致，请重新登记")
			return
		}

		// 运行中的任务顺手续租，减少 reaper 的续租压力
		if ids := nonEmptyStrings(req.RunningTasks); len(ids) > 0 {
			_, _ = s.db.Exec(r.Context(), `
				UPDATE core_job_tasks
				SET lease_until = now() + make_interval(secs => $2::double precision)
				WHERE agent_id = $1 AND state IN ('leased','running') AND id::text = ANY($3::text[])`,
				agentID, agentLeaseSec, ids)
		}

		cancels, err := s.pendingCancels(r.Context(), agentID)
		if err != nil {
			logx.Ctx(r.Context()).Errorf("查询待中止任务失败 id=%s: %v", agentID, err)
		}

		// 自更新也走心跳：agent 每 30 秒都会来一次，不需要额外的轮询通道。
		// 只在下发开关打开时才查 arch（多一次查询，关着就不花这个钱）。
		resp := map[string]any{"ok": true, "cancel": cancels}
		// 四元组采集开关随心跳下发（ADR 0010）：agent 侧拿不到就当关（fail-closed），
		// 老 agent 不认识这个字段会直接忽略，互不影响。
		resp["netflow"] = map[string]any{"enabled": s.netflowEnabled(r.Context())}
		if updateEnabled() {
			var arch string
			_ = s.db.QueryRow(r.Context(), `SELECT arch FROM core_agents WHERE agent_id = $1`, agentID).
				Scan(&arch)
			resp["update"] = agentUpdateInfo(r, arch)
		}

		writeJSON(w, http.StatusOK, resp)
	})(w, r)
}

func (s *Server) pendingCancels(ctx context.Context, agentID string) ([]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id::text FROM core_job_tasks
		WHERE agent_id = $1 AND cancel_requested = true AND state IN ('leased','running')`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ---------- poll ----------

type agentTask struct {
	ID         string          `json:"id"`
	RunID      string          `json:"run_id"`
	Title      string          `json:"title"`
	Executor   string          `json:"executor"`
	Spec       json.RawMessage `json:"spec"`
	Params     json.RawMessage `json:"params"`
	TimeoutSec int             `json:"timeout_sec"`
	Attempt    int             `json:"attempt"`
}

// handleAgentPoll POST /api/v1/agent/poll?wait=25
//
// 长轮询：没有任务就挂着，最多 wait 秒。挂起期间每 300ms 试一次 —— 这个频率在
// 几十台机器的规模下对 PG 毫无压力；上千台时改成 LISTEN/NOTIFY 唤醒（见 docs/job.md）。
func (s *Server) handleAgentPoll(w http.ResponseWriter, r *http.Request) {
	s.requireAgent(func(w http.ResponseWriter, r *http.Request, agentID string, _ []byte) {
		wait := agentPollMaxWait
		if v := r.URL.Query().Get("wait"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 30 {
				wait = time.Duration(n) * time.Second
			}
		}

		deadline := time.Now().Add(wait)
		for {
			tasks, err := s.dispatch(r.Context(), agentID)
			if err != nil {
				logx.Ctx(r.Context()).Errorf("派发任务失败 id=%s: %v", agentID, err)
				writeErr(w, http.StatusInternalServerError, "派发失败")
				return
			}
			if len(tasks) > 0 {
				writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
				return
			}
			if time.Now().After(deadline) {
				writeJSON(w, http.StatusOK, map[string]any{"tasks": []agentTask{}})
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
		}
	})(w, r)
}

// dispatch 挑一条待跑任务并上租约。返回空表示当前没有可跑的。
//
// 一条 SQL 里同时完成：状态迁移、互斥判断、批量上限、执行器能力匹配。
// SKIP LOCKED 让并发请求不会互相等锁（重装期间短暂出现两个 agent 同 hostname 时有用）。
func (s *Server) dispatch(ctx context.Context, agentID string) ([]agentTask, error) {
	var host string
	var maxPar int
	if err := s.db.QueryRow(ctx,
		`SELECT hostname, max_parallel FROM core_agents WHERE agent_id = $1`, agentID).
		Scan(&host, &maxPar); err != nil {
		return nil, fmt.Errorf("agent 不存在: %w", err)
	}
	if maxPar <= 0 {
		maxPar = 1
	}

	// 已经在跑满了吗？跑满就直接返回，不查队列。
	var running int
	if err := s.db.QueryRow(ctx,
		`SELECT count(*) FROM core_job_tasks WHERE agent_id = $1 AND state IN ('leased','running')`,
		agentID).Scan(&running); err != nil {
		return nil, err
	}
	if running >= maxPar {
		return nil, nil
	}

	rows, err := s.db.Query(ctx, `
		WITH picked AS (
			SELECT t.id
			FROM core_job_tasks t
			JOIN core_job_runs r ON r.id = t.run_id
			WHERE t.target_host = $1
			  AND t.state = 'queued'
			  AND t.cancel_requested = false
			  AND r.state = 'running'
			  AND r.cancel_requested = false
			  -- 只派 agent 声明支持的执行器：滚动升级时新模板不会落到旧 agent 上
			  AND (jsonb_exists($3::jsonb, r.executor)
			       OR jsonb_exists($3::jsonb, r.executor || ':' || coalesce(r.spec->>'module', '')))
			  -- 同一台机器上不允许并发执行（互斥）。注意是「跳过」不是「报错」
			  AND NOT EXISTS (
				SELECT 1 FROM core_job_tasks b
				WHERE b.target_host = t.target_host AND b.state IN ('leased','running'))
			  -- run 级批量上限，控制滚动节奏
			  AND (SELECT count(*) FROM core_job_tasks c
			       WHERE c.run_id = t.run_id AND c.state IN ('leased','running')) < r.batch_size
			ORDER BY r.created_at, t.created_at
			LIMIT 1
			FOR UPDATE OF t SKIP LOCKED
		)
		UPDATE core_job_tasks t
		SET state = 'leased',
		    lease_until = now() + make_interval(secs => $4::double precision),
		    -- 记下第一次被领走的时刻：超时看门狗和 UI 的「耗时」都靠它
		    started_at = coalesce(t.started_at, now()),
		    attempt = t.attempt + 1,
		    agent_id = $2
		FROM picked p, core_job_runs r
		WHERE t.id = p.id AND r.id = t.run_id
		RETURNING t.id::text, t.run_id::text, t.attempt, r.title, r.executor, r.spec, r.params, r.timeout_sec`,
		host, agentID, s.capabilitiesJSON(ctx, agentID), agentLeaseSec)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []agentTask{}
	for rows.Next() {
		var t agentTask
		if err := rows.Scan(&t.ID, &t.RunID, &t.Attempt, &t.Title, &t.Executor,
			&t.Spec, &t.Params, &t.TimeoutSec); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// capabilitiesJSON 读 agent 声明的能力。读不到时给一个保守的空集 ——
// 宁可派不出去（排查一次），也不要把 shell 派给一个只报 module 的 agent。
func (s *Server) capabilitiesJSON(ctx context.Context, agentID string) string {
	var raw []byte
	if err := s.db.QueryRow(ctx,
		`SELECT capabilities FROM core_agents WHERE agent_id = $1`, agentID).Scan(&raw); err != nil || len(raw) == 0 {
		return "[]"
	}
	return string(raw)
}

// ---------- 日志 / 结果 ----------

type agentLogReq struct {
	Lines []struct {
		Seq    int    `json:"seq"`
		Stream string `json:"stream"`
		Line   string `json:"line"`
	} `json:"lines"`
}

// handleAgentTaskLog POST /api/v1/agent/tasks/{id}/log
//
// 按 (task_id, seq) 主键去重：agent 重试上报时重复的块自动忽略，不需要客户端做去重。
func (s *Server) handleAgentTaskLog(w http.ResponseWriter, r *http.Request) {
	s.requireAgent(func(w http.ResponseWriter, r *http.Request, agentID string, body []byte) {
		taskID := r.PathValue("id")
		var req agentLogReq
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if !s.taskOwnedBy(r.Context(), taskID, agentID) {
			writeErr(w, http.StatusForbidden, "这条任务不归这个 agent")
			return
		}

		for _, l := range req.Lines {
			stream := l.Stream
			if stream != "out" && stream != "err" && stream != "info" {
				stream = "out"
			}
			if _, err := s.db.Exec(r.Context(), `
				INSERT INTO core_job_logs (task_id, seq, stream, line)
				VALUES ($1::uuid, $2, $3, $4) ON CONFLICT DO NOTHING`,
				taskID, l.Seq, stream, l.Line); err != nil {
				logx.Ctx(r.Context()).Errorf("写日志失败 task=%s seq=%d: %v", taskID, l.Seq, err)
			}
		}

		// 有日志说明还活着，顺手续租
		_, _ = s.db.Exec(r.Context(), `
			UPDATE core_job_tasks SET lease_until = now() + make_interval(secs => $2::double precision)
			WHERE id = $1::uuid AND state IN ('leased','running')`, taskID, agentLeaseSec)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// agentFinishReq 只保留真正要用的字段。
//
// 踩过的坑：这里原来有 StartedAt/FinishedAt 两个 string 字段，而 agent 发的是
// unix 秒（数字），json.Unmarshal 会整体失败 → 每个 finish 都返回 400
// 「请求格式错误」→ 任务永远停在 leased，run 永远「运行中」。
//
// 时间戳本来就不该由被管机器的时钟决定（机器时钟经常是错的），
// 服务端自己盖 now() 即可。**不认识的字段 json 会直接忽略**，所以老 agent
// 继续多发两个字段也没关系。
type agentFinishReq struct {
	ExitCode int    `json:"exit_code"`
	Error    string `json:"error"`
}

// handleAgentTaskFinish POST /api/v1/agent/tasks/{id}/finish
//
// 必须幂等：agent 上报失败会重试，重复上报不能报 409 —— 否则 agent 会一直重试下去。
func (s *Server) handleAgentTaskFinish(w http.ResponseWriter, r *http.Request) {
	s.requireAgent(func(w http.ResponseWriter, r *http.Request, agentID string, body []byte) {
		taskID := r.PathValue("id")
		var req agentFinishReq
		if len(body) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				writeErr(w, http.StatusBadRequest, "请求格式错误")
				return
			}
		}

		final := "succeeded"
		if req.ExitCode != 0 || req.Error != "" {
			final = "failed"
		}

		var runID string
		err := s.db.QueryRow(r.Context(), `
			UPDATE core_job_tasks
			SET state = $2, exit_code = $3, error = $4, finished_at = now()
			WHERE id = $1::uuid AND agent_id = $5
			  AND state IN ('leased','running','unknown')
			RETURNING run_id::text`,
			taskID, final, req.ExitCode, req.Error, agentID).Scan(&runID)
		if errors.Is(err, pgx.ErrNoRows) {
			// 已经结束过（agent 重试）或不属于这台机器。两种都返回 200：
			// 前者是正常幂等，后者也不该让 agent 卡在重试里。
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": true})
			return
		}
		if err != nil {
			logx.Ctx(r.Context()).Errorf("写结果失败 task=%s: %v", taskID, err)
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}

		if err := s.recomputeRun(r.Context(), runID); err != nil {
			logx.Ctx(r.Context()).Errorf("汇总 run 状态失败 run=%s: %v", runID, err)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

func (s *Server) taskOwnedBy(ctx context.Context, taskID, agentID string) bool {
	var n int
	err := s.db.QueryRow(ctx,
		`SELECT 1 FROM core_job_tasks WHERE id = $1::uuid AND agent_id = $2`, taskID, agentID).Scan(&n)
	return err == nil
}

// ---------- reaper ----------

// startReaper 每 15 秒做三件事。顺序很重要：先处理「还在跑」，再处理「没在跑」，
// 最后才是「失联」。只按租约超时重派就是让作业跑两遍的写法。
func (s *Server) startReaper(ctx context.Context) {
	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.reapOnce(ctx)
			}
		}
	}()
}

func (s *Server) reapOnce(ctx context.Context) {
	// 0) run 状态兜底：所有任务都已经终态，但 run 还挂在 running。
	//
	// run 的终态原来是「finish 回调触发重算」的单一依赖：回调丢了、或者回调
	// 因为任务已被重派而命中 0 行，run 就永远停在「运行中」。用户看到的是
	// 「作业明明跑完了，记录还在转圈」。
	//
	// 这里不改任何任务状态，只是把「已经该结束但没人告诉它」的 run 重算一遍，
	// 与 finish 回调是幂等的两条路，谁先到都行。
	rows0, err := s.db.Query(ctx, `
		SELECT r.id::text
		FROM core_job_runs r
		WHERE r.state = 'running'
		  AND EXISTS (SELECT 1 FROM core_job_tasks t WHERE t.run_id = r.id)
		  AND NOT EXISTS (
			SELECT 1 FROM core_job_tasks t
			WHERE t.run_id = r.id AND t.state IN ('queued','leased','running'))
		LIMIT 200`)
	if err != nil {
		logx.Error("reaper 扫描待收敛 run 失败", "err", err)
	} else {
		var ids []string
		for rows0.Next() {
			var id string
			if err := rows0.Scan(&id); err == nil {
				ids = append(ids, id)
			}
		}
		rows0.Close()
		for _, id := range ids {
			if err := s.recomputeRun(ctx, id); err != nil {
				logx.Errorf("reaper 收敛 run=%s 失败: %v", id, err)
			}
		}
	}

	// 1) 心跳还在，且 agent 自己说在跑 → 只续租。它在跑，只是某次回包丢了。
	if _, err := s.db.Exec(ctx, `
		WITH renewed AS (
			UPDATE core_job_tasks t
			SET lease_until = now() + make_interval(secs => $1::double precision)
			FROM core_agents a, core_job_runs r
			WHERE a.agent_id = t.agent_id
			  AND r.id = t.run_id
			  AND a.last_seen > now() - make_interval(secs => $2::double precision)
			  AND jsonb_exists(a.running_tasks, t.id::text)
			  AND t.state IN ('leased','running')
			  AND t.lease_until < now()
			  -- 已请求中止的作业不再续租：否则 agent 一直声称「在跑」，
			  -- 租约被无限续下去，run 就永远不能收敛。
			  AND NOT r.cancel_requested
			RETURNING t.id
		)
		INSERT INTO core_job_task_events (task_id, kind, detail)
		SELECT id, 'lease_renewed', '心跳仍在上报该任务，只续租不重派' FROM renewed`,
		agentLeaseSec, agentStaleSec); err != nil {
		logx.Error("reaper 续租失败", "err", err)
	}

	// 2) 心跳还在，但 agent 说它没在跑这个任务 → 回队列。
	//    若其实已经跑完（只是结果没传上来），agent 侧幂等记录会让它直接回放结果。
	if _, err := s.db.Exec(ctx, `
		-- 注意 CASE：run 已经请求中止时不能再回 queued。
		-- 回 queued 之后没人会派它（派发条件里 cancel_requested=false），
		-- 于是任务永远停在排队中，run 永远停在运行中 —— 这是死锁。
		WITH back AS (
			UPDATE core_job_tasks t
			SET state = CASE WHEN r.cancel_requested THEN 'canceled' ELSE 'queued' END,
			    agent_id = CASE WHEN r.cancel_requested THEN t.agent_id ELSE '' END,
			    lease_until = NULL,
			    finished_at = CASE WHEN r.cancel_requested THEN now() ELSE t.finished_at END
			FROM core_agents a, core_job_runs r
			WHERE a.agent_id = t.agent_id
			  AND r.id = t.run_id
			  AND a.last_seen > now() - make_interval(secs => $1::double precision)
			  AND NOT jsonb_exists(a.running_tasks, t.id::text)
			  AND t.state IN ('leased','running')
			  AND t.lease_until < now()
			RETURNING t.id
		)
		INSERT INTO core_job_task_events (task_id, kind, detail)
		SELECT id, 'requeued', 'agent 在线但未上报该任务，回队列重派（已请求中止的记为取消）' FROM back`,
		agentStaleSec); err != nil {
		logx.Error("reaper 回队失败", "err", err)
	}

	// 3) 心跳断了 → 按幂等声明分叉。这是唯一可能「重派一个其实已经跑过」的分支。
	rows, err := s.db.Query(ctx, `
		SELECT t.id::text, t.run_id::text, t.attempt, coalesce(r.idempotent, true),
		       coalesce(r.cancel_requested, false)
		FROM core_job_tasks t
		JOIN core_job_runs r ON r.id = t.run_id
		LEFT JOIN core_agents a ON a.agent_id = t.agent_id
		WHERE t.state IN ('leased','running')
		  AND t.lease_until < now()
		  AND (a.agent_id IS NULL OR a.last_seen <= now() - make_interval(secs => $1::double precision))
		LIMIT 200`, agentStaleSec)
	if err != nil {
		logx.Error("reaper 扫描失联任务失败", "err", err)
		return
	}
	type lostTask struct {
		id, runID       string
		attempt         int
		idempotent      bool
		cancelRequested bool
	}
	var list []lostTask
	for rows.Next() {
		var l lostTask
		if err := rows.Scan(&l.id, &l.runID, &l.attempt, &l.idempotent, &l.cancelRequested); err != nil {
			rows.Close()
			logx.Error("reaper 读取失败", "err", err)
			return
		}
		list = append(list, l)
	}
	rows.Close()

	// 4) 超时看门狗：agent 一直声称在跑，但远超声明的超时时间。
	//
	// 这是「心跳正常、任务永远不结束」的兜底：可能 agent 的 finish 一直失败、
	// 可能执行线程卡死，也可能目标机器上的进程变成了僵尸。没有这道看门狗，
	// 只要 agent 还在心跳里报这个 task，租约就会被无限续下去，run 永远不收敛。
	if _, err := s.db.Exec(ctx, `
		WITH over AS (
			UPDATE core_job_tasks t
			SET state = 'failed', finished_at = now(),
			    error = '超过声明的超时时间仍未上报结果，平台主动判定失败'
			FROM core_job_runs r
			WHERE r.id = t.run_id
			  AND t.state IN ('leased','running')
			  -- 用 coalesce 而不是 t.started_at IS NOT NULL：这个字段是后来才补上写入的，
			  -- 之前派发的任务全是 NULL，只判 NOT NULL 就等于对历史数据视而不见 ——
			  -- 而卡住不动的恰恰都是历史数据。
			  AND coalesce(t.started_at, t.created_at)
			      < now() - make_interval(secs => (r.timeout_sec + 600)::double precision)
			RETURNING t.id, t.run_id
		)
		INSERT INTO core_job_task_events (task_id, kind, detail)
		SELECT id, 'watchdog_timeout', '超过超时时间仍未上报结果' FROM over`); err != nil {
		logx.Error("reaper 超时看门狗失败", "err", err)
	}

	// 5) 已请求中止、但租约到期还没确认的任务 —— 平台不能永远等。
	// 用户点了中止，agent 可能卡住、可能是老版本不认这个字段。给一个租约的时间，
	// 过了就由平台判定取消，run 才能收敛。
	if _, err := s.db.Exec(ctx, `
		WITH stopped AS (
			UPDATE core_job_tasks t
			SET state = 'canceled', finished_at = now(),
			    error = '已请求中止，agent 未在租约内确认，平台判定取消'
			FROM core_job_runs r
			WHERE r.id = t.run_id
			  AND r.cancel_requested = true
			  AND t.state IN ('leased','running')
			  AND t.lease_until < now()
			RETURNING t.id, t.run_id
		)
		INSERT INTO core_job_task_events (task_id, kind, detail)
		SELECT id, 'cancel_timeout', '已请求中止但 agent 未确认' FROM stopped`); err != nil {
		logx.Error("reaper 中止超时处理失败", "err", err)
	}

	// 6) 排队中的任务，目标机器长期离线 —— 必须给个结论。
	//
	// 排队期间机器可能下线。让它永远排队，用户看到的就是
	// 一条永远「运行中」的记录；这不是「耐心等待」，是没人知道该做什么。
	// 判据是「目标离线 > 30 分钟 且 任务创建 > 30 分钟」，不误伤滚动批次里
	// 正常排队的任务（那些机器是在线的）。
	rows2, err := s.db.Query(ctx, `
		UPDATE core_job_tasks t
		SET state='failed', error='目标机器离线超过 30 分钟，任务未下发', finished_at=now()
		FROM core_agents a
		WHERE t.state='queued'
		  AND t.agent_id=''
		  AND a.hostname = t.target_host
		  AND a.last_seen < now() - interval '30 minutes'
		  AND t.created_at < now() - interval '30 minutes'
		RETURNING t.run_id::text`)
	if err != nil {
		logx.Error("reaper 清理僵死排队失败", "err", err)
	} else {
		seen := map[string]bool{}
		for rows2.Next() {
			var rid string
			if err := rows2.Scan(&rid); err == nil {
				seen[rid] = true
			}
		}
		rows2.Close()
		for rid := range seen {
			if err := s.recomputeRun(ctx, rid); err != nil {
				logx.Errorf("reaper 汇总 run=%s 失败: %v", rid, err)
			}
		}
	}

	for _, l := range list {
		var next, detail string
		switch {
		case l.cancelRequested:
			next, detail = "canceled", "作业已请求中止，agent 失联，直接结束"
		case !l.idempotent:
			// 不知道跑没跑，机器不能替人做决定
			next, detail = "unknown", "agent 失联且作业非幂等，结果未知，需人工确认"
		case l.attempt >= 3:
			next, detail = "lost", fmt.Sprintf("重派 %d 次仍未完成，停止重试", l.attempt)
		default:
			next, detail = "queued", "agent 失联，任务回队列等待重派"
		}
		if _, err := s.db.Exec(ctx, `
			UPDATE core_job_tasks
			SET state = $2, agent_id = '', lease_until = NULL,
			    error = CASE WHEN $2 = 'queued' THEN error ELSE $3 END
			WHERE id = $1::uuid AND state IN ('leased','running')`,
			l.id, next, detail); err != nil {
			logx.Errorf("reaper 处理 task=%s 失败: %v", l.id, err)
			continue
		}
		_, _ = s.db.Exec(ctx,
			`INSERT INTO core_job_task_events (task_id, kind, detail) VALUES ($1::uuid, $2, $3)`,
			l.id, "reaped_"+next, detail)
		if next != "queued" {
			if err := s.recomputeRun(ctx, l.runID); err != nil {
				logx.Errorf("reaper 汇总 run=%s 失败: %v", l.runID, err)
			}
		}
	}
}
