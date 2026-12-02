package core

// 作业域：发起、fan-out、状态汇总。
//
// 「能执行什么」由 core_job_templates 定义。发起作业 = 选模板 + 填参数 + 选目标，
// 服务端把 template 的 spec/risk/idempotent **快照**进 run，之后模板怎么改都不影响
// 历史记录的解释。
//
// 注意 risk 与 idempotent **不接受调用方覆盖**：能自己把 high 改成 low 的审批体系
// 等于没有审批体系。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/haobinfei/ops-hub/internal/core/approval"
	"github.com/haobinfei/ops-hub/internal/core/authz"
)

// JobRun 一次发起。
type JobRun struct {
	ID         string          `json:"id"`
	Title      string          `json:"title"`
	Executor   string          `json:"executor"`
	Spec       json.RawMessage `json:"spec"`
	Params     json.RawMessage `json:"params"`
	Targets    []string        `json:"targets"`
	Requester  string          `json:"requester"`
	Reason     string          `json:"reason"`
	Risk       string          `json:"risk"`
	Idempotent bool            `json:"idempotent"`
	State      string          `json:"state"`
	BatchSize  int             `json:"batch_size"`
	FailFast   bool            `json:"fail_fast"`
	TimeoutSec int             `json:"timeout_sec"`
	CreatedAt  time.Time       `json:"created_at"`
	StartedAt  *time.Time      `json:"started_at"`
	FinishedAt *time.Time      `json:"finished_at"`
	Counts     jobCounts       `json:"counts"`
}

type jobCounts struct {
	Total     int `json:"total"`
	Queued    int `json:"queued"`
	Running   int `json:"running"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Canceled  int `json:"canceled"`
	Unknown   int `json:"unknown"`
}

// JobTask 一个目标。
type JobTask struct {
	ID         string     `json:"id"`
	TargetHost string     `json:"target_host"`
	State      string     `json:"state"`
	Attempt    int        `json:"attempt"`
	ExitCode   *int       `json:"exit_code"`
	Error      string     `json:"error"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

// ParamSpec 是模板参数的表单 schema：服务端按它校验，前端按它渲染。
type ParamSpec struct {
	K        string `json:"k"`
	Label    string `json:"label"`
	Type     string `json:"type"` // string（bool / number 以后再扩）
	Required bool   `json:"required"`
	Default  string `json:"default"`
	Help     string `json:"help"`
}

// JobTemplate 作业库里的一个模板。
type JobTemplate struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Executor    string          `json:"executor"`
	Spec        json.RawMessage `json:"spec"`
	Params      []ParamSpec     `json:"params"`
	Risk        string          `json:"risk"`
	Idempotent  bool            `json:"idempotent"`
	Approve     json.RawMessage `json:"approve"`
	Description string          `json:"description"`
	Version     int             `json:"version"`
	// 发起表单里 dry-run 是否默认勾上。只读模板应当为 false ——
	// 对读操作默认试运行，第一次跑只会打印一遍脚本，用户会以为坏了。
	DryRunDefault bool `json:"dry_run_default"`
	Enabled       bool `json:"enabled"`
	// 这个模板能不能在这台机器上跑：需要 agent 声明过对应能力。
	// 前端据此置灰，避免用户点完才发现「这台机器不支持」。
	Unsupported []string `json:"unsupported_hosts,omitempty"`
}

type createJobReq struct {
	Template   string            `json:"template"` // 模板 name
	Title      string            `json:"title"`
	Params     map[string]string `json:"params"`
	Targets    []string          `json:"targets"`
	Reason     string            `json:"reason"`
	DryRun     bool              `json:"dry_run"`
	BatchSize  int               `json:"batch_size"`
	FailFast   bool              `json:"fail_fast"`
	TimeoutSec int               `json:"timeout_sec"`
	IdemKey    string            `json:"idem_key"`
}

// handleCreateJob POST /api/v1/jobs
//
// 提交即入队（审批在阶段 2 接）。三件事在服务端做掉，不留到执行时才发现：
//  1. 参数按 schema 校验并填默认值 —— 少填一个必填项，应该在这一步报错
//  2. 目标必须是在线 agent —— 让用户提交时就看到「这台机器没装 agent」
//  3. 能力要对得上 —— agent 说它不会 shell，就不该派 shell 过去
func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.JobExecute) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.JobExecute)
			return
		}
		var req createJobReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		req.Template = strings.TrimSpace(req.Template)
		if req.Template == "" {
			writeErr(w, http.StatusBadRequest, "template 必填")
			return
		}
		if len(req.Targets) == 0 {
			writeErr(w, http.StatusBadRequest, "至少要选一台目标机器")
			return
		}

		ctx := r.Context()
		tpl, err := s.getTemplate(ctx, req.Template)
		if errors.Is(err, errTemplateNotFound) {
			writeErr(w, http.StatusBadRequest, "模板不存在或已停用："+req.Template)
			return
		}
		if err != nil {
			log.Printf("查询模板失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "查询模板失败")
			return
		}

		params, err := mergeParams(tpl.Params, req.Params)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		hosts := normalizeTargets(req.Targets)
		offline, err := s.checkTargetsOnline(ctx, hosts)
		if err != nil {
			log.Printf("校验目标失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "校验目标失败")
			return
		}
		if len(offline) > 0 {
			writeErr(w, http.StatusBadRequest,
				"以下目标没有在线 agent，不能执行："+strings.Join(offline, "、"))
			return
		}
		unsupported, err := s.unsupportedTargets(ctx, hosts, tpl)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "校验执行能力失败")
			return
		}
		if len(unsupported) > 0 {
			// 常见原因是「只升了 agent 二进制、没装 runner」：自更新只换文件，
			// 不会新增 systemd unit。说清动作，别让人去猜。
			writeErr(w, http.StatusBadRequest,
				"以下机器缺少 "+tpl.Executor+" 执行能力："+strings.Join(unsupported, "、")+
					"。在那些机器上重跑 install.sh 即可（自更新只替换二进制，不会安装 runner 服务）")
			return
		}

		title := strings.TrimSpace(req.Title)
		if title == "" {
			title = tpl.Title
		}
		batch := req.BatchSize
		if batch <= 0 {
			batch = 1
		}
		timeout := req.TimeoutSec
		if timeout <= 0 {
			timeout = 300
		}

		// spec 里带上 dry_run：执行器自己决定「只报影响面」还是真干
		spec := withDryRun(tpl.Spec, req.DryRun)
		paramsJSON, _ := json.Marshal(params)
		targetsJSON, _ := json.Marshal(hosts)

		// 审批强度由模板声明，不接受调用方覆盖
		mode, need := approveMode(tpl.Approve)
		initState := "pending"
		startedAt := "now()"
		if mode != "none" {
			initState = "pending_approval"
			startedAt = "NULL"
		}

		tx, err := s.db.Begin(ctx)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "开启事务失败")
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()

		var runID string
		err = tx.QueryRow(ctx, `
			INSERT INTO core_job_runs
				(title, template_id, executor, spec, params, targets, requester, requester_id, reason,
				 risk, idempotent, state, idem_key, batch_size, fail_fast, timeout_sec, started_at)
			VALUES ($1,$2::uuid,$3,$4::jsonb,$5::jsonb,$6::jsonb,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16, `+startedAt+`)
			RETURNING id::text`,
			title, tpl.ID, tpl.Executor, spec, string(paramsJSON), string(targetsJSON),
			id.DisplayName(), id.ID, req.Reason,
			tpl.Risk, tpl.Idempotent, initState, req.IdemKey, batch, req.FailFast, timeout).Scan(&runID)
		if err != nil {
			if strings.Contains(err.Error(), "uniq_job_runs_idem") {
				writeErr(w, http.StatusConflict, "同样的请求已经提交过了")
				return
			}
			log.Printf("创建 run 失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "创建失败")
			return
		}

		if err := tx.Commit(ctx); err != nil {
			writeErr(w, http.StatusInternalServerError, "提交事务失败")
			return
		}

		// 不需要审批就直接入队；需要审批就先挂起，批准后由 handleDecide 触发入队。
		// **注意这里是「先建 run 再建单」**：单子上要带 run id，反了就串不起来。
		if mode == "none" {
			if err := s.enqueueRun(ctx, runID); err != nil {
				log.Printf("入队失败 run=%s: %v", runID, err)
				writeErr(w, http.StatusInternalServerError, "入队失败")
				return
			}
		} else {
			ap, err := s.approvals.Create(ctx, &approval.Approval{
				Domain:      jobDomain,
				Title:       title,
				Requester:   id.DisplayName(),
				RequesterID: id.ID,
				Reason:      req.Reason,
				Risk:        tpl.Risk,
				Impact:      impactText(tpl, hosts, req.DryRun),
				Params:      approvalParams(tpl.Params, params),
				Cap:         authz.JobApprove,
				SLAMinutes:  60,
				Required:    need,
				Ref:         runID,
			})
			if err != nil {
				log.Printf("创建审批单失败 run=%s: %v", runID, err)
				writeErr(w, http.StatusInternalServerError, "创建审批单失败")
				return
			}
			if _, err := s.db.Exec(ctx,
				`UPDATE core_job_runs SET approval_id = $2 WHERE id = $1::uuid`, runID, ap.ID); err != nil {
				log.Printf("回写 approval_id 失败 run=%s: %v", runID, err)
			}
		}

		_ = s.audit.Record(ctx, id.Email, id.ID, "job.create", "job", runID, map[string]any{
			"template": tpl.Name, "title": title, "targets": hosts,
			"params": params, "dry_run": req.DryRun, "approve": mode,
		})

		run, err := s.getRun(ctx, runID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		writeJSON(w, http.StatusOK, run)
	})(w, r)
}

// handleListTemplates GET /api/v1/jobs/templates
func (s *Server) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.JobRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.JobRead)
			return
		}
		// 管理员要能看到已停用的模板并重新启用，普通用户只看能用的
		includeDisabled := r.URL.Query().Get("all") == "1" && id.Can(authz.IAMManage)
		list, err := s.listTemplates(r.Context(), includeDisabled)
		if err != nil {
			log.Printf("查询模板失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"templates": list})
	})(w, r)
}

var errTemplateNotFound = errors.New("模板不存在")

const tplCols = `id::text, name, title, executor, spec, params, risk, idempotent, approve,
                 description, version, dry_run_default, enabled`

func (s *Server) getTemplate(ctx context.Context, name string) (*JobTemplate, error) {
	row := s.db.QueryRow(ctx, `SELECT `+tplCols+` FROM core_job_templates
		WHERE name = $1 AND enabled = true`, name)
	t, err := scanTemplate(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errTemplateNotFound
	}
	return t, err
}

func (s *Server) listTemplates(ctx context.Context, includeDisabled bool) ([]*JobTemplate, error) {
	q := `SELECT ` + tplCols + ` FROM core_job_templates`
	if !includeDisabled {
		q += ` WHERE enabled = true`
	}
	q += ` ORDER BY enabled DESC, risk, name`
	rows, err := s.db.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*JobTemplate{}
	for rows.Next() {
		t, err := scanTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func scanTemplate(row rowScanner) (*JobTemplate, error) {
	var t JobTemplate
	var params []byte
	if err := row.Scan(&t.ID, &t.Name, &t.Title, &t.Executor, &t.Spec, &params,
		&t.Risk, &t.Idempotent, &t.Approve, &t.Description, &t.Version, &t.DryRunDefault,
		&t.Enabled); err != nil {
		return nil, err
	}
	if len(params) > 0 {
		_ = json.Unmarshal(params, &t.Params)
	}
	if t.Params == nil {
		t.Params = []ParamSpec{}
	}
	return &t, nil
}

// mergeParams 用 schema 校验入参：缺必填报错，未知参数报错，没填的用默认值。
//
// 未知参数要报错而不是忽略：模板改了参数名、前端还在提交旧名字时，
// 静默忽略会变成「作业跑了但用的不是你以为的参数」。
func mergeParams(schema []ParamSpec, in map[string]string) (map[string]string, error) {
	known := make(map[string]ParamSpec, len(schema))
	for _, p := range schema {
		known[p.K] = p
	}
	for k := range in {
		if _, ok := known[k]; !ok {
			return nil, fmt.Errorf("未知参数：%s", k)
		}
	}
	out := make(map[string]string, len(schema))
	for k, p := range known {
		v, ok := in[k]
		if !ok {
			v = p.Default
		}
		if p.Required && strings.TrimSpace(v) == "" {
			label := p.Label
			if label == "" {
				label = k
			}
			return nil, fmt.Errorf("%s 是必填项", label)
		}
		if v != "" {
			out[k] = v
		}
	}
	return out, nil
}

// withDryRun 把 dry_run 写进 spec，执行器据此决定是「只报影响面」还是真干。
func withDryRun(spec json.RawMessage, dry bool) string {
	var m map[string]any
	if err := json.Unmarshal(spec, &m); err != nil || m == nil {
		m = map[string]any{}
	}
	m["dry_run"] = dry
	raw, _ := json.Marshal(m)
	return string(raw)
}

// unsupportedTargets 找出 agent 没声明对应执行器能力的目标。
func (s *Server) unsupportedTargets(ctx context.Context, hosts []string, tpl *JobTemplate) ([]string, error) {
	need := tpl.Executor
	if need == "module" {
		var m map[string]any
		if err := json.Unmarshal(tpl.Spec, &m); err == nil {
			if name, ok := m["module"].(string); ok && name != "" {
				need = "module:" + name
			}
		}
	}
	rows, err := s.db.Query(ctx, `
		SELECT hostname, capabilities
		FROM core_agents WHERE hostname = ANY($1::text[])`, hosts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ok := map[string]bool{}
	for rows.Next() {
		var host string
		var caps []byte
		if err := rows.Scan(&host, &caps); err != nil {
			return nil, err
		}
		var list []string
		_ = json.Unmarshal(caps, &list)
		for _, c := range list {
			if c == need {
				ok[host] = true
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var bad []string
	for _, h := range hosts {
		if !ok[h] {
			bad = append(bad, h)
		}
	}
	sort.Strings(bad)
	return bad, nil
}

// jobDomain 审批单上的域标签。只用于展示与筛选，权限判定看 Cap。
const jobDomain = "作业"

// approveMode 解析模板的 approve 声明，返回模式与需要几个人批。
//
// 不信任任何外部传入的强度：模板说什么就是什么。默认 none（低风险模板
// 不该被随手加上审批），dual 一律 2 人。
func approveMode(raw json.RawMessage) (string, int) {
	var v struct {
		Mode string `json:"mode"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &v)
	}
	switch v.Mode {
	case "", "none":
		return "none", 1
	case "single":
		return "single", 1
	case "dual":
		return "dual", 2
	default:
		// 拼错的 mode 绝不能静默放行。`singel` 被当成 none，等于高风险作业
		// 免审批直接跑 —— 这种默认值错误不会报错，只会安静地把审批关掉。
		// 回落取更严的一档：多要一个签名，比少要一个安全。
		log.Printf("模板 approve.mode 无法识别: %q，按 single 处理（宁严不松）", v.Mode)
		return "single", 1
	}
}

// impactText 给审批人看的影响面。审批人只有看到「打在哪几台、要不要真改」才敢签字，
// 所以这段文字是审批质量的直接决定因素，不能省。
func impactText(tpl *JobTemplate, hosts []string, dryRun bool) string {
	verb := "执行"
	if dryRun {
		verb = "试运行（不改动任何东西）"
	}
	head := hosts
	if len(head) > 6 {
		head = hosts[:6]
	}
	list := strings.Join(head, "、")
	if len(hosts) > len(head) {
		list += fmt.Sprintf(" 等 %d 台", len(hosts))
	}
	return fmt.Sprintf("在 %d 台机器上%s「%s」：%s", len(hosts), verb, tpl.Title, list)
}

// approvalParams 把参数摊成审批单上的键值对。
// def 填模板默认值，审批抽屉据此高亮「和默认不一样」的项。
func approvalParams(schema []ParamSpec, vals map[string]string) []approval.Param {
	out := make([]approval.Param, 0, len(schema))
	for _, p := range schema {
		label := p.Label
		if label == "" {
			label = p.K
		}
		out = append(out, approval.Param{K: label, V: vals[p.K], Def: p.Default})
	}
	return out
}

// enqueueRun 把挂起的作业真正放出去：run → running，并为每个目标建 task。
//
// 这里**不重新校验目标在线**：审批可能等了半小时，机器临时离线不该让「已批准」
// 变成「无法执行」。task 会排队，等 agent 回来自然领走；长期离线的由 reaper 收尾。
func (s *Server) enqueueRun(ctx context.Context, runID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var targets []byte
	err = tx.QueryRow(ctx, `
		UPDATE core_job_runs SET state='running', started_at=now()
		WHERE id=$1::uuid AND state IN ('pending','pending_approval')
		RETURNING targets`, runID).Scan(&targets)
	if errors.Is(err, pgx.ErrNoRows) {
		// 已经启动过，或已被取消 —— 幂等返回，别当成错误
		return nil
	}
	if err != nil {
		return err
	}

	var hosts []string
	if err := json.Unmarshal(targets, &hosts); err != nil {
		return err
	}
	for _, h := range hosts {
		if _, err := tx.Exec(ctx,
			`INSERT INTO core_job_tasks (run_id, target_host) VALUES ($1::uuid, $2)`,
			runID, h); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// checkTargetsOnline 返回不在线（或没装 agent）的主机名。
func (s *Server) checkTargetsOnline(ctx context.Context, hosts []string) ([]string, error) {
	// 用 agentOfflineAfter（3 分钟）而不是 reaper 的 120 秒：
	// 这里是在回答「用户看到的在线状态」，必须和资产页同一个口径，
	// 否则会出现「页面显示在线，提交作业却说没有可用 agent」。
	rows, err := s.db.Query(ctx, `
		SELECT hostname, last_seen > now() - make_interval(secs => $1::double precision)
		FROM core_agents WHERE hostname = ANY($2::text[])`, int(agentOfflineAfter.Seconds()), hosts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ok := map[string]bool{}
	for rows.Next() {
		var h string
		var online bool
		if err := rows.Scan(&h, &online); err != nil {
			return nil, err
		}
		if online {
			ok[h] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var bad []string
	for _, h := range hosts {
		if !ok[h] {
			bad = append(bad, h)
		}
	}
	sort.Strings(bad)
	return bad, nil
}

func normalizeTargets(in []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in))
	for _, h := range in {
		h = normHost(h)
		if h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// handleListJobs GET /api/v1/jobs —— 最近 50 条
func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.JobRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.JobRead)
			return
		}
		runs, err := s.listRuns(r.Context(), 50)
		if err != nil {
			log.Printf("查询作业失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"jobs": runs})
	})(w, r)
}

// handleGetJob GET /api/v1/jobs/{id}
func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.JobRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.JobRead)
			return
		}
		run, err := s.getRun(r.Context(), r.PathValue("id"))
		if errors.Is(err, errRunNotFound) {
			writeErr(w, http.StatusNotFound, "作业不存在")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		tasks, err := s.listTasks(r.Context(), run.ID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"job": run, "tasks": tasks})
	})(w, r)
}

// handleJobLogs GET /api/v1/jobs/{id}/logs
//
// 一次返回整条 run 的日志（按目标与序号排好）。阶段 1 用轮询刷新就够了，
// 上 SSE 要等前端把日志区做成流式的再做 —— 现在几千行以内一次拉完更简单。
func (s *Server) handleJobLogs(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.JobRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.JobRead)
			return
		}
		rows, err := s.db.Query(r.Context(), `
			SELECT l.task_id::text, t.target_host, l.seq, l.stream, l.line
			FROM core_job_logs l
			JOIN core_job_tasks t ON t.id = l.task_id
			WHERE t.run_id = $1::uuid
			ORDER BY t.target_host, l.seq
			LIMIT 5000`, r.PathValue("id"))
		if err != nil {
			log.Printf("查询日志失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		defer rows.Close()
		out := []map[string]any{}
		for rows.Next() {
			var taskID, host, stream, line string
			var seq int
			if err := rows.Scan(&taskID, &host, &seq, &stream, &line); err != nil {
				writeErr(w, http.StatusInternalServerError, "查询失败")
				return
			}
			out = append(out, map[string]any{
				"task_id": taskID, "host": host, "seq": seq, "stream": stream, "line": line,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"lines": out})
	})(w, r)
}

// handleCancelJob POST /api/v1/jobs/{id}/cancel
//
// 不追求「立即停」：在跑的 task 置 cancel_requested，等 agent 下一次 poll 或心跳
// 拿到 cancel 列表（≤25s）。为这 25 秒加一条推送通道不值得。
func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.JobExecute) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.JobExecute)
			return
		}
		runID := r.PathValue("id")
		ctx := r.Context()

		// 还在等审批：把单子关掉，否则审批人会在收件箱里看到一张永远不会生效的单子
		var approvalID string
		_ = s.db.QueryRow(ctx, `SELECT approval_id FROM core_job_runs WHERE id = $1::uuid`, runID).
			Scan(&approvalID)
		if approvalID != "" {
			if err := s.approvals.Reject(ctx, approvalID, id.DisplayName(), "发起人取消作业"); err != nil {
				log.Printf("关闭审批单失败 approval=%s: %v", approvalID, err)
			}
		}

		if _, err := s.db.Exec(ctx, `
			UPDATE core_job_runs SET cancel_requested = true WHERE id = $1::uuid
			  AND state IN ('pending_approval','pending','running')`, runID); err != nil {
			writeErr(w, http.StatusInternalServerError, "取消失败")
			return
		}
		if _, err := s.db.Exec(ctx, `
			UPDATE core_job_tasks SET state = 'canceled', cancel_requested = true, finished_at = now()
			WHERE run_id = $1::uuid AND state = 'queued'`, runID); err != nil {
			writeErr(w, http.StatusInternalServerError, "取消失败")
			return
		}
		if _, err := s.db.Exec(ctx, `
			UPDATE core_job_tasks SET cancel_requested = true
			WHERE run_id = $1::uuid AND state IN ('leased','running')`, runID); err != nil {
			writeErr(w, http.StatusInternalServerError, "取消失败")
			return
		}

		_ = s.audit.Record(ctx, id.Email, id.ID, "job.cancel", "job", runID, nil)
		if err := s.recomputeRun(ctx, runID); err != nil {
			log.Printf("汇总 run 状态失败 run=%s: %v", runID, err)
		}
		run, err := s.getRun(ctx, runID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		writeJSON(w, http.StatusOK, run)
	})(w, r)
}

var errRunNotFound = errors.New("run 不存在")

// ---------- 状态汇总 ----------

// recomputeRun 按 task 汇总 run 的终态。**不要单独维护 run 状态** —— 单独维护
// 迟早会出现「run 显示成功但有一条 task 失败」这种没法解释的状态。
//
// 注意 unknown：它不是「失败」，是「不知道跑没跑」。含 unknown 的 run 不能进
// succeeded，否则就是「全绿但其实有一台结果未知」。
func (s *Server) recomputeRun(ctx context.Context, runID string) error {
	var c jobCounts
	var failFast bool
	err := s.db.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE state = 'queued'),
		       count(*) FILTER (WHERE state IN ('leased','running')),
		       count(*) FILTER (WHERE state = 'succeeded'),
		       count(*) FILTER (WHERE state IN ('failed','lost')),
		       count(*) FILTER (WHERE state = 'canceled'),
		       count(*) FILTER (WHERE state = 'unknown')
		FROM core_job_tasks WHERE run_id = $1::uuid`, runID).
		Scan(&c.Total, &c.Queued, &c.Running, &c.Succeeded, &c.Failed, &c.Canceled, &c.Unknown)
	if err != nil {
		return err
	}
	if err := s.db.QueryRow(ctx, `SELECT fail_fast FROM core_job_runs WHERE id = $1::uuid`, runID).
		Scan(&failFast); err != nil {
		return err
	}

	// 还在跑（或还在排队）就是 running，不动
	if c.Queued > 0 || c.Running > 0 {
		_, err := s.db.Exec(ctx, `UPDATE core_job_runs SET state = 'running'
			WHERE id = $1::uuid AND state IN ('pending','running')`, runID)
		return err
	}

	// fail_fast：一条失败就把剩下的排队任务掐掉，滚动重启这类必须这样
	if failFast && (c.Failed > 0) && c.Total > 0 && c.Failed+c.Succeeded+c.Canceled < c.Total {
		if _, err := s.db.Exec(ctx, `
			UPDATE core_job_tasks SET state = 'canceled', finished_at = now()
			WHERE run_id = $1::uuid AND state = 'queued'`, runID); err != nil {
			return err
		}
		return s.recomputeRun(ctx, runID)
	}

	final := "partial"
	switch {
	case c.Total == 0:
		final = "failed"
	case c.Canceled == c.Total:
		final = "canceled"
	case c.Unknown > 0:
		final = "partial" // 有一台结果未知，不能算成功
	case c.Succeeded == c.Total:
		final = "succeeded"
	case c.Failed == c.Total:
		final = "failed"
	}

	_, err = s.db.Exec(ctx, `
		UPDATE core_job_runs SET state = $2, finished_at = now()
		WHERE id = $1::uuid AND state IN ('pending','running')`, runID, final)
	return err
}

// ---------- 读取 ----------

const runCols = `id::text, title, executor, spec, params, targets, requester, reason, risk,
                  idempotent, state, batch_size, fail_fast, timeout_sec, created_at, started_at, finished_at`

func (s *Server) getRun(ctx context.Context, runID string) (*JobRun, error) {
	row := s.db.QueryRow(ctx, `SELECT `+runCols+` FROM core_job_runs WHERE id = $1::uuid`, runID)
	run, err := scanRun(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errRunNotFound
		}
		return nil, err
	}
	_ = s.fillJobCounts(ctx, run)
	return run, nil
}

func (s *Server) listRuns(ctx context.Context, limit int) ([]*JobRun, error) {
	rows, err := s.db.Query(ctx, `SELECT `+runCols+` FROM core_job_runs
		ORDER BY created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []*JobRun{}
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, run := range out {
		_ = s.fillJobCounts(ctx, run)
	}
	return out, nil
}

type rowScanner interface{ Scan(dest ...any) error }

func scanRun(row rowScanner) (*JobRun, error) {
	var run JobRun
	var targets []byte
	if err := row.Scan(&run.ID, &run.Title, &run.Executor, &run.Spec, &run.Params, &targets,
		&run.Requester, &run.Reason, &run.Risk, &run.Idempotent, &run.State,
		&run.BatchSize, &run.FailFast, &run.TimeoutSec,
		&run.CreatedAt, &run.StartedAt, &run.FinishedAt); err != nil {
		return nil, err
	}
	_ = json.Unmarshal(targets, &run.Targets)
	if run.Targets == nil {
		run.Targets = []string{}
	}
	return &run, nil
}

func (s *Server) fillJobCounts(ctx context.Context, run *JobRun) error {
	return s.db.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE state = 'queued'),
		       count(*) FILTER (WHERE state IN ('leased','running')),
		       count(*) FILTER (WHERE state = 'succeeded'),
		       count(*) FILTER (WHERE state IN ('failed','lost')),
		       count(*) FILTER (WHERE state = 'canceled'),
		       count(*) FILTER (WHERE state = 'unknown')
		FROM core_job_tasks WHERE run_id = $1::uuid`, run.ID).
		Scan(&run.Counts.Total, &run.Counts.Queued, &run.Counts.Running, &run.Counts.Succeeded,
			&run.Counts.Failed, &run.Counts.Canceled, &run.Counts.Unknown)
}

func (s *Server) listTasks(ctx context.Context, runID string) ([]JobTask, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id::text, target_host, state, attempt, exit_code, error, started_at, finished_at
		FROM core_job_tasks WHERE run_id = $1::uuid ORDER BY target_host`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []JobTask{}
	for rows.Next() {
		var t JobTask
		if err := rows.Scan(&t.ID, &t.TargetHost, &t.State, &t.Attempt, &t.ExitCode,
			&t.Error, &t.StartedAt, &t.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---------- 模板：创建与停用 ----------

// knownModules 服务端认识的模块名。**必须与 agent/src/modules.rs 的 list() 保持一致**：
// 两边对不上时，任务派下去会在执行阶段报「未知模块」，而那时用户已经批过了。
var knownModules = map[string]bool{"echo": true}

// mutatingMarkers 判断一段脚本会不会改系统。
//
// 这是**保守的启发式**，不是安全边界 —— 真正的边界是审批。它只用来做一件事：
// 拦住「把 rm -rf 标成 low 风险 + 免审批」这种明显自相矛盾的模板。
// 漏判的代价是审批照旧生效；误判的代价是用户要把风险等级调高一档，可接受。
var mutatingMarkers = []string{
	"rm ", "mv ", "cp ", "dd ", "mkfs", "truncate", "chmod", "chown",
	"sed -i", "tee ", "ln -s",
	"reboot", "shutdown", "kill", "pkill",
	"apt ", "apt-get", "yum ", "dnf ", "apk add", "pip install", "npm i",
	"docker ", "kubectl ", "helm ",
	"curl -o", "curl -O", "wget ",
}

// systemctl 只读子命令：查状态不改状态，不该被拦。
var systemctlReadonly = []string{"is-active", "is-enabled", "is-failed", "status", "list-units",
	"list-unit-files", "show", "cat", "list-timers"}

// looksMutating 返回命中的标记（空串表示看起来是只读的）。
func looksMutating(script string) string {
	// 先归一化重定向：`2>&1`、`>/dev/null` 是只读命令的常规写法，不能当成写文件
	s := script
	for _, noise := range []string{"2>&1", "2>/dev/null", ">/dev/null", "&>", "1>&2"} {
		s = strings.ReplaceAll(s, noise, " ")
	}
	for _, m := range mutatingMarkers {
		if strings.Contains(s, m) {
			return strings.TrimSpace(m)
		}
	}
	// 剩下的裸重定向就是写文件
	if strings.Contains(s, ">") {
		return ">"
	}
	// systemctl 要区分只读子命令
	if i := strings.Index(s, "systemctl "); i >= 0 {
		rest := s[i+len("systemctl "):]
		fields := strings.Fields(rest)
		if len(fields) > 0 {
			verb := fields[0]
			readonly := false
			for _, ok := range systemctlReadonly {
				if verb == ok {
					readonly = true
					break
				}
			}
			if !readonly {
				return "systemctl " + verb
			}
		}
	}
	return ""
}

type templateReq struct {
	Name          string      `json:"name"`
	Title         string      `json:"title"`
	Executor      string      `json:"executor"` // module | shell
	Module        string      `json:"module"`
	Script        string      `json:"script"`
	Params        []ParamSpec `json:"params"`
	Risk          string      `json:"risk"`
	Idempotent    *bool       `json:"idempotent"`
	ApproveMode   string      `json:"approve_mode"`
	DryRunDefault *bool       `json:"dry_run_default"`
	Description   string      `json:"description"`
}

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9._-]{1,62}$`)
var paramKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
var moduleNameRe = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,62}$`)

// validateTemplate 是「谁能往作业库里塞什么」的唯一闸门。
//
// 规则的核心是让**声明与实际一致**：说自己低风险免审批，脚本里就不许出现改系统的动作。
// 这不是为了防恶意用户（有 iam:manage 的人本来就能做很多事），而是防手滑 ——
// 「加个清缓存的小脚本，顺手标成 low、免审批」是这类系统最常见的事故起点。
func validateTemplate(req *templateReq) (*templateReq, error) {
	req.Name = strings.TrimSpace(req.Name)
	req.Title = strings.TrimSpace(req.Title)
	if !nameRe.MatchString(req.Name) {
		return nil, errors.New("模板标识只能用小写字母开头，含小写字母/数字/._-，2~63 位")
	}
	if req.Title == "" {
		return nil, errors.New("模板标题必填")
	}
	if len([]rune(req.Title)) > 40 {
		return nil, errors.New("标题太长（40 字以内）")
	}

	switch req.Executor {
	case "module":
		req.Module = strings.TrimSpace(req.Module)
		if !moduleNameRe.MatchString(req.Module) {
			return nil, errors.New("模块名不合法")
		}
		if !knownModules[req.Module] {
			return nil, fmt.Errorf("服务端不认识模块 %q。加模块要同时改 agent/src/modules.rs —— "+
				"两边对不上时，作业会在执行阶段才失败", req.Module)
		}
	case "shell":
		if strings.TrimSpace(req.Script) == "" {
			return nil, errors.New("脚本不能为空")
		}
		if len(req.Script) > 8192 {
			return nil, errors.New("脚本太长（8KB 以内）")
		}
	default:
		return nil, errors.New("executor 只能是 module 或 shell")
	}

	if req.Risk == "" {
		req.Risk = "low"
	}
	if req.Risk != "low" && req.Risk != "mid" && req.Risk != "high" {
		return nil, errors.New("风险等级只能是 low / mid / high")
	}

	// 审批强度必须与风险匹配。规则是单向的：风险越高，要求越严。
	switch req.Risk {
	case "high":
		if req.ApproveMode != "dual" {
			return nil, errors.New("高风险模板必须双人审批（approve_mode=dual）")
		}
	case "mid":
		if req.ApproveMode != "single" && req.ApproveMode != "dual" {
			return nil, errors.New("中风险模板至少要一人审批（single 或 dual）")
		}
	}
	if req.ApproveMode == "" {
		req.ApproveMode = "none"
	}
	if req.ApproveMode != "none" && req.ApproveMode != "single" && req.ApproveMode != "dual" {
		return nil, errors.New("approve_mode 只能是 none / single / dual")
	}

	// 免审批 = 承诺没有副作用。这个承诺要能被脚本验证，否则就是一句空话。
	if req.ApproveMode == "none" && req.Executor == "shell" {
		if hit := looksMutating(req.Script); hit != "" {
			return nil, fmt.Errorf("脚本里出现 %q，说明它会改变系统，不能免审批。"+
				"请把风险等级调到 mid 以上并配置审批；确实只读的话，改写脚本避开它", hit)
		}
	}

	seen := map[string]bool{}
	for i := range req.Params {
		p := &req.Params[i]
		p.K = strings.TrimSpace(p.K)
		if !paramKeyRe.MatchString(p.K) {
			return nil, fmt.Errorf("参数名 %q 不合法：只能小写字母开头，含小写字母/数字/下划线。"+
				"它会变成环境变量 OPSHUB_<大写参数名>", p.K)
		}
		if seen[p.K] {
			return nil, fmt.Errorf("参数名 %q 重复", p.K)
		}
		seen[p.K] = true
		if p.Type == "" {
			p.Type = "string"
		}
		if p.Type != "string" {
			return nil, fmt.Errorf("参数 %s 的类型暂只支持 string", p.K)
		}
		if len([]rune(p.Label)) > 20 {
			return nil, fmt.Errorf("参数 %s 的label太长", p.K)
		}
	}
	return req, nil
}

// specOf 把扁平表单拼成 spec JSON。
func (t *templateReq) specOf() string {
	m := map[string]any{}
	if t.Executor == "module" {
		m["module"] = t.Module
	} else {
		m["script"] = t.Script
	}
	raw, _ := json.Marshal(m)
	return string(raw)
}

func (t *templateReq) approveOf() string {
	raw, _ := json.Marshal(map[string]string{"mode": t.ApproveMode})
	return string(raw)
}

// handleCreateTemplate POST /api/v1/jobs/templates
//
// 权限用 iam:manage 而不是 job:execute：模板定义的是「平台能执行什么」，
// 和改角色绑定是同一量级的事。能发起作业 ≠ 能定义作业。
func (s *Server) handleCreateTemplate(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IAMManage) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IAMManage+"（模板等于平台能力边界）")
			return
		}
		var req templateReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if _, err := validateTemplate(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		params, _ := json.Marshal(req.Params)
		idempotent := true
		if req.Idempotent != nil {
			idempotent = *req.Idempotent
		}
		dryDefault := true
		if req.DryRunDefault != nil {
			dryDefault = *req.DryRunDefault
		}

		var tplID string
		err := s.db.QueryRow(r.Context(), `
			INSERT INTO core_job_templates
				(name, title, executor, spec, params, risk, idempotent, approve,
				 dry_run_default, description, created_by)
			VALUES ($1,$2,$3,$4::jsonb,$5::jsonb,$6,$7,$8::jsonb,$9,$10,$11)
			RETURNING id::text`,
			req.Name, req.Title, req.Executor, req.specOf(), string(params),
			req.Risk, idempotent, req.approveOf(), dryDefault, req.Description, id.DisplayName()).
			Scan(&tplID)
		if err != nil {
			if strings.Contains(err.Error(), "core_job_templates_name_key") {
				writeErr(w, http.StatusConflict, "模板标识已被占用："+req.Name)
				return
			}
			log.Printf("创建模板失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "创建失败")
			return
		}

		// 模板变更进审计：这是「平台能执行什么」的变更，必须看得出来
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "job.template.create", "job_template", tplID,
			map[string]any{
				"name": req.Name, "executor": req.Executor, "risk": req.Risk,
				"approve": req.ApproveMode, "spec": req.specOf(),
			})

		tpl, err := s.getTemplate(r.Context(), req.Name)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		writeJSON(w, http.StatusOK, tpl)
	})(w, r)
}

// handlePatchTemplate PATCH /api/v1/jobs/templates/{id}
//
// 现在只支持启用/停用。改脚本要另开接口并升 version —— 悄悄改掉一个已经在用的
// 模板，历史记录的解释就变了（所以 run 存的是 spec 快照）。
func (s *Server) handlePatchTemplate(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.IAMManage) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.IAMManage)
			return
		}
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if err := readJSON(r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if body.Enabled == nil {
			writeErr(w, http.StatusBadRequest, "只支持改 enabled")
			return
		}
		tag, err := s.db.Exec(r.Context(), `
			UPDATE core_job_templates SET enabled=$2, updated_at=now() WHERE id=$1::uuid`,
			r.PathValue("id"), *body.Enabled)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "更新失败")
			return
		}
		if tag.RowsAffected() == 0 {
			writeErr(w, http.StatusNotFound, "模板不存在")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "job.template.toggle", "job_template",
			r.PathValue("id"), map[string]any{"enabled": *body.Enabled})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}
