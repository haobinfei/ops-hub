package rca

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// ---------- 生命周期状态的两个纯函数 ----------

// TestRemediationSettledAndActive 钉住「哪些状态是终态、哪些是中间态」。
//
// 这两个函数决定 sweep 会不会去碰一条记录。判错的两个方向后果都很难查：
//
//	把一个终态当成中间态 → 每 5 秒扫一遍、永远查不到作业，最后被超时兜底
//	  改成 failed。一条已经被人工按回滚说明处理的单，被系统改写成「执行失败」。
//	把一个中间态当成终态 → sweep 永不再碰它，页面永远显示「执行中」，
//	  值班人一直等一个不会发生的动作，而这期间没人处理故障。
//
// 还要钉住两者**互补且不重叠**：中间态之外的终态与"空"必须分得清
// （空 = 无提案，不能进任何一边）。
func TestRemediationSettledAndActive(t *testing.T) {
	cases := []struct {
		status  string
		settled bool
		active  bool
	}{
		{RemediationProposed, false, false}, // 等人批，sweep 不该碰
		{RemediationApproved, false, true},
		{RemediationExecuting, false, true},
		{RemediationVerifying, false, true},
		{RemediationSucceeded, true, false},
		{RemediationRolledBack, true, false},
		{RemediationEscalated, true, false},
		{RemediationFailed, true, false},
		{RemediationRejected, true, false},
		{"", false, false},         // 无提案 / 老数据
		{"ok", false, false},       // 拼错的状态：两边都不认，sweep 不该碰
		{"PROPOSED", false, false}, // 大小写不同就是另一个字符串
	}
	for _, c := range cases {
		if got := RemediationSettled(c.status); got != c.settled {
			t.Errorf("RemediationSettled(%q) = %v，期望 %v", c.status, got, c.settled)
		}
		if got := RemediationActive(c.status); got != c.active {
			t.Errorf("RemediationActive(%q) = %v，期望 %v", c.status, got, c.active)
		}
		if c.settled && c.active {
			t.Errorf("状态 %q 同时被判为终态与中间态 —— 两者必须互斥", c.status)
		}
	}
}

// TestSettledStatusSetIsExactlyFive 防止"加了个新终态但两边清单没同步"。
//
// 直接列出全部终态，而不是只检查上面表里那几条：新增终态时若忘了更新
// RemediationSettled，上面的表会因为"没写这一行"而照样全绿。
func TestSettledStatusSetIsExactlyFive(t *testing.T) {
	want := []string{
		RemediationSucceeded, RemediationRolledBack, RemediationEscalated,
		RemediationFailed, RemediationRejected,
	}
	if len(want) != 5 {
		t.Fatal("终态清单被改了 —— 这个测试的意图是钉住总数量，计数本身也要跟着改")
	}
	all := []string{
		RemediationProposed, RemediationApproved, RemediationExecuting,
		RemediationVerifying, RemediationSucceeded, RemediationRolledBack,
		RemediationEscalated, RemediationFailed, RemediationRejected,
	}
	for _, s := range all {
		if RemediationSettled(s) != inList(want, s) {
			t.Errorf("状态 %q 的终态判定与预期清单不符", s)
		}
	}
}

func inList(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

// ---------- 动作白名单 ----------

// TestRegistryCoversBothSupportStates 白名单里必须同时有「支持」与「不支持」两类。
//
// 为什么值得钉住：不支持的动作**必须留在白名单里**（带具体 Why），
// 而不是从 Go 侧删掉。删掉的话神农开方时值班看到的是「平台未登记该动作」（像模型胡说），
// 而事实是「动作是对的，平台还没接那条通道」—— 这两句话对值班人完全不同。
//
// 反过来，如果所有动作都变成 Supported，说明有人为了让审批通过而
// 把通道状态改成了 true —— 那是更坏的事：会真的往一个不存在的执行器派作业。
func TestRegistryCoversBothSupportStates(t *testing.T) {
	var supported, unsupported int
	for name, spec := range actionRegistry {
		if spec.Executor == "" {
			t.Errorf("动作 %q 没登记 Executor —— 服务端按登记的执行器路由，缺了就无从校验提案", name)
		}
		if spec.Supported {
			supported++
			if spec.Template == "" {
				t.Errorf("已支持的动作 %q 没登记 Template —— "+
					"命令文本由服务端模板持有（不接受模型给的命令），缺了就没东西可执行", name)
			}
			if spec.Why != "" {
				t.Errorf("已支持的动作 %q 不该带 Why（%q）：Why 是给拒绝理由用的", name, spec.Why)
			}
		} else {
			unsupported++
			if spec.Why == "" {
				t.Errorf("不支持的动作 %q 没登记 Why —— 拒绝必须能解释。"+
					"写「暂不支持」也不行，值班需要知道「所以我该去做什么」", name)
			}
			if strings.Contains(spec.Why, "暂不支持") || strings.Contains(spec.Why, "暂未支持") {
				t.Errorf("动作 %q 的 Why 写成「暂不支持」—— 那句话对值班人没用", name)
			}
		}
	}
	if supported == 0 {
		t.Error("一个已支持的动作都没有 —— 自愈功能等于不存在")
	}
	if unsupported == 0 {
		t.Error("所有动作都被标成已支持 —— 有人为了让审批通过而改了通道状态。" +
			"会给不存在的执行器派作业")
	}
}

// TestLookupIsCaseSensitive 动作名是**契约标识符**，不做大小写归一化。
//
// 顺手 ToLower 的话，`Restart_Unhealthy_Pod` 会被当成合法输入 ——
// 而真正的问题（上游改了大小写规范、两侧契约开始漂移）被静默吃掉，
// 直到某天执行到一半才炸。
func TestLookupIsCaseSensitive(t *testing.T) {
	if _, ok := LookupRemediationAction("restart_unhealthy_pod"); !ok {
		t.Error("正确的动作名应该查得到")
	}
	if _, ok := LookupRemediationAction("Restart_Unhealthy_Pod"); ok {
		t.Error("大小写不同就是不同字符串，不该被归一化后放行")
	}
	if _, ok := LookupRemediationAction("restart_unhealthy_pod "); !ok {
		t.Error("首尾空白应被容忍（TrimSpace）—— 那是传输噪声，不是契约变更")
	}
	if _, ok := LookupRemediationAction("kill_everything"); ok {
		t.Error("未登记的动作必须查不到 —— 模型自造的名字不能被当成合法输入")
	}
}

// TestUnsupportedActionRejectedWithWhy 不支持的动作要给出**具体的**拒绝理由。
func TestUnsupportedActionRejectedWithWhy(t *testing.T) {
	plan := &RemediationPlan{Eligible: true, Actions: []RemediationAction{{
		Step: 1, Action: "scale_deployment_replicas", Executor: "k8s_api",
		Target: "prod-cluster"}}}
	_, err := ValidateRemediationActions(plan, nil)
	if err == nil {
		t.Fatal("没有 k8s 通道的动作必须被拒绝")
	}
	msg := err.Error()
	// 理由里必须出现"我该去做什么"，而不只是"不支持"。
	if !strings.Contains(msg, "k8s") {
		t.Errorf("拒绝理由里没说清缺的是什么通道：%q", msg)
	}
	if !strings.Contains(msg, "集群侧") {
		t.Errorf("拒绝理由里没给出「那我该做什么」：%q", msg)
	}
}

// ---------- 审批校验：允许部分勾选，但被选中的必须合法 ----------

// TestValidateAllowsSubsetButChecksOnlyPicked 是这套校验里最容易写错的一条。
//
// 提案里有一步是 k8s 动作（平台没通道），而人**没勾它**时不该因此拒绝整单：
// 他可能只想先做第一步观察一下。反过来，勾中了就会拒绝 —— 因为任何
// 有不支持动作的子集都不该被下发。
//
// 写错方向的两个后果：
//
//	按整份提案校验 → 提案里只要有一处缺通道，连能做的步骤也批不了，
//	  自愈对这个平台等于完全不可用。
//	完全不校验子集 → 勾中了不支持的动作被静默跳过，人以为执行了。
func TestValidateAllowsSubsetButChecksOnlyPicked(t *testing.T) {
	plan := &RemediationPlan{Eligible: true, Actions: []RemediationAction{
		{Step: 1, Action: "host_clean_disk_logs", Executor: "host_agent", Target: "node-1"},
		// 第二步没有执行通道（k8s_api）
		{Step: 2, Action: "scale_deployment_replicas", Executor: "k8s_api", Target: "prod"},
	}}

	// 只勾第 1 步 → 允许
	picked, err := ValidateRemediationActions(plan, []int{1})
	if err != nil {
		t.Fatalf("只勾了可执行的那一步却被拒绝：%v —— "+
			"按整份提案校验会让自愈在这个平台完全不可用", err)
	}
	if len(picked) != 1 || picked[0].Step != 1 {
		t.Errorf("应只返回被勾中的那一步，得到 %+v", picked)
	}

	// 勾第 2 步 → 拒绝，且理由要指到那一步
	_, err = ValidateRemediationActions(plan, []int{2})
	if err == nil {
		t.Fatal("勾中了没有通道的动作必须被拒绝 —— 否则人以为执行了")
	}
	var ref RemediationRefusal
	if !asRefusal(err, &ref) {
		t.Fatalf("拒绝理由应是 RemediationRefusal（供接口返回 400 与结构化展示），得到 %T", err)
	}
	if !strings.Contains(ref.Action, "2") {
		t.Errorf("拒绝理由要指出是第几步出的问题，得到 %q", ref.Action)
	}
}

// TestValidateSortsByStepNotClickOrder 动作序列有先后关系。
//
// 前端把勾选顺序传成乱序（先点了第 3 步）时，按点击顺序下发会把
// 「先摘流再重启」执行成「先重启再摘流」—— 而这两件事的后果完全不同。
func TestValidateSortsByStepNotClickOrder(t *testing.T) {
	plan := &RemediationPlan{Eligible: true, Actions: []RemediationAction{
		{Step: 1, Action: "host_clean_disk_logs", Executor: "host_agent", Target: "node-1"},
		{Step: 2, Action: "host_clean_disk_logs", Executor: "host_agent", Target: "node-2"},
		{Step: 3, Action: "host_clean_disk_logs", Executor: "host_agent", Target: "node-3"},
	}}
	// 传成乱序：3, 1, 2
	picked, err := ValidateRemediationActions(plan, []int{3, 1, 2})
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range picked {
		if a.Step != i+1 {
			t.Fatalf("返回的动作必须按 step 升序，得到 %+v —— "+
				"按点击顺序下发会把有先后的动作执行成乱序", picked)
		}
	}
}

// TestValidateRefusesEmptySelection 一个都不勾不是"全不批"的写法。
//
// 空 reqSteps 在语义上是**全批**（见 ValidateRemediationActions 的注释）。
// 所以"人一个都不想执行"必须走明确的拒绝接口，而不是"传个空数组" ——
// 后者会把"我什么都不想做"变成"全都做"。
func TestValidateRefusesEmptySelection(t *testing.T) {
	plan := &RemediationPlan{Eligible: true, Actions: []RemediationAction{
		{Step: 1, Action: "host_clean_disk_logs", Executor: "host_agent", Target: "n1"},
	}}
	if picked, err := ValidateRemediationActions(plan, nil); err != nil || len(picked) != 1 {
		t.Fatalf("空 reqSteps 应表示全批，得到 picked=%+v err=%v", picked, err)
	}
	// 没有提案时不能"全批"一个空集合
	if _, err := ValidateRemediationActions(nil, nil); err == nil {
		t.Error("没有提案时必须返回 ErrRemediationNotFound，不能当成「批了 0 步」")
	}
	if _, err := ValidateRemediationActions(&RemediationPlan{}, nil); err == nil {
		t.Error("提案里没有动作时必须返回 ErrRemediationNotFound")
	}
}

// TestValidateRejectsExecutorMismatch **不静默纠正**是这套校验的核心约束之一。
//
// 模型很可能写 `action: restart_unhealthy_pod, executor: k8s_api`
// （它以为有 k8s 通道）。静默"纠正"成 host_agent 会让模型一直以为
// 那条通道存在；而且服务端按登记的执行器路由，纠正等于替模型做了一次
// 它没被授权做的判断。
func TestValidateRejectsExecutorMismatch(t *testing.T) {
	plan := &RemediationPlan{Eligible: true, Actions: []RemediationAction{{
		Step: 1, Action: "restart_unhealthy_pod", Executor: "k8s_api", Target: "node-1"}}}
	_, err := ValidateRemediationActions(plan, nil)
	if err == nil {
		t.Fatal("执行器与登记不符必须被拒绝，不能静默纠正")
	}
	msg := err.Error()
	if !strings.Contains(msg, "host_agent") {
		t.Errorf("拒绝理由里要写清**正确的**执行器是什么（否则没人知道该改成什么）：%q", msg)
	}
}

// TestValidateRejectsUnknownAction 模型自造的动作名要按"提案不可信"处理。
func TestValidateRejectsUnknownAction(t *testing.T) {
	plan := &RemediationPlan{Eligible: true, Actions: []RemediationAction{{
		Step: 1, Action: "kill_everything", Executor: "host_agent", Target: "node-1"}}}
	_, err := ValidateRemediationActions(plan, nil)
	if err == nil {
		t.Fatal("未登记的动作必须被拒绝 —— 绝不能执行模型自造的名字")
	}
	// 理由里要列出已知动作，让人能对照出"它是编的"。
	if !strings.Contains(err.Error(), "restart_unhealthy_pod") {
		t.Errorf("拒绝理由里应列出平台已知的动作名供对照：%q", err.Error())
	}
}

// TestValidateRejectsMissingTarget 没有 target 就不知道该往哪台机器派。
func TestValidateRejectsMissingTarget(t *testing.T) {
	plan := &RemediationPlan{Eligible: true, Actions: []RemediationAction{{
		Step: 1, Action: "host_clean_disk_logs", Executor: "host_agent", Target: "  "}}}
	if _, err := ValidateRemediationActions(plan, nil); err == nil {
		t.Error("target 为空必须被拒绝 —— 不知道往哪台机器派")
	}
}

// TestValidateRejectsUnknownStep 步骤号必须在提案里存在。
func TestValidateRejectsUnknownStep(t *testing.T) {
	plan := &RemediationPlan{Eligible: true, Actions: []RemediationAction{{
		Step: 1, Action: "host_clean_disk_logs", Executor: "host_agent", Target: "n1"}}}
	if _, err := ValidateRemediationActions(plan, []int{1, 7}); err == nil {
		t.Error("勾了一个提案里不存在的步骤号必须被拒绝（前端状态可能已过期）")
	}
}

// asRefusal 是 errors.As 的薄封装（测试里用，避免到处写 var + 断言）。
func asRefusal(err error, target *RemediationRefusal) bool {
	r, ok := err.(RemediationRefusal)
	if !ok {
		// 指针形式也算（调用方可能用 %w 包过一层，那种情况不该出现在这里）
		if rp, okp := err.(*RemediationRefusal); okp {
			r = *rp
			ok = true
		}
	}
	if ok {
		*target = r
	}
	return ok
}

// ---------- 参数摊平 ----------

// TestFlattenActionParamsIntegerNotFloat 钉住"整数不能印成 7.000000"。
//
// json.Unmarshal 到 any 的数字一律 float64，顺手 fmt.Sprintf("%v", 7.0)
// 会得到 "7"，但 %f 会得到 "7.000000"。而 keep_days 这类参数进了
// `find -mtime +7.000000` 会让 find 直接报错 —— 错误信息离真正的原因很远。
func TestFlattenActionParamsIntegerNotFloat(t *testing.T) {
	out, err := FlattenActionParams(map[string]any{
		"path":      "/var/log",
		"keep_days": float64(7), // JSON 里的 7 就是这个类型
		"force":     true,
		"ratio":     float64(0.5),      // 真正的小数要保留
		"as_number": json.Number("42"), // json.Number 也要能处理
	})
	if err != nil {
		t.Fatal(err)
	}
	if out["keep_days"] != "7" {
		t.Errorf("整数必须印成 7，得到 %q —— "+
			"印成 7.000000 会让 `-mtime +7.000000` 直接报错", out["keep_days"])
	}
	if out["force"] != "true" {
		t.Errorf("布尔应印成 true，得到 %q", out["force"])
	}
	if out["ratio"] != "0.5" {
		t.Errorf("小数应保留，得到 %q", out["ratio"])
	}
	if out["as_number"] != "42" {
		t.Errorf("json.Number 应原样保留，得到 %q", out["as_number"])
	}
}

// TestFlattenActionParamsRejectsNested 嵌套对象/数组必须**拒绝**，不能序列化塞进去。
//
// 参数最终变成环境变量（OPSHUB_<参数名>）。塞一个 JSON 串进去，
// 脚本里读到的是一坨没意义的东西 —— 而脚本很可能拿它当路径或服务名用，
// 报出来的错会离真正的原因很远。
func TestFlattenActionParamsRejectsNested(t *testing.T) {
	_, err := FlattenActionParams(map[string]any{"paths": []any{"/a", "/b"}})
	if err == nil {
		t.Error("数组参数必须被拒绝，不能 JSON 序列化后当环境变量塞进脚本")
	}
	if !strings.Contains(err.Error(), "paths") {
		t.Errorf("拒绝理由里要指出是哪个参数：%v", err)
	}
	_, err = FlattenActionParams(map[string]any{"opts": map[string]any{"a": 1}})
	if err == nil {
		t.Error("嵌套对象参数必须被拒绝")
	}
}

// TestFlattenActionParamsNullIsOmitted null 视为"没给"，而不是空串。
//
// 空串会被 mergeParams 当成"填了但是空的"，而必填校验恰恰是按空串判的 ——
// 于是"没给"和"给了一个空值"变成同一件事，必填门形同虚设。
func TestFlattenActionParamsNullIsOmitted(t *testing.T) {
	out, err := FlattenActionParams(map[string]any{"path": nil, "keep_days": "7"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out["path"]; ok {
		t.Error("值为 null 的参数该被省略（视为没给），而不是变成空串")
	}
	if out["keep_days"] != "7" {
		t.Errorf("其余参数应照常通过，得到 %+v", out)
	}
}

// ---------- 终态通知的正文取材 ----------

// TestRemediationNoticeNotePicksRightField 钉住"三种终态各从哪个字段取材"。
//
// 通知正文里那句"是什么原因"是这个功能唯一的信息量所在。取错字段的后果
// 不是报错，而是给值班一句**看起来合理但没有信息**的话：
//
//	rolled_back 取了 remediation_error → 显示"验收判定未恢复"，而人真正
//	  需要的是司命那句"复查了哪些指标、为什么说没恢复"。少了它，值班
//	  无法判断该不该真的回滚 —— 只能凭猜。
//	failed 取了 verify summary → 那时验收根本没跑起来，那个字段必然是空的，
//	  于是正文变成一句空话。
func TestRemediationNoticeNotePicksRightField(t *testing.T) {
	cases := []struct {
		status    string
		errText   string
		verifySum string
		want      string
	}{
		// failed：主取失败原因（sweep 写的人话）
		{RemediationFailed, "自愈作业全部失败或取消", "", "自愈作业全部失败或取消"},
		// failed 而原因缺失：退回验收摘要（虽然通常为空），最后兜底一句
		{RemediationFailed, "", "", "执行环节失败（未记录原因）"},
		// rolled_back：主取司命的验收结论（为什么说没恢复）
		{RemediationRolledBack, "落终态时的备注", "复查 6 个指标，磁盘仍低于 5%",
			"复查 6 个指标，磁盘仍低于 5%"},
		{RemediationRolledBack, "落终态时的备注", "", "落终态时的备注"},
		{RemediationRolledBack, "", "", "验收判定未恢复（司命未给出摘要）"},
		// escalated：同 rolled_back（提级的依据就是那次验收）
		{RemediationEscalated, "", "重启后 30 秒内连接数再次打满",
			"重启后 30 秒内连接数再次打满"},
		{RemediationEscalated, "", "", "验收判定未恢复且需要升级（司命未给出摘要）"},
	}
	for _, c := range cases {
		got := remediationNoticeNote(c.status, c.errText, c.verifySum)
		if got != c.want {
			t.Errorf("remediationNoticeNote(%q, %q, %q) = %q，期望 %q",
				c.status, c.errText, c.verifySum, got, c.want)
		}
	}
}

// TestRemediationNoticeNoteNeverEmpty 任何输入组合都不能产出空正文。
//
// 空正文的通知等于没通知：值班看到一条"自愈未完成 · T-xxx"而正文空白，
// 不知道发生了什么、也不知道该做什么。所以兜底句是必需的，
// 不是"顺手加的礼貌"。
func TestRemediationNoticeNoteNeverEmpty(t *testing.T) {
	statuses := []string{RemediationFailed, RemediationRolledBack,
		RemediationEscalated, RemediationSucceeded, "莫名其妙的取值", ""}
	for _, st := range statuses {
		for _, errText := range []string{"", "   ", "\n"} {
			for _, sum := range []string{"", "   "} {
				if got := remediationNoticeNote(st, errText, sum); strings.TrimSpace(got) == "" {
					t.Errorf("status=%q err=%q sum=%q 产出了空正文 —— "+
						"空正文的通知等于没通知", st, errText, sum)
				}
			}
		}
	}
}

// TestRemediationNoticeStatusesAreExactlyTheThreeTerminals 防两处清单分叉。
//
// remediationNoticeStatuses（要通知哪些终态）与 rca.RemediationSettled
// （哪些是终态）是两个概念，允许不同 —— succeeded 与 rejected 是终态但
// **不通知**（前者走 resolved 通路、后者是人刚亲手做的动作）。
//
// 但它们必须显式对齐：往终态清单里加了新状态时，得有人决定它要不要通知。
// 默认"不通知"会让新状态静默地不发（而它可能正需要人处理）。
func TestRemediationNoticeStatusesAreExactlyTheThreeTerminals(t *testing.T) {
	want := []string{RemediationFailed, RemediationRolledBack, RemediationEscalated}
	if len(remediationNoticeStatuses) != len(want) {
		t.Fatalf("要通知的终态清单长度变了（%d → %d）："+
			"新增终态时必须显式决定它要不要通知人",
			len(want), len(remediationNoticeStatuses))
	}
	for _, w := range want {
		if !inList(remediationNoticeStatuses, w) {
			t.Errorf("%q 应在待通知终态清单里", w)
		}
	}
	// 反向：succeeded / rejected 绝不能被塞进来。
	for _, banned := range []string{RemediationSucceeded, RemediationRejected} {
		if inList(remediationNoticeStatuses, banned) {
			t.Errorf("%q 不该通知：前者走 resolved 通路（会是同一件事说两遍），"+
				"后者是人刚亲手做的动作（再通知等于告诉他自己点了什么）", banned)
		}
	}
}

// TestFindingScopeErr 钉住「一条调查在这个入口算不算数」的判据。
//
// 这不是排版：工单入口若放行了实例级调查，人批下动作后结算只会改宿主单
// （静默缩窄）；实例入口若放行了别的实例的调查，等于拿一个从未被授权的
// 作用域去发改线上系统的动作。
//
// 两种失败要分开说：跨作用域（工单级 ↔ 实例级）是 ErrScopeMismatch →
// 页面能提示「请去另一个页面审批」；同作用域但 id 对不上是 ErrNotFound。
func TestFindingScopeErr(t *testing.T) {
	const (
		t1   = "11111111-1111-1111-1111-111111111111"
		t2   = "22222222-2222-2222-2222-222222222222"
		incA = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		incB = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	)
	ticketL := &Finding{TicketID: t1}
	ticketI := &Finding{TicketID: t1, IncidentID: incA}
	cases := []struct {
		name      string
		f         *Finding
		ticketID  string
		incident  string
		wantNil   bool
		wantErrIs error
	}{
		{"工单入口 · 工单级调查 · 同单", ticketL, t1, "", true, nil},
		{"工单入口 · 工单级调查 · 别的单", ticketL, t2, "", false, ErrNotFound},
		{"工单入口 · 实例级调查（宿主单）", ticketI, t1, "", false, ErrScopeMismatch},
		{"实例入口 · 实例级调查 · 同实例", ticketI, "", incA, true, nil},
		{"实例入口 · 实例级调查 · 别的实例", ticketI, "", incB, false, ErrNotFound},
		{"实例入口 · 工单级调查", ticketL, "", incA, false, ErrScopeMismatch},
	}
	for _, c := range cases {
		err := findingScopeErr(c.f, c.ticketID, c.incident)
		if c.wantNil {
			if err != nil {
				t.Errorf("%s：期望 nil，实际 %v", c.name, err)
			}
			continue
		}
		if !errors.Is(err, c.wantErrIs) {
			t.Errorf("%s：期望 %v，实际 %v", c.name, c.wantErrIs, err)
		}
	}
}
