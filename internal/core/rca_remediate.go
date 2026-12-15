package core

// 自愈审批与执行的 HTTP 入口。
//
// cored 在这里只做**一次性的短动作**：校验 → 占位 → 建作业 → 入队 → 落状态。
// 之后的推进（等作业终态、叫司命验收、按结论落地）全在 rcad 的 sweep 里
// （见 internal/rca/remediation_sweep.go），因为那里面有一次几十秒的等待。
//
// 权限是**两级叠加**而不是一个：
//
//	rca:analyze   能看结论、能采纳；但「批一个会重启服务/删日志的动作」不是同一件事
//	job:execute   平台原生的「能下发作业」能力，自愈走的就是这条通道
//
// 为什么不新增一个 rca:remediate 能力：自愈的执行面与作业域完全重合
// （同一张模板表、同一条下发通道、同一套审计），单独开一个能力位会让
// 「能跑作业但不能自愈」变成一个说不清的状态 —— 那种权限配置
// 在页面上一眼看不出后果，是最容易配错的一类。
//
// 所以判据是「两样都有才能批」。它同时也说明了一件事：收回 job:execute
// 就等于收回自愈执行权，不需要另外维护一条权限链路。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
	"github.com/haobinfei/ops-hub/internal/rca"
)

// remediateReq 审批请求体。
type remediateReq struct {
	// Steps 要批准的动作步骤号（1 起）。空 = 全批。
	//
	// 支持部分勾选是因为提案里的步骤风险不等：先只做「清磁盘日志」观察一轮，
	// 比一步到位把整套（含重启）都执行掉要常见得多。
	Steps []int `json:"steps"`
	// Reason 审批意见，进审计与时间线。空时留空 —— 强制填写会让人写「ok」。
	Reason string `json:"reason"`
}

// rejectReq 拒绝请求体。
type rejectReq struct {
	Reason string `json:"reason"`
}

func (s *Server) handleRemediateRCA(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		t, ok := s.rcaTicket(w, r, id, authz.RCAnalyze)
		if !ok {
			return
		}
		// 第二级：执行能力。没有它的人能看提案、能采纳结论，但不能按下执行。
		// 两级分开判而不是合成一条消息，是为了让报错说清缺的是哪一样 ——
		// 「无权」两个字会让人去要 rca:analyze，而他其实缺的是 job:execute。
		if !id.Can(authz.JobExecute) {
			writeErr(w, http.StatusForbidden,
				"缺少能力 "+authz.JobExecute+"（自愈动作通过作业通道下发，审批人必须同时具备执行权限）")
			return
		}

		var req remediateReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}

		ctx := r.Context()
		fid := r.PathValue("fid")

		// 先把提案读出来校验，**再**占位。
		// 顺序反了的话，一条不合法的提案（未登记的动作、缺执行通道）
		// 会把状态从 proposed 推到 approved 再退回 —— 而该条 finding 的
		// 状态（不是同一条单）会变，页面据此渲染的卡片会闪一下「已批准、执行中」。
		// 人在那个瞬间看到的不是真相。
		f, err := s.rca.GetFinding(ctx, t.ID, fid)
		if err != nil {
			s.writeRCAErr(w, r, t.ID, err, "读取自愈提案失败")
			return
		}
		// 重复点击与「这条已经批过了」在服务端要早点挡掉，别拖到 Claim 那一步 ——
		// 那里报的是同一种错，但消息里没有「当前状态」，人得自己去刷新才知道。
		if rca.RemediationActive(f.RemediationStatus) {
			writeErr(w, http.StatusConflict,
				"该自愈提案已在执行中（"+f.RemediationStatus+"），不能重复批准")
			return
		}

		actions, err := rca.ValidateRemediationActions(f.Remediation, req.Steps)
		if err != nil {
			var refusal rca.RemediationRefusal
			if errors.As(err, &refusal) {
				// 拒绝理由是给人看的业务判断，不是 500。
				writeErr(w, http.StatusBadRequest, refusal.Error())
				return
			}
			s.writeRCAErr(w, r, t.ID, err, "校验自愈动作失败")
			return
		}

		// 目标机器必须在线上、且声明了对应执行能力 —— 与 handleCreateJob 同一套判据。
		//
		// 这里**必须先判**而不是等作业入队后由 agent 领不到而超时：
		// 超时兜底要等 15 分钟，而人在这 15 分钟里以为自愈正在跑。
		targets, err := s.remediationTargets(ctx, actions)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		// 原子占位：两个值班人同时点「批准」时只有一个人能成功。
		if _, err := s.rca.ClaimRemediationApproval(ctx, t.ID, fid, id.Email); err != nil {
			s.writeRCAErr(w, r, t.ID, err, "批准自愈提案失败")
			return
		}

		s.dispatchRemediation(w, r, id, t, f, actions, targets)
	})(w, r)
}

// dispatchRemediation 把已批准的动作派成作业，并把结果落回 finding。
//
// 失败**必须收口成 failed**：停在 approved 的后果是页面显示「正在执行」，
// 而实际上一条作业都没建起来 —— 值班人会一直等一个不会发生的动作。
func (s *Server) dispatchRemediation(w http.ResponseWriter, r *http.Request, id *Identity,
	t *ticket.Ticket, f *rca.Finding, actions []rca.RemediationAction, targets map[string]string) {

	ctx := r.Context()
	fid := r.PathValue("fid")

	var jobIDs []string
	for _, a := range actions {
		spec, ok := rca.LookupRemediationAction(a.Action)
		if !ok || !spec.Supported {
			// 前面已经校验过，这里是兜底：注册表在两次调用之间被改过时
			// （理论上不会，它在包初始化时固定）宁可失败也不派一个不确定的动作。
			s.failRemediation(ctx, t.ID, fid, fmt.Sprintf(
				"动作 %s 在派发时已不可用（服务端登记与校验结果不一致）", a.Action))
			writeErr(w, http.StatusInternalServerError, "派发自愈动作失败")
			return
		}
		runID, err := s.createRemediationJob(ctx, id, t, f, spec, a, targets[a.Target])
		if err != nil {
			// 不中断已建的那些：已经派出去的作业会照常执行，把它们记进
			// finding 再收口 —— 这样人能看到「第 1 步真干了，第 2 步没派出去」，
			// 而不是一片空白。
			//
			// 也不能继续建后面的：动作序列有先后关系，跳过中间一步去建第三步
			// 等于执行了一个前置条件不成立的动作用例。
			s.failRemediation(ctx, t.ID, fid, fmt.Sprintf(
				"第 %d 步 %s 建作业失败（已成功派发 %d 条作业）：%s",
				a.Step, a.Action, len(jobIDs), err))
			writeErr(w, http.StatusInternalServerError, "派发自愈动作失败："+err.Error())
			return
		}
		jobIDs = append(jobIDs, runID)
	}

	if err := s.rca.SetRemediationActions(ctx, fid, actions, jobIDs); err != nil {
		// 作业已经派出去了，但状态没落上。这是最尴尬的一种：动作会真的执行，
		// 而 sweep 不知道要等它们 —— 于是永远不验收。
		//
		// 处理方式：把 finding 收口成 failed 并说明。不尝试「再写一次状态」——
		// 那会掩盖「为什么第一次没写成功」（大概率是库不可用），
		// 而库不可用时第二次也不会成功，只是让人以为已经修好了。
		logx.Ctx(ctx).Error("落自愈执行状态失败（作业已派发）", "err", err,
			"ticket", t.ID, "finding", fid, "jobs", jobIDs)
		s.failRemediation(ctx, t.ID, fid, fmt.Sprintf(
			"作业已派发（%s）但平台没能记录自愈状态，无法自动验收。请到作业页查看这些运行的结果",
			strings.Join(jobIDs, "、")))
		writeErr(w, http.StatusInternalServerError, "记录自愈状态失败，请到作业页查看已派发的运行")
		return
	}

	_ = s.audit.Record(ctx, id.Email, id.ID, "rca.remediate", "ticket", t.ID, map[string]any{
		"finding_id": fid,
		"steps":      stepNumbers(actions),
		"actions":    actionNames(actions),
		"jobs":       jobIDs,
		"reason":     strings.TrimSpace(r.PathValue("reason")),
	})
	_ = s.tickets.SystemEvent(ctx, t.ID, "rca_remediate",
		fmt.Sprintf("已批准并下发自愈动作（%d 步）：%s。执行完成后由司命自动验收",
			len(actions), strings.Join(actionNames(actions), "、")))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "jobs": jobIDs})
}

// createRemediationJob 按动作登记建一条作业 run 并入队。
//
// 为什么走 core_job_runs 而不是另起一套执行记录：执行面必须唯一。
// 「自愈派出去的重启」和「人手动发起的重启」落到同一张表、同一条 agent 通道、
// 同一套日志与审计 —— 否则「这台机器今天被重启过几次、是谁要求的」
// 要查两个地方，而事后追责时缺的正是那个汇总视图。
func (s *Server) createRemediationJob(ctx context.Context, id *Identity, t *ticket.Ticket,
	f *rca.Finding, spec rca.RemediationActionSpec, a rca.RemediationAction, host string) (string, error) {

	tpl, err := s.getTemplate(ctx, spec.Template)
	if err != nil {
		if errors.Is(err, errTemplateNotFound) {
			return "", fmt.Errorf("自愈模板 %s 不存在或已停用（seed 未跑或被人工禁用）", spec.Template)
		}
		return "", err
	}
	params, err := remediationParams(a)
	if err != nil {
		return "", err
	}
	// 参数按模板 schema 过一遍并填默认值：缺必填项要在这里报错，
	// 而不是让 agent 在执行时拿一个空的环境变量去跑。
	merged, err := mergeParams(tpl.Params, params)
	if err != nil {
		return "", err
	}

	paramsJSON, err := json.Marshal(merged)
	if err != nil {
		return "", err
	}
	targetsJSON, err := json.Marshal([]string{host})
	if err != nil {
		return "", err
	}

	// dry_run=false：自愈动作默认就是真干。模板里的 dry_run_default 也已设 false，
	// 这里再显式传一次，是因为决定执行器行为的是 spec 里那个值（见 withDryRun），
	// 显式传比依赖「两处默认值碰巧一致」更可预期。
	specJSON := withDryRun(tpl.Spec, false)

	// 一次自愈只下发**一台**机器：动作的 target 是具体资产（哪台机器/哪个服务），
	// 而作业通道是刻意支持 fan-out 的。用 fan-out 表达「一个动作一个目标」会让
	// 「这次自愈碰了哪几台」变成要展开 targets 才知道 —— 而司命验收正要这个清单。
	var runID string
	err = s.db.QueryRow(ctx, `
		INSERT INTO core_job_runs
			(title, template_id, executor, spec, params, targets, requester, requester_id, reason,
			 risk, idempotent, state, batch_size, fail_fast, timeout_sec, started_at)
		VALUES ($1,$2::uuid,$3,$4::jsonb,$5::jsonb,$6::jsonb,$7,$8,$9,$10,$11,'pending',1,false,300, now())
		RETURNING id::text`,
		remediationJobTitle(t, a), tpl.ID, tpl.Executor, specJSON, string(paramsJSON),
		string(targetsJSON), "自愈（"+f.RemediationApprovedBy+"）", id.ID,
		fmt.Sprintf("故障自愈：%s → %s", a.Action, a.Target),
		// 风险取模板的：模板由我们 seed，风险等级由它定，**不听模型对风险的
		// 自我评估**（模型说 low 而动作是重启时，风险体系就形同虚设 ——
		// 与 jobs.go 的同一条纪律）。
		tpl.Risk, tpl.Idempotent).Scan(&runID)
	if err != nil {
		return "", err
	}
	if err := s.enqueueRun(ctx, runID); err != nil {
		return runID, fmt.Errorf("作业已建但入队失败: %w", err)
	}
	return runID, nil
}

// failRemediation 把一次派发失败收口（写 finding 终态 + 时间线）。
func (s *Server) failRemediation(ctx context.Context, ticketID, findingID, reason string) {
	if err := s.rca.MarkRemediationFailed(ctx, findingID, reason); err != nil {
		logx.Ctx(ctx).Warn("落自愈失败状态失败", "err", err, "finding", findingID)
	}
	_ = s.tickets.SystemEvent(ctx, ticketID, "rca_remediation_failed", "自愈未下发："+reason)
}

func (s *Server) handleRejectRemediate(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		t, ok := s.rcaTicket(w, r, id, authz.RCAnalyze)
		if !ok {
			return
		}
		var req rejectReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		// 拒绝不需要 job:execute —— 什么都不执行的动作不该要求执行权限。
		// 要求它会把「我不想执行」变成一件没权限做的事，那很荒谬。
		if err := s.rca.MarkRemediationRejected(r.Context(), t.ID, r.PathValue("fid"),
			id.Email, strings.TrimSpace(req.Reason)); err != nil {
			s.writeRCAErr(w, r, t.ID, err, "拒绝自愈提案失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "rca.remediate.reject", "ticket", t.ID,
			map[string]any{"finding_id": r.PathValue("fid"), "reason": req.Reason})
		_ = s.tickets.SystemEvent(r.Context(), t.ID, "rca_rejected",
			"已拒绝自愈提案："+firstNonEmpty(strings.TrimSpace(req.Reason), "（未填写原因）"))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// writeRCAErr 把 rca 包的领域错误翻成 HTTP 状态。
//
// 抽出来是因为四个 handler（读/批/拒/验收）要回同一套映射，
// 各自写一遍肯定会在某个分支上分叉 —— 比如「没有提案」在一处是 404、
// 在另一处是 409，前端就得写两套判断。
func (s *Server) writeRCAErr(w http.ResponseWriter, r *http.Request, ticketID string, err error, logMsg string) {
	switch {
	case errors.Is(err, rca.ErrNotFound):
		writeErr(w, http.StatusNotFound, "调查记录不存在或不属于该工单")
	case errors.Is(err, rca.ErrRemediationNotFound):
		writeErr(w, http.StatusConflict, "该调查没有可执行的自愈提案")
	case errors.Is(err, rca.ErrRemediationState):
		writeErr(w, http.StatusConflict, "自愈提案当前状态不允许该操作："+err.Error())
	case errors.Is(err, rca.ErrDisabled):
		writeErr(w, http.StatusServiceUnavailable, "根因分析服务未配置")
	case errors.Is(err, rca.ErrVerifyNoActions):
		writeErr(w, http.StatusConflict, "没有已执行的动作，无法验收")
	case errors.Is(err, rca.ErrVerifyUnsupported):
		writeErr(w, http.StatusConflict, "当前引擎不支持自愈验收")
	default:
		logx.Ctx(r.Context()).Error(logMsg, "err", err, "ticket", ticketID)
		writeErr(w, http.StatusInternalServerError, "操作失败")
	}
}

// remediationTargets 按动作解析目标机器并做完全部校验。
//
// 返回值是「提案里的 target 原样」→ 归一化主机名 的映射。**键必须保留原样**：
// 司命验收要用提案里的 target 去拼 PromQL（`up{instance=~"<target>.*"}`），
// 换成归一化后的名字，会让「提案里写 FQDN、指标里标短名」这类对不上的情况
// 变得无法解释（而这正是运维最想从验收回执里看出来的事）。
//
// 两种校验（在线 + 有能力）放在同一次调用里：分成两次就会出现
// 「第一次说在线、第二次说没能力」的中间态，而那个中间态里机器可能刚好
// 升级了 agent —— 让人对着一份自相矛盾的报错去排查。
func (s *Server) remediationTargets(ctx context.Context, actions []rca.RemediationAction) (map[string]string, error) {
	out := make(map[string]string, len(actions))
	seen := make(map[string]bool, len(actions))
	hosts := make([]string, 0, len(actions))
	for _, a := range actions {
		if seen[a.Target] {
			continue
		}
		seen[a.Target] = true
		h := normHost(a.Target)
		if h == "" {
			return nil, fmt.Errorf("第 %d 步（%s）的 target %q 不是合法主机名",
				a.Step, a.Action, a.Target)
		}
		out[a.Target] = h
		hosts = append(hosts, h)
	}

	offline, err := s.checkTargetsOnline(ctx, hosts)
	if err != nil {
		return nil, fmt.Errorf("校验目标在线状态失败: %w", err)
	}
	if len(offline) > 0 {
		return nil, fmt.Errorf("以下目标没有在线 agent，自愈动作不能下发：%s。"+
			"机器恢复后再批准（提案会保留，不需要重新分析）", strings.Join(offline, "、"))
	}

	// 能力校验：用 unsupportedTargets 而不是自己查 capabilities ——
	// 那是作业域已经钉住的同一套判据（它知道 module 类模板要看 module:<name>）。
	// 自己写一份的话，将来加一种执行器就多一处漏改。
	exec, err := s.remediationExecutor(ctx, actions)
	if err != nil {
		return nil, err
	}
	if exec != "" {
		bad, err := s.unsupportedTargets(ctx, hosts, &JobTemplate{Executor: exec})
		if err != nil {
			return nil, fmt.Errorf("校验执行能力失败: %w", err)
		}
		if len(bad) > 0 {
			return nil, fmt.Errorf("以下机器缺少 %s 执行能力（在那些机器上重跑 install.sh 可补上）：%s",
				exec, strings.Join(bad, "、"))
		}
	}
	return out, nil
}

// remediationExecutor 取这批动作需要的执行器名（空 = 不用校验）。
//
// 当前登记的动作全是 shell，但这里仍**查注册表 + 模板**而不是硬编码 "shell"：
// 将来接上 tfrun 通道时，不校验就会把 terraform 作业派给没装 tfrun 的机器 ——
// 而那时报出来的是「作业失败」，离真正的原因很远。
func (s *Server) remediationExecutor(ctx context.Context, actions []rca.RemediationAction) (string, error) {
	need := ""
	for _, a := range actions {
		spec, ok := rca.LookupRemediationAction(a.Action)
		if !ok || spec.Template == "" {
			continue // 合法性前面已校验，这里只取能力名
		}
		tpl, err := s.getTemplate(ctx, spec.Template)
		if err != nil {
			return "", fmt.Errorf("读取自愈模板 %s 失败: %w", spec.Template, err)
		}
		if need == "" {
			need = tpl.Executor
		} else if need != tpl.Executor {
			// 一批动作需要不同执行器时，正确做法是按执行器分组派发。
			// 当前不存在这种情况，所以明确报错而不是「按第一个的能力校验」——
			// 后者会静默放行一批里能力不匹配的那些。
			return "", fmt.Errorf("一批自愈动作需要不同执行器（%s 与 %s），请分次批准", need, tpl.Executor)
		}
	}
	return need, nil
}

// remediationParams 把动作参数转成模板参数字典。
//
// **命令文本永远不由模型提供**：模板持有脚本，参数经校验后以环境变量
// （OPSHUB_<大写参数名>）注入（见 agent/src/modules.rs 的 env_name）。
// 这里只做「形状转换 + 明确拒绝非标量」。
func remediationParams(a rca.RemediationAction) (map[string]string, error) {
	params, err := rca.FlattenActionParams(a.Params)
	if err != nil {
		return nil, fmt.Errorf("第 %d 步（%s）参数不合法：%w", a.Step, a.Action, err)
	}
	return params, nil
}

func remediationJobTitle(t *ticket.Ticket, a rca.RemediationAction) string {
	return fmt.Sprintf("自愈 %s（%s）%s", a.Action, a.Target, t.Code)
}

func stepNumbers(actions []rca.RemediationAction) []int {
	out := make([]int, 0, len(actions))
	for _, a := range actions {
		out = append(out, a.Step)
	}
	return out
}

func actionNames(actions []rca.RemediationAction) []string {
	out := make([]string, 0, len(actions))
	for _, a := range actions {
		out = append(out, a.Action)
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) == "" {
		return b
	}
	return a
}
