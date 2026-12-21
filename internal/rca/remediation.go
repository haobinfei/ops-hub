package rca

// remediation.go 是自愈提案的**服务端闸门**：动作白名单、参数校验、
// 生命周期状态流转。
//
// 三条不可让步的约束（每一条都对应一种真实事故）：
//
//  1. **动作名与执行器都由服务端决定，不听模型的。**
//     神农输出的是 `action` + `executor` 两个字段。模型完全可能写
//     `action: "restart_unhealthy_pod", executor: "k8s_api"`（它以为有 k8s 通道），
//     也可能编一个 `action: "kill_everything"`。所以这里有一张
//     actionRegistry：名字必须命中、executor 必须与我们登记的一致，
//     不一致就整单拒绝并说明原因 —— 静默「纠正」会让模型持续以为它有那个通道。
//
//  2. **模型提供的命令文本永不执行。**
//     动作只带 `target` + `params`（键值），真正的命令由 core_job_templates 里的
//     服务端脚本持有，参数经校验后以环境变量注入。这跟作业域原有的纪律一致
//     （见 agent/src/modules.rs：参数走 OPSHUB_<参数名>，不做字符串拼接）。
//
//  3. **一次审批要么全批、要么全不批。**
//     提案里的 actions 是一个有先后关系的序列（先摘流再重启再挂回）。
//     只执行前半段等于把一个服务停掉不接回来 —— 比什么都不做更糟。
//     所以「部分支持」不是一种可选项：有任何一步的 executor 在当前平台
//     没有通道，整单就拒绝，并说明缺哪一步。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// RemediationActionSpec 服务端对某个动作的登记。
//
// 它回答的问题是「这个动作名在本平台里意味着什么」——
// 而不是「怎么执行」（那是模板的事）。
type RemediationActionSpec struct {
	// Executor 我们登记的执行器。与提案里模型自称的 executor 必须一致。
	Executor string
	// Template 走 host_agent 通道时的作业模板名（core_job_templates.name）。
	// 这是服务端持有命令文本的地方。
	Template string
	// Supported 当前平台有没有这条执行通道。
	Supported bool
	// Why 不支持的**具体原因**。不能写「暂不支持」——那句话对值班人没用，
	// 他需要知道「所以我该去做什么」。
	Why string
}

// actionRegistry 五个动作的白名单。**必须与 rca-agent/app/schemas/contract.py
// 的 AllowedActionType 逐字对齐**（internal/rca/remediation_contract_test.go 钉住）。
//
// 为什么在 Go 侧再登记一遍而不是直接用 Python 的枚举：
// 模型给的是**不可信输入**。Python 那边的 Literal 只在服务端自己生成提案时
// 起作用；提案一旦落库就成了外部数据，执行侧必须独立校验，
// 否则「上游改了枚举」会直接变成「我们执行了一个没被登记过的动作」。
var actionRegistry = map[string]RemediationActionSpec{
	"restart_unhealthy_pod": {
		Executor:  "host_agent",
		Template:  "rca.restart-service",
		Supported: true,
	},
	"host_clean_disk_logs": {
		Executor:  "host_agent",
		Template:  "rca.clean-disk-logs",
		Supported: true,
	},
	// 下面三个是**登记过但当前没有执行通道**的动作。
	//
	// 它们必须留在白名单里（而不是从 Go 侧删掉）：删掉的话，神农一开这三个方，
	// 用户看到的是「未知动作」——像模型胡说。而实际事实是「动作是对的，
	// 平台还没接那条通道」。这两句话对值班人完全是两种信息。
	//
	// 这也是为什么它们带 Why 而不是干脆静默忽略：拒绝要能解释。
	"service_drain_instance": {
		Executor:  "host_agent",
		Supported: false,
		Why: "平台没有负载均衡域（资产模型只有主机与服务，见 assets_infra.go），" +
			"无法确认该实例挂在哪个 LB、也无法把它挂回去。请在 LB 控制台摘流，" +
			"摘完再点重新分析。",
	},
	"scale_deployment_replicas": {
		Executor:  "k8s_api",
		Supported: false,
		Why: "平台没有 k8s 控制面通道（没有 kubeconfig、也没有支持 kubectl 的执行器），" +
			"派不出去。请在集群侧调整副本数。",
	},
	"rollback_last_release": {
		Executor:  "tfrun",
		Supported: false,
		Why: "tfrun 只接受「工作区 + 目标 ref」的 IaC 运行，平台还没有发布域（没有 release 记录，" +
			"无法回答「上一个版本是哪个」）。请在发布侧回滚，回来后点重新分析。",
	},
}

// LookupRemediationAction 查一个动作名的登记。
//
// 返回 ok=false 表示**未登记**（模型编的名字），与「登记过但不支持」是两回事：
// 前者要按「提案不可信」处理（连 actions 一起怀疑），后者只是缺通道。
func LookupRemediationAction(action string) (RemediationActionSpec, bool) {
	// 只 TrimSpace、不 ToLower：动作名是契约标识符，大小写不同就是不同字符串。
	// 顺手做大小写归一化的话，`Restart_Unhealthy_Pod` 会被当成合法输入，
	// 而真正的问题（上游改了大小写规范）就被吃掉了。
	spec, ok := actionRegistry[strings.TrimSpace(action)]
	return spec, ok
}

// KnownRemediationActions 列出全部已登记的动作名（供契约测试与文档）。
func KnownRemediationActions() []string {
	out := make([]string, 0, len(actionRegistry))
	for k := range actionRegistry {
		out = append(out, k)
	}
	return out
}

// RemediationRefusal 一次审批被拒的**理由**（不是错误码，是给人看的话）。
type RemediationRefusal struct {
	// Action 出问题的动作（多步时指出是哪一步）。空 = 整单层面的问题。
	Action string
	// Reason 拒绝原因。
	Reason string
}

func (r RemediationRefusal) Error() string {
	if r.Action == "" {
		return r.Reason
	}
	return fmt.Sprintf("第 %s 步：%s", r.Action, r.Reason)
}

// ValidateRemediationActions 校验提案里的动作序列，返回第一个拒绝理由。
//
// reqSteps 是人**实际勾选**的步骤号（1 起）。空 = 全批。
// 为什么允许部分勾选却仍要「全序列校验」：人可以只批前两步（比如先只做重启观察一下），
// 但被勾中的那几步自己必须合法 —— 而且支持性检查要按**被选中的子集**做，
// 不是按整个提案（提案里有一步是 k8s 动作、而人没勾它时，不该因此拒绝）。
func ValidateRemediationActions(plan *RemediationPlan, reqSteps []int) ([]RemediationAction, error) {
	if plan == nil || len(plan.Actions) == 0 {
		return nil, ErrRemediationNotFound
	}

	var picked []RemediationAction
	if len(reqSteps) == 0 {
		picked = plan.Actions
	} else {
		byStep := make(map[int]RemediationAction, len(plan.Actions))
		for _, a := range plan.Actions {
			byStep[a.Step] = a
		}
		seen := make(map[int]bool, len(reqSteps))
		for _, s := range reqSteps {
			if seen[s] {
				continue
			}
			seen[s] = true
			a, ok := byStep[s]
			if !ok {
				return nil, RemediationRefusal{
					Action: fmt.Sprintf("%d", s),
					Reason: "提案里没有这一步（步骤号必须在 actions[].step 里）",
				}
			}
			picked = append(picked, a)
		}
		// 按 step 排序，不按用户点击顺序：动作序列有先后关系，
		// 前端把勾选顺序传成乱序（比如先点了第 3 步）时，
		// 按点击顺序下发会把「先摘流再重启」执行成「先重启再摘流」。
		sortByStep(picked)
	}
	if len(picked) == 0 {
		return nil, RemediationRefusal{
			Reason: "至少要批准一个动作；一个都不批请改用「拒绝」",
		}
	}

	for _, a := range picked {
		name := strings.TrimSpace(a.Action)
		if name == "" {
			return nil, RemediationRefusal{Action: fmt.Sprintf("%d", a.Step), Reason: "动作名为空"}
		}
		spec, ok := LookupRemediationAction(name)
		if !ok {
			return nil, RemediationRefusal{
				Action: fmt.Sprintf("%d(%s)", a.Step, name),
				Reason: fmt.Sprintf("平台未登记该动作 %q。提案里的动作名必须是服务端白名单内的，"+
					"不能执行模型自造的名字（已知：%s）",
					name, strings.Join(KnownRemediationActions(), " / ")),
			}
		}
		if !spec.Supported {
			return nil, RemediationRefusal{
				Action: fmt.Sprintf("%d(%s)", a.Step, name),
				Reason: fmt.Sprintf("动作 %s 没有可用的执行通道：%s", name, spec.Why),
			}
		}
		// executor 必须与我们登记的一致。模型说 k8s_api 而动作该走 host_agent 时，
		// 拒绝而不是纠正 —— 纠正会让模型一直以为那条通道存在。
		if got := strings.TrimSpace(a.Executor); got != spec.Executor {
			return nil, RemediationRefusal{
				Action: fmt.Sprintf("%d(%s)", a.Step, name),
				Reason: fmt.Sprintf("动作 %s 的执行器应为 %s，提案里写的是 %q。"+
					"服务端按登记的执行器路由，不接受调用方（含模型）指定的通道",
					name, spec.Executor, got),
			}
		}
		if strings.TrimSpace(a.Target) == "" {
			return nil, RemediationRefusal{
				Action: fmt.Sprintf("%d(%s)", a.Step, name),
				Reason: "动作没有指定 target —— 不知道往哪台机器派",
			}
		}
	}
	return picked, nil
}

func sortByStep(as []RemediationAction) {
	for i := 1; i < len(as); i++ {
		for j := i; j > 0 && as[j].Step < as[j-1].Step; j-- {
			as[j], as[j-1] = as[j-1], as[j]
		}
	}
}

// FlattenActionParams 把动作参数转成模板要的 map[string]string（导出给 cored 用）。
func FlattenActionParams(in map[string]any) (map[string]string, error) {
	return flattedParams(in)
}

// flattedParams 把动作参数转成作业模板要的 map[string]string。
//
// 只接受标量（string / bool / number）。嵌套对象或数组一律**拒绝**而不是
// JSON 序列化塞进去：参数最终变成环境变量（OPSHUB_<参数名>），塞一个 JSON 串
// 进去，脚本里读到的是一坨没意义的东西 —— 而脚本很可能拿它当路径或服务名用，
// 报出来的错会离真正的原因很远。
func flattedParams(in map[string]any) (map[string]string, error) {
	out := make(map[string]string, len(in))
	for k, v := range in {
		switch t := v.(type) {
		case nil:
			// null 视为「没给」而不是空串：空串会被 mergeParams 当成
			// 「填了但是空的」，而必填校验恰恰是按空串判的。
			continue
		case string:
			out[k] = t
		case bool:
			out[k] = fmt.Sprintf("%t", t)
		case float64:
			// json.Unmarshal 到 any 的数字一律 float64。整数要按整数打印，
			// 否则 7 会变成 "7.000000"，而 keep_days 这类参数进了
			// `-mtime +7.000000` 会让 find 直接报错。
			if t == float64(int64(t)) {
				out[k] = fmt.Sprintf("%d", int64(t))
			} else {
				out[k] = fmt.Sprintf("%g", t)
			}
		case json.Number:
			out[k] = t.String()
		default:
			return nil, fmt.Errorf("参数 %s 不是标量（只能是字符串/数字/布尔）", k)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------- 状态流转

// MarkRemediationProposed 把提案置为「待审批」。
//
// 调查完成时（rca.run）已经在同一条 UPDATE 里写了 proposed，这个方法是给
// 「重复分析后提案变了」的补写路径用 —— 重跑会新建一条 finding，
// 所以它主要服务于手工数据修复与测试。
func (s *Service) MarkRemediationProposed(ctx context.Context, findingID string) error {
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding SET remediation_status = $2, remediation_error = '',
		       remediation_finished_at = NULL
		WHERE id = $1 AND remediation_status = ''`, findingID, RemediationProposed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrRemediationState
	}
	return nil
}

// findingScopeErr 校验一条调查是否属于这个入口的作用域。
//
// 工单入口（incidentID 为空）只认**工单级**调查：实例级调查的 ticket_id 只是宿主单，
// 放它进工单入口的后果是「人批了，动作执行了，结算只改宿主单」——其余成员工单
// 不被处理（静默缩窄）。实例入口只认**本实例**的调查：拿 A 实例的身份去批
// B 实例的提案，等于在一个从未被授权的作用域下发改线上系统的动作。
//
// 跨作用域（工单级 ↔ 实例级）返回 ErrScopeMismatch（用法不对，应去另一个页面）；
// 同一作用域但 id 对不上返回 ErrNotFound。与 acceptScoped 同一套口径。
func findingScopeErr(f *Finding, ticketID, incidentID string) error {
	if incidentID != "" {
		if f.IncidentID == incidentID {
			return nil
		}
		if f.IncidentID == "" {
			return ErrScopeMismatch
		}
		return ErrNotFound
	}
	if f.TicketID != ticketID {
		return ErrNotFound
	}
	if f.IncidentID != "" {
		return ErrScopeMismatch
	}
	return nil
}

// GetFinding 读一条**工单级**调查，并校验它属于这张单。
//
// 导出这个是为了让 cored 的审批接口在**批准之前**能先读到提案做校验
// （动作白名单、目标在线、执行器能力）。校验必须在占位之前完成 ——
// 先占位再校验的话，一条不合法的提案会把状态从 proposed 推到 approved
// 然后立刻要退回，而那个中间态是可见的（页面会闪一下「已批准」）。
func (s *Service) GetFinding(ctx context.Context, ticketID, findingID string) (*Finding, error) {
	return s.getFindingScoped(ctx, ticketID, "", findingID)
}

// GetIncidentFinding 读一条**实例级**调查，并校验它属于这个故障实例。
//
// 实例级自愈提案的审批入口挂在实例上（ADR 0002 Q6 自愈整组化）：结算会写回
// 整组未关闭工单，所以入口必须也是实例本身，否则一次「覆盖整组」的动作会
// 被某一张单的页面发起 —— 权限与覆盖面都会说两套话。
func (s *Service) GetIncidentFinding(ctx context.Context, incidentID, findingID string) (*Finding, error) {
	return s.getFindingScoped(ctx, "", incidentID, findingID)
}

func (s *Service) getFindingScoped(ctx context.Context, ticketID, incidentID, findingID string) (*Finding, error) {
	f, err := s.get(ctx, findingID)
	if err != nil {
		return nil, err
	}
	if err := findingScopeErr(f, ticketID, incidentID); err != nil {
		return nil, err
	}
	return f, nil
}

// ClaimRemediationApproval 把一条待批（或执行环节失败过）的提案占为「已批准」。
//
// **必须原子占位**（UPDATE ... WHERE remediation_status IN (...)）：
// 两个值班人同时点「批准」时，靠它保证只有一个人真的批上，
// 另一个人拿到 ErrRemediationState。不能先 get 再 update ——
// 那中间有一整个窗口可以用来双击。
//
// 允许从 failed 再批一次：执行失败的常见原因是「目标机器当时离线」，
// 那是个临时状况。不允许重试的话，值班人只能等下一次调查生成新提案 ——
// 而那次调查可能因为告警已恢复得出完全不同的结论，等于把重试做成了赌博。
// rolled_back / escalated / succeeded / rejected 不给重批：
// 前三个的后续动作（回滚、提级、收口）都已经发生了，再批一次会在
// 同一个工单上留下两条自相矛盾的自愈记录；rejected 是人明确说不做。
//
// 返回的 Finding 是**占位后重新读的**（而不是拿请求里的快照）：
// 并发下别处可能刚改过 needs_review / accepted_at 等字段，
// 拿快照去建作业等于按一份过时的事实行动。
func (s *Service) ClaimRemediationApproval(ctx context.Context, ticketID, findingID, email string) (*Finding, error) {
	return s.claimRemediationScoped(ctx, ticketID, "", findingID, email)
}

// ClaimIncidentRemediationApproval 把一条**实例级**调查的提案占为「已批准」。
//
// 与工单级共用同一个状态机与同一套允许状态（proposed/failed），差别只在
// 作用域条件：`incident_id = $2::uuid` 且要求它非空（NULL 在 = 里不成立，
// 天然把工单级调查挡在外面 —— 不会出现「拿实例入口批了一张单的提案」）。
func (s *Service) ClaimIncidentRemediationApproval(ctx context.Context, incidentID, findingID, email string) (*Finding, error) {
	return s.claimRemediationScoped(ctx, "", incidentID, findingID, email)
}

func (s *Service) claimRemediationScoped(ctx context.Context, ticketID, incidentID, findingID, email string) (*Finding, error) {
	if !s.Enabled() {
		return nil, ErrDisabled
	}
	// 作用域条件只来自两个白名单调用点（一个传 ticketID，一个传 incidentID），
	// 不是用户输入拼接。
	scopeCol, scopeVal := "ticket_id", ticketID
	if incidentID != "" {
		scopeCol, scopeVal = "incident_id", incidentID
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding
		SET remediation_status = $3, remediation_approved_by = $4, remediation_approved_at = now(),
		    remediation_error = '', remediation_finished_at = NULL, remediation_notified_at = NULL
		WHERE id = $1 AND `+scopeCol+` = $2::uuid
		  AND remediation_status = ANY($5::text[])`,
		findingID, scopeVal, RemediationApproved, email,
		[]string{RemediationProposed, RemediationFailed})
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		// 分不清是「不存在」「作用域不对」还是「状态不对」，就再查一次说清楚。
		// 直接回 ErrRemediationState 会让「工单填错了」显示成「状态不对」，
		// 前端于是去刷新列表 —— 而真正的问题是那条 finding 根本不属于这张单
		// （或属于另一个实例）。
		f, gerr := s.get(ctx, findingID)
		if gerr != nil {
			return nil, gerr
		}
		if err := findingScopeErr(f, ticketID, incidentID); err != nil {
			return nil, err
		}
		if f.Remediation == nil || len(f.Remediation.Actions) == 0 {
			return nil, ErrRemediationNotFound
		}
		return nil, fmt.Errorf("%w（当前 %s）", ErrRemediationState, f.RemediationStatus)
	}
	return s.get(ctx, findingID)
}

// SetRemediationActions 记录**人实际批准**的动作子集并转入 executing。
//
// 与 ClaimRemediationApproval 分两步是刻意的：中间那一步要建作业（可能要几百毫秒），
// 而 approved 态本身就是「已批准、作业在建」的意思 —— 把建作业放进同一个
// 事务里会让一次 HTTP 请求持有事务跨越外部调用（作业入队还要排队）。
// 分开的代价是要处理「approved 了但作业没建成」，那条路径由 MarkRemediationFailed 收口。
func (s *Service) SetRemediationActions(ctx context.Context, findingID string, actions []RemediationAction, jobIDs []string) error {
	raw, err := json.Marshal(actions)
	if err != nil {
		return err
	}
	jobs, err := json.Marshal(jobIDs)
	if err != nil {
		return err
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding
		SET remediation_status = $2, remediation_approved_actions = $3::jsonb,
		    remediation_job_ids = $4::jsonb, remediation_error = ''
		WHERE id = $1 AND remediation_status = $5`,
		findingID, RemediationExecuting, string(raw), string(jobs), RemediationApproved)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w（期望 approved，作业可能已被并发推进）", ErrRemediationState)
	}
	return nil
}

// MarkRemediationFailed 记失败并收口。reason 会原样进时间线与页面。
func (s *Service) MarkRemediationFailed(ctx context.Context, findingID, reason string) error {
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding
		SET remediation_status = $2, remediation_error = $3, remediation_finished_at = now()
		WHERE id = $1 AND remediation_status IN ($4, $5, $6)`,
		findingID, RemediationFailed, truncate(reason, 500),
		RemediationApproved, RemediationExecuting, RemediationVerifying)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrRemediationState
	}
	return nil
}

// MarkRemediationRejected 人工拒绝一张工单的提案。**终态**：拒绝过的提案不会再被执行，
// 要执行得等下次调查出新提案（重跑会新建 finding，天然隔离）。
func (s *Service) MarkRemediationRejected(ctx context.Context, ticketID, findingID, email, reason string) error {
	return s.markRemediationRejectedScoped(ctx, ticketID, "", findingID, email, reason)
}

// MarkIncidentRemediationRejected 人工拒绝一条**实例级**调查的提案（实例入口）。
func (s *Service) MarkIncidentRemediationRejected(ctx context.Context, incidentID, findingID, email, reason string) error {
	return s.markRemediationRejectedScoped(ctx, "", incidentID, findingID, email, reason)
}

func (s *Service) markRemediationRejectedScoped(ctx context.Context, ticketID, incidentID, findingID, email, reason string) error {
	if !s.Enabled() {
		return ErrDisabled
	}
	scopeCol, scopeVal := "ticket_id", ticketID
	if incidentID != "" {
		scopeCol, scopeVal = "incident_id", incidentID
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding
		SET remediation_status = $3, remediation_approved_by = $4, remediation_approved_at = now(),
		    remediation_error = $5, remediation_finished_at = now()
		WHERE id = $1 AND `+scopeCol+` = $2::uuid AND remediation_status = $6`,
		findingID, scopeVal, RemediationRejected, email, truncate(reason, 500), RemediationProposed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrRemediationState
	}
	return nil
}

// RemediationCandidate 一条等待推进的自愈记录（sweep 的输入）。
type RemediationCandidate struct {
	Finding   *Finding
	Status    string
	JobIDs    []string
	Actions   []RemediationAction
	CreatedAt time.Time
	UpdatedAt time.Time
}

// RemediationDue 取所有处在中间态的自愈记录。
//
// 读原表而不是维护一张队列表：中间态本来就少（部分索引只覆盖
// approved/executing/verifying 三态，见 0059），每 5 秒扫一次是常数级开销。
func (s *Service) RemediationDue(ctx context.Context) ([]RemediationCandidate, error) {
	rows, err := s.db.Query(ctx, `SELECT `+findingCols+`
		FROM rca_finding
		WHERE remediation_status IN ($1, $2, $3)
		ORDER BY remediation_approved_at NULLS LAST
		LIMIT 20`, RemediationApproved, RemediationExecuting, RemediationVerifying)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]RemediationCandidate, 0, 4)
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		c := RemediationCandidate{
			Finding: f, Status: f.RemediationStatus,
			JobIDs: f.RemediationJobIDs, Actions: f.RemediationApprovedActions,
		}
		c.CreatedAt = f.StartedAt
		if f.RemediationApprovedAt != nil {
			c.CreatedAt = *f.RemediationApprovedAt
		}
		c.UpdatedAt = c.CreatedAt
		out = append(out, c)
	}
	return out, rows.Err()
}

// SettleRemediation 落一个终态（含验收回执）。
//
// verify 为 nil 时写 NULL：验收没跑起来（服务不可用）与验收跑了但结论是
// 「失败」是两件事，页面要能分开显示 —— 都写空 JSON 的话，
// 「司命说没恢复」和「司命根本没说话」长得一样。
func (s *Service) SettleRemediation(ctx context.Context, findingID, status string, verify *VerifyResponse, note string) error {
	if !RemediationSettled(status) {
		return fmt.Errorf("%w: %s 不是终态", ErrRemediationState, status)
	}
	var verifyJSON []byte
	if verify != nil {
		verifyJSON, _ = json.Marshal(verify)
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding
		SET remediation_status = $2, remediation_verify = $3, remediation_error = $4,
		    remediation_finished_at = now()
		WHERE id = $1 AND remediation_status IN ($5, $6, $7)`,
		findingID, status, verifyJSON, truncate(note, 500),
		RemediationApproved, RemediationExecuting, RemediationVerifying)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// 已经收口过（或状态被人工改过）。不报错 —— sweep 是幂等的，
		// 并发两个 rcad 副本同时走到这里时，后到的那个什么都不用做。
		logx.Infof("自愈记录 %s 已不是中间态，跳过落终态 %s", findingID, status)
		return nil
	}
	return nil
}

// RemediationOriginalAsk 读一条 finding 当初的事实包（司命验收要用）。
func (s *Service) RemediationOriginalAsk(ctx context.Context, findingID string) (string, error) {
	var ask string
	err := s.db.QueryRow(ctx,
		`SELECT original_ask FROM rca_finding WHERE id = $1`, findingID).Scan(&ask)
	return ask, err
}

// ---------------------------------------------------------------- 终态通知

// RemediationNotice 一条待通知的自愈终态（cored 的通知 sweep 的输入）。
//
// 字段都是**通知要用的那句话**所需的最小集合，不是整个 Finding：
// 通知进程不需要提案全文，也不该因为某个 JSONB 解析失败而发不出去。
type RemediationNotice struct {
	FindingID string
	TicketID  string
	// IncidentID 非空 = 这条提案来自**实例级**调查（覆盖整组）。
	//
	// cored 的通知 sweep 靠它决定通知的落点：工单级提案指向那张单（动作记录在
	// 那张单的时间线里）；实例级提案指向故障实例（结算写回的是整组，指向宿主单
	// 会让值班以为「只有这一张单被改了」）。
	IncidentID string
	Status     string
	// Note 是给通知正文的一句话（失败原因 / 验收摘要）。
	// 由这里拼好而不是让 cored 自己拼：原因字段的口径（哪个为空时怎么退）
	// 只有 rca 包知道，两处各拼一遍必然分叉。
	Note string
	// SettledAt 落终态的时刻。它同时是**去重键的轮次**（unix 秒）——
	// 见 notify.Event.Round 的注释：同一条 finding 可以被重批后再次失败，
	// 两次都该通知，而它们之间只有时间戳是可用的身份。
	SettledAt time.Time
}

// remediationNoticeStatuses 需要通知的终态。
//
// 为什么是这三个：succeeded 会写根因并把单置为 resolved（走工单自己的通路，
// 再发一条等于同一件事说两遍）；rejected 是**人**刚亲手做的动作，
// 再通知一遍等于告诉他自己刚才点了什么。
var remediationNoticeStatuses = []string{
	RemediationFailed, RemediationRolledBack, RemediationEscalated,
}

// RemediationPendingNotices 取所有「已到终态但还没通知过」的自愈记录。
//
// 用 remediation_notified_at IS NULL 而不是内存里的"已发过"集合：
// cored 重启后内存集合就空了，那时要么重复发（值班被打扰到关掉通知），
// 要么干脆漏发。谁通知过必须是库里的事实（见 0059 的列注释）。
//
// LIMIT 是防御性的：正常情况下这个集合几乎永远是空的（终态落库后
// 下一次扫描就清掉了），真堆起来说明通知渠道挂了 —— 那种时候
// 一次发几十条也救不了人，反而把 cored 拖住。
func (s *Service) RemediationPendingNotices(ctx context.Context) ([]RemediationNotice, error) {
	rows, err := s.db.Query(ctx, `
		SELECT f.id::text, f.ticket_id::text, COALESCE(f.incident_id::text, ''), f.remediation_status,
		       COALESCE(f.remediation_error, ''),
		       COALESCE(f.remediation_verify->>'summary', ''),
		       COALESCE(f.remediation_finished_at, now())
		FROM rca_finding f
		WHERE f.remediation_notified_at IS NULL
		  AND f.remediation_status = ANY($1::text[])
		ORDER BY f.remediation_finished_at NULLS FIRST
		LIMIT 20`, remediationNoticeStatuses)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]RemediationNotice, 0, 4)
	for rows.Next() {
		var n RemediationNotice
		var errText, verifySummary string
		if err := rows.Scan(&n.FindingID, &n.TicketID, &n.IncidentID, &n.Status,
			&errText, &verifySummary, &n.SettledAt); err != nil {
			return nil, err
		}
		n.Note = remediationNoticeNote(n.Status, errText, verifySummary)
		out = append(out, n)
	}
	return out, rows.Err()
}

// remediationNoticeNote 组装终态通知里那句话。
//
// 三种终态要找的字段不同：
//
//	failed       → remediation_error（sweep 写的失败原因，人话）
//	rolled_back  → remediation_verify.summary（司命的验收结论：为什么说没恢复）
//	escalated    → 同上（提级的依据就是那次验收）
//
// 一律退回 remediation_error 是有意的：验收摘要缺失（司命没给 summary）时，
// 至少还能说清是哪个环节收口的，而不是给一句空的"自愈未完成"。
func remediationNoticeNote(status, errText, verifySummary string) string {
	pick := func(primary, fallback, empty string) string {
		if s := strings.TrimSpace(primary); s != "" {
			return s
		}
		if s := strings.TrimSpace(fallback); s != "" {
			return s
		}
		return empty
	}
	switch status {
	case RemediationFailed:
		return pick(errText, verifySummary, "执行环节失败（未记录原因）")
	case RemediationRolledBack:
		return pick(verifySummary, errText, "验收判定未恢复（司命未给出摘要）")
	case RemediationEscalated:
		return pick(verifySummary, errText, "验收判定未恢复且需要升级（司命未给出摘要）")
	default:
		// 调用方已经用 remediationNoticeStatuses 过滤过，走到这里说明
		// 两处清单分叉了。返回一句不含 status 的话，避免把内部状态值
		// 印到值班的通知里（那既看不懂也没法行动）。
		return pick(verifySummary, errText, "自愈已结束")
	}
}

// MarkRemediationNotified 记下这条终态已经通知过人（幂等标记）。
//
// 由 cored 的 sweep 在**发送成功之后**调用（不是之前）：先标再发的话，
// 发送失败这一轮就永远丢了 —— 标记已经写上，下一轮扫不到它。
// 与 quality_alert_sweep 的"先发后落库"是同一条纪律。
func (s *Service) MarkRemediationNotified(ctx context.Context, findingID string) error {
	_, err := s.db.Exec(ctx, `
		UPDATE rca_finding SET remediation_notified_at = now()
		WHERE id = $1 AND remediation_notified_at IS NULL`, findingID)
	return err
}

// JobTerminalState 一条作业 run 的终态。
type JobTerminalState struct {
	RunID string
	State string
	// FailedTasks 该 run 下失败/丢失的任务数（用于给验收结论加背景）。
	FailedTasks int
}

// Terminal 该 run 是否已到终态。
func (j JobTerminalState) Terminal() bool {
	switch j.State {
	case "succeeded", "failed", "partial", "canceled":
		return true
	}
	return false
}

// RemediationJobs 查自愈派出的作业当前状态。
//
// 直接在 rca 包里查 core_job_runs：这两个表属于**同一个执行面**（都无法回滚的
// 副作用动作），而 rca 包本来就直读 core_incidents / core_tickets 做症状反推与
// 入队（见 trigger 的 anchor_up_count 子查询）。真正的跨包纪律约束的是
// 「业务写操作要收在拥有该表的包里」（如 ticket.Store），读不是同一种风险。
//
// 未知 id 不报错、按不存在处理：作业可能被人删了（级联删除）或库刚清过。
// 此时应按「查不到状态」处理 —— 由调用方的超时兜底收口，而不是让整个 sweep 挂掉。
func (s *Service) RemediationJobs(ctx context.Context, jobIDs []string) (map[string]JobTerminalState, error) {
	out := make(map[string]JobTerminalState, len(jobIDs))
	if len(jobIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT r.id::text, r.state,
		       (SELECT count(*) FROM core_job_tasks t
		        WHERE t.run_id = r.id AND t.state IN ('failed','lost'))
		FROM core_job_runs r WHERE r.id = ANY($1::uuid[])`, jobIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var j JobTerminalState
		if err := rows.Scan(&j.RunID, &j.State, &j.FailedTasks); err != nil {
			return nil, err
		}
		out[j.RunID] = j
	}
	return out, rows.Err()
}

// RemediationAllTerminal 所有作业是否都已到终态，以及是否有任意一条成功。
//
// 返回 (done, anyOK)：
//   - done=false：还有在跑的，继续等。
//   - done=true, anyOK=false：全部失败/取消 → 不验收（没有东西可验），直接记失败。
//   - done=true, anyOK=true：至少一条成功 → 去验收。**即使有别的失败也去验**：
//     「重启服务失败」和「磁盘清理成功但指标仍没回来」是两回事，
//     真正要回答的问题是「症状消失了没有」，那只能由司命查指标回答。
func RemediationAllTerminal(jobs map[string]JobTerminalState, want []string) (done, anyOK bool) {
	for _, id := range want {
		j, ok := jobs[id]
		if !ok {
			// 查不到 = 不该一直等下去（等一个不存在的作业必然超时）。
			// 但也不能当成成功：标为 done 且 anyOK 不成立时，调用方会按
			// 「作业全失败」收口，说明里带上「作业记录不存在」。
			continue
		}
		if !j.Terminal() {
			return false, false
		}
		if j.State == "succeeded" {
			anyOK = true
		}
	}
	return true, anyOK
}
