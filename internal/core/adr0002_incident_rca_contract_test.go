package core

// ADR 0002 Q6 第三条「RCA 按实例整组一次」的接线契约测试。
//
// 这一层挡的是「代码写了但永远不生效」的高危形态：
//   - 方法/路由写了没挂 → 功能等于不存在
//   - 迁移列写了但 SQL 没引用 / SQL 引用了没建的列 → 真连库 500
//   - 实例级调查不带 incident_id → 退化成工单级，两份结论互相打架
//   - 证据包取的是宿主单那几条告警而不是整组 → 覆盖范围缩水且页面看不出

import (
	"os"
	"strings"
	"testing"
)

// readRCASrc 读 internal/rca 下的源文件（本包内没有现成的读 rcа 文件的 helper）。
func readRCASrc(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../rca/" + name)
	if err != nil {
		t.Fatalf("读不到 ../rca/%s: %v", name, err)
	}
	return string(b)
}

// funcBodyRCA 切出一个函数的函数体（到下一个顶层 func 之前）。
func funcBodyRCA(t *testing.T, src, sig string) string {
	t.Helper()
	i := strings.Index(src, sig)
	if i < 0 {
		t.Fatalf("源码里找不到 %s —— 是不是被改名/删了？", sig)
	}
	rest := src[i+len(sig):]
	if j := strings.Index(rest, "\nfunc "); j >= 0 {
		return rest[:j]
	}
	return rest
}

// TestIncidentRCARoutesAreWired 断言实例级 RCA 的整条 HTTP 链路。
func TestIncidentRCARoutesAreWired(t *testing.T) {
	srv := readCoreFile(t, "server.go")
	for _, want := range []string{
		`"GET /api/v1/incidents/{id}/rca"`,
		`"POST /api/v1/incidents/{id}/rca"`,
		`"POST /api/v1/incidents/{id}/rca/{fid}/accept"`,
		"s.handleListIncidentRCA", "s.handleTriggerIncidentRCA", "s.handleAcceptIncidentRCA",
	} {
		if !strings.Contains(srv, want) {
			t.Errorf("server.go 缺 %q —— 实例级 RCA 的入口断了", want)
		}
	}
	api := readCoreFile(t, "rca_api.go")
	// 三个 handler 都必须过 rcaIncident 的实例存在 + 团队判权
	for _, sig := range []string{
		"func (s *Server) handleListIncidentRCA(",
		"func (s *Server) handleTriggerIncidentRCA(",
		"func (s *Server) handleAcceptIncidentRCA(",
	} {
		body := funcBody(t, api, sig)
		if !strings.Contains(body, "s.rcaIncident(") {
			t.Errorf("%s 必须调 rcaIncident 判权（不能只要求登录）", sig)
		}
	}
	// 权限分两档：读 ticket:read、触发/采纳 rca:analyze
	if !strings.Contains(funcBody(t, api, "func (s *Server) handleListIncidentRCA("), "authz.TicketRead") {
		t.Error("看结论要 ticket:read（值班都能看）")
	}
	for _, sig := range []string{
		"func (s *Server) handleTriggerIncidentRCA(",
		"func (s *Server) handleAcceptIncidentRCA(",
	} {
		if !strings.Contains(funcBody(t, api, sig), "authz.RCAnalyze") {
			t.Errorf("%s 必须判 rca:analyze（会消耗模型额度、会改结论）", sig)
		}
	}

	// 前端：api.js 有调用 + Alert.vue 抽屉有入口（否则后端能力没人点得到）
	js := readWebFile(t, "../../web/src/lib/api.js")
	for _, want := range []string{
		"/api/v1/incidents/${id}/rca", "triggerIncidentRCA", "acceptIncidentRCA",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("api.js 缺 %q —— 前端调不到实例级 RCA", want)
		}
	}
	vue := readWebFile(t, "../../web/src/views/Alert.vue")
	if !strings.Contains(vue, "api.incidentRCA(") || !strings.Contains(vue, "runIncidentRCA") {
		t.Error("Alert.vue 实例抽屉没有实例级 RCA 入口 —— 后端能力没人点得到")
	}
}

// TestIncidentRCAStorageShape 断言「宿主单 + incident_id 覆盖面」这个落表策略。
//
// 两个并行的活跃唯一索缺一不可：实例级唯一索引缺了，同一实例会被排多次；
// 工单级索引若被改成带 incident_id，工单级并发保护就失效了。
func TestIncidentRCAStorageShape(t *testing.T) {
	m62 := readMigrationFile(t, "0062_rca_incident_scope.sql")
	if !strings.Contains(m62, "incident_id uuid REFERENCES core_incidents(id)") {
		t.Error("0062 必须给 rca_finding 加 incident_id 列（覆盖面的标记）")
	}
	if !strings.Contains(m62, "rca_incident_active_uniq") ||
		!strings.Contains(m62, "WHERE incident_id IS NOT NULL AND status IN ('pending', 'running')") {
		t.Error("0062 必须有实例级活跃唯一索引（同实例同时只允许一条 pending/running）")
	}
	// 不新建实例级 finding 表（理由见 0062 头注释）
	if strings.Contains(m62, "CREATE TABLE") {
		t.Error("0062 不该新建表 —— 调查的其余机制都按「一条 finding 挂一张工单」写的，新表要各写两套")
	}

	// findingCols / scanFinding 必须都带 incident_id（否则 DB 查询扫出来恒为空）
	src := readRCASrc(t, "rca.go")
	if !strings.Contains(src, "incident_id::text,") {
		t.Error("findingCols 必须取 incident_id —— 缺了它 ListByIncident 的结果看不出覆盖面")
	}
	if !strings.Contains(src, "&incidentID") {
		t.Error("scanFinding 必须把 incident_id 扫进 Finding.IncidentID")
	}
}

// TestInstanceTriggerCarriesIncidentID 断言三条建 finding 的路径里
// 实例级那条真的把 incident_id 写了进去、并按实例作用域撞键。
func TestInstanceTriggerCarriesIncidentID(t *testing.T) {
	src := stripLineComments(readRCASrc(t, "rca.go"))
	body := funcBodyRCA(t, src, "func (s *Service) triggerScoped(")
	if !strings.Contains(body, "incident_id") {
		t.Error("triggerScoped 的 INSERT 必须带 incident_id 列 —— 漏了它实例级调查会退化成工单级")
	}
	if !strings.Contains(body, "NULLIF($6::text, '')::uuid") {
		t.Error("incident_id 是可空 uuid 列：空串必须显式转 NULL（插空串是语法错误，不是 NULL）")
	}
	// 撞 23505 时按作用域切换，不能总按 ticket_id 找（同一张宿主单上可能
	// 还有别的工单级调查在排队）
	if !strings.Contains(body, "scopeCol") || !strings.Contains(body, "incident_id") {
		t.Error("撞唯一键提升排队中那条时必须按 incidentID 是否为空切换作用域列")
	}

	// runDue 必须把 incident_id 领出来并传给 run（否则实例级调查按工单级跑）
	due := funcBodyRCA(t, src, "func (s *Service) runDue(")
	if !strings.Contains(due, "COALESCE(f.incident_id::text, '')") {
		t.Error("runDue 的 RETURNING 必须带 incident_id —— 漏了实例级调查会按工单级证据跑")
	}
	if !strings.Contains(due, "s.run(j.id, j.ticketID, j.incidentID)") {
		t.Error("runDue 必须把 incidentID 传进 run()")
	}
}

// TestInstanceRCAEvidenceAndWriteback 断言实例级调查的证据面与写回范围。
func TestInstanceRCAEvidenceAndWriteback(t *testing.T) {
	// 证据包取整组告警（不是宿主单那几条）
	prompt := stripLineComments(readRCASrc(t, "prompt.go"))
	if !strings.Contains(prompt, "s.tickets.AlertsByIncident(ctx, incidentID)") {
		t.Error("buildAskScoped 的实例级分支必须取 AlertsByIncident —— 取宿主单告警等于覆盖范围缩水")
	}
	// 本组告警要从 sibling/upstream 里排掉（否则 prompt 里出现两遍，模型以为在发现重复证据）
	for _, sig := range []string{
		"func (s *Service) siblingAlertsOf(",
		"func (s *Service) upstreamAlertsOf(",
	} {
		b := funcBodyRCA(t, prompt, sig)
		if !strings.Contains(b, "IS DISTINCT FROM $5::uuid") {
			t.Errorf("%s 必须排除本组告警（t.incident_id IS DISTINCT FROM $5::uuid）", sig)
		}
	}
	// 采纳写回整组
	rcasrc := stripLineComments(readRCASrc(t, "rca.go"))
	accept := funcBodyRCA(t, rcasrc, "func (s *Service) acceptScoped(")
	if !strings.Contains(accept, "SetRootCauseByIncident") {
		t.Error("acceptScoped 的实例级路径必须走 SetRootCauseByIncident（写回整组未关闭工单）")
	}
	if !strings.Contains(accept, "f.IncidentID != incidentID") {
		t.Error("实例入口必须校验 finding.IncidentID 归属（否则能拿 A 实例的结论写到 B 实例上）")
	}
	// SetRootCauseByIncident 自身要锁多行有序、写整组
	trca := readCoreFile(t, "ticket/rca.go")
	write := funcBody(t, trca, "func (s *Store) SetRootCauseByIncident(")
	for _, want := range []string{"incident_id = $1::uuid", "FOR UPDATE", "ORDER BY id", "rca_accepted"} {
		if !strings.Contains(write, want) {
			t.Errorf("SetRootCauseByIncident 必须含 %q（整组写回 + 留痕）", want)
		}
	}
}

// TestIncidentFindingsEnterRemediationScoped 钉住「实例级自愈整组化」（ADR 0002 Q6）。
//
// 2026-12-21 放开：两半都补齐了才敢放开 ——
//
//	① 审批入口按作用域分开：GetFinding / ClaimRemediationApproval /
//	   MarkRemediationRejected 是工单入口（只认工单级），
//	   GetIncidentFinding / ClaimIncidentRemediationApproval /
//	   MarkIncidentRemediationRejected 是实例入口（只认本实例）；
//	   跨作用域返 ErrScopeMismatch → 409，不静默缩窄。
//	② 结算按 f.IncidentID 分流到整组写回（SettleRemediationByIncident /
//	   EscalateByIncident / IncidentSystemEventAs），不是只改宿主单。
//
// 曾经的门「run() 里 incidentID == \"\" 才落 proposed」必须已经拆掉：
// 留着它实例级提案永远进不了待审批，整组化等于没有入口。
func TestIncidentFindingsEnterRemediationScoped(t *testing.T) {
	src := stripLineComments(readRCASrc(t, "rca.go"))
	body := funcBodyRCA(t, src, "func (s *Service) run(")
	if strings.Contains(body, `incidentID == ""`) {
		t.Error("run() 里 incidentID == \"\" 的闸必须拆掉 —— 实例级提案要能进 proposed（审批/结算已按作用域分流）")
	}
	if !strings.Contains(body, "remediationStatus = RemediationProposed") {
		t.Error("run() 必须仍然把 eligible 且有动作的提案落成 proposed")
	}

	// ① 审批入口按作用域分开：rca 包要有两个作用域的读/占位/拒绝
	rem := stripLineComments(readRCASrc(t, "remediation.go"))
	for _, sig := range []string{
		"func (s *Service) GetFinding(",
		"func (s *Service) GetIncidentFinding(",
		"func (s *Service) ClaimRemediationApproval(",
		"func (s *Service) ClaimIncidentRemediationApproval(",
		"func (s *Service) MarkRemediationRejected(",
		"func (s *Service) MarkIncidentRemediationRejected(",
	} {
		if !strings.Contains(rem, sig) {
			t.Errorf("remediation.go 缺 %s —— 两种作用域必须各有入口", sig)
		}
	}
	if !strings.Contains(rem, "ErrScopeMismatch") {
		t.Error("作用域校验必须区分 ErrScopeMismatch（跨作用域）与 ErrNotFound（id 对不上）")
	}
	// 占位与拒绝的 UPDATE 必须按作用域列走，不能写死 ticket_id
	claim := funcBodyRCA(t, rem, "func (s *Service) claimRemediationScoped(")
	if !strings.Contains(claim, "scopeCol") || !strings.Contains(claim, `"incident_id"`) {
		t.Error("claimRemediationScoped 必须按作用域切换 ticket_id / incident_id 列")
	}
	rej := funcBodyRCA(t, rem, "func (s *Service) markRemediationRejectedScoped(")
	if !strings.Contains(rej, "scopeCol") || !strings.Contains(rej, `"incident_id"`) {
		t.Error("markRemediationRejectedScoped 必须按作用域切换 ticket_id / incident_id 列")
	}

	// ② 结算按 f.IncidentID 分流到整组写回
	sw := stripLineComments(readRCASrc(t, "remediation_sweep.go"))
	sv := funcBodyRCA(t, sw, "func (s *Service) settleVerified(")
	for _, want := range []string{"f.IncidentID", "SettleRemediationByIncident("} {
		if !strings.Contains(sv, want) {
			t.Errorf("settleVerified 必须按 f.IncidentID 分流到整组写回（缺 %q）", want)
		}
	}
	// 提级整组走 escalateTicket 的实例分支（settleVerified 只是按结果分派，不直接调）
	if !strings.Contains(funcBodyRCA(t, sw, "func (s *Service) escalateTicket("), "EscalateByIncident(") {
		t.Error("escalateTicket 对实例级提案必须调 EscalateByIncident（整组提级）")
	}
	if !strings.Contains(funcBodyRCA(t, sw, "func (s *Service) scopeNote("),
		"IncidentSystemEventAs(") {
		t.Error("实例级留痕必须写整组时间线（IncidentSystemEventAs）")
	}
	if !strings.Contains(funcBodyRCA(t, sw, "func (s *Service) settleFailed("), "scopeNote(") {
		t.Error("实例级失败也必须写整组时间线（scopeNote 分流）")
	}

	// 整组写回的两个方法必须在 ticket 包（跨包不写表）
	trca := readCoreFile(t, "ticket/rca.go")
	for _, sig := range []string{
		"func (s *Store) SettleRemediationByIncident(",
		"func (s *Store) EscalateByIncident(",
	} {
		if !strings.Contains(trca, sig) {
			t.Errorf("ticket/rca.go 缺 %s —— 整组结算不能散在 rca 包里写裸 SQL", sig)
		}
	}
	// 整组 resolve 必须一个事务、锁多行有序、只动未关闭的单、逐单留痕
	settle := funcBody(t, trca, "func (s *Store) SettleRemediationByIncident(")
	for _, want := range []string{
		"incident_id = $1::uuid AND status <> 'closed'", "FOR UPDATE", "ORDER BY id",
		"rca_remediated", "status = 'resolved'",
	} {
		if !strings.Contains(settle, want) {
			t.Errorf("SettleRemediationByIncident 必须含 %q（整组写回 + 留痕）", want)
		}
	}
	esc := funcBody(t, trca, "func (s *Store) EscalateByIncident(")
	for _, want := range []string{"FOR UPDATE", "ORDER BY id", "rca_escalate", "severity = 'S1'"} {
		if !strings.Contains(esc, want) {
			t.Errorf("EscalateByIncident 必须含 %q（整组提级 + 留痕）", want)
		}
	}

	// ③ HTTP：实例级审批/拒绝两条路由 + 两个 handler 过 rcaIncident 判权
	srv := readCoreFile(t, "server.go")
	for _, want := range []string{
		`"POST /api/v1/incidents/{id}/rca/{fid}/remediate"`,
		`"POST /api/v1/incidents/{id}/rca/{fid}/reject"`,
		"s.handleIncidentRemediateRCA", "s.handleIncidentRejectRemediate",
	} {
		if !strings.Contains(srv, want) {
			t.Errorf("server.go 缺 %q —— 实例级自愈审批入口断了", want)
		}
	}
	remCore := stripLineComments(readCoreFile(t, "rca_remediate.go"))
	for _, sig := range []string{
		"func (s *Server) handleIncidentRemediateRCA(",
		"func (s *Server) handleIncidentRejectRemediate(",
	} {
		if !strings.Contains(funcBody(t, remCore, sig), "s.rcaIncident(") {
			t.Errorf("%s 必须调 rcaIncident 判权（不能只要求登录）", sig)
		}
	}
	// 审批人仍要两级权限（rca:analyze + job:execute），与工单入口同档
	if !strings.Contains(funcBody(t, remCore, "func (s *Server) handleIncidentRemediateRCA("), "authz.JobExecute") {
		t.Error("实例级自愈审批也必须判 job:execute（自愈通过作业通道下发）")
	}
	// 审批流程必须走作用域化的 rca 入口，不能写死 ticket 版
	approve := funcBody(t, remCore, "func (s *Server) approveRemediation(")
	for _, want := range []string{"s.getScopedFinding(", "s.claimScopedRemediation("} {
		if !strings.Contains(approve, want) {
			t.Errorf("approveRemediation 必须调 %s（按作用域分流）", want)
		}
	}
	reject := funcBody(t, remCore, "func (s *Server) rejectRemediation(")
	if !strings.Contains(reject, "s.rejectScopedRemediation(") {
		t.Errorf("rejectRemediation 必须按作用域分流（rejectScopedRemediation）")
	}
	// 跨作用域错误必须翻成 409，不能掉进 500
	if !strings.Contains(funcBody(t, remCore, "func (s *Server) writeRCAErr("), "rca.ErrScopeMismatch") {
		t.Error("writeRCAErr 必须处理 rca.ErrScopeMismatch（否则跨作用域审批只看到「操作失败」）")
	}

	// ④ 通知按作用域指向页面（实例级指实例、工单级指工单）
	nt := stripLineComments(readCoreFile(t, "remediation_notify_sweep.go"))
	notifyBody := funcBody(t, nt, "func (s *Server) notifyRemediation(")
	if !strings.Contains(notifyBody, "n.IncidentID") ||
		!strings.Contains(notifyBody, "s.incidentURL(n.IncidentID)") {
		t.Error("自愈终态通知必须按 n.IncidentID 指向实例页（实例级提案结算的是整组）")
	}
}

// TestNoSilentScopeNarrowing 钉住「工单页不能把实例级调查采纳成一张单」这条静默失效。
//
// 宿主单让实例级 finding 的 ticket_id 就是某张单 —— 不设防的话，
// List(ticketID) 会把它列到工单页，那页的「采纳」走 Accept（只写这一张单），
// 于是覆盖整组的结论被悄悄缩成一张单的根因，其余成员工单还是空根因，
// 而页面上完全看不出区别。
func TestNoSilentScopeNarrowing(t *testing.T) {
	src := stripLineComments(readRCASrc(t, "rca.go"))
	// ① 工单视图不列实例级调查
	lb := funcBodyRCA(t, src, "func (s *Service) listBy(")
	if !strings.Contains(lb, `col == "ticket_id"`) || !strings.Contains(lb, "incident_id IS NULL") {
		t.Error("listBy 的工单视图必须排除实例级调查（incident_id IS NULL）—— " +
			"否则实例级结论会出现在工单页并被误采纳成一张单")
	}
	// ② 工单入口拒绝采纳实例级调查
	acc := funcBodyRCA(t, src, "func (s *Service) acceptScoped(")
	if !strings.Contains(acc, "ErrScopeMismatch") {
		t.Error("acceptScoped 必须拒绝跨作用域采纳（工单入口采纳实例级 / 实例入口采纳工单级）")
	}
	// ③ 两个 HTTP 入口都把这个错误翻成 409（不能掉进 500）
	api := readCoreFile(t, "rca_api.go")
	for _, sig := range []string{
		"func (s *Server) handleAcceptRCA(",
		"func (s *Server) handleAcceptIncidentRCA(",
	} {
		if !strings.Contains(funcBody(t, api, sig), "rca.ErrScopeMismatch") {
			t.Errorf("%s 必须处理 rca.ErrScopeMismatch（否则前端只看到「采纳失败」）", sig)
		}
	}
}

// TestRerunPathIsInstanceAware 断言重跑链路不会把实例级调查降级或重复入队。
//
// 这一组是最容易漏的：实例级调查本身能跑（evidence/写回都对），但重跑
// 扫描仍按 ticket_id 分组、入队不带 incident_id —— 下一次证据变化时
// 排出来的是一条工单级调查，调查范围悄悄缩水。
func TestRerunPathIsInstanceAware(t *testing.T) {
	worker := stripLineComments(readRCASrc(t, "rerun_worker.go"))
	// 工单级扫描必须排除「实例下已有实例级 finding」的单
	if !strings.Contains(funcBodyRCA(t, worker, "func (s *Service) scanRerunCandidates("),
		"WHERE x.incident_id = t.incident_id") {
		t.Error("scanRerunCandidates 必须排除已有实例级调查的实例 —— 否则同一次故障跑两遍")
	}
	// 实例级扫描必须独立存在，且按 incident_id 找最近一次调查
	incScan := funcBodyRCA(t, worker, "func (s *Service) scanIncidentRerunCandidates(")
	if !strings.Contains(incScan, "DISTINCT ON (incident_id)") {
		t.Error("scanIncidentRerunCandidates 必须按 incident_id 分组取最近一次实例级调查")
	}
	if !strings.Contains(incScan, "WHERE x.incident_id = i.id AND x.status IN ('pending', 'running')") {
		t.Error("scanIncidentRerunCandidates 必须排除已有活跃实例级调查的实例")
	}
	// enqueueRerun 必须带 incident_id
	if !strings.Contains(funcBodyRCA(t, worker, "func (s *Service) enqueueRerun("),
		"incident_id") {
		t.Error("enqueueRerun 的 INSERT 必须带 incident_id —— 漏了实例级重跑会降级成工单级")
	}
	if !strings.Contains(funcBodyRCA(t, worker, "func (s *Service) enqueueRerun("),
		"NULLIF($6::text, '')::uuid") {
		t.Error("enqueueRerun 的 incident_id 必须空串转 NULL（可空 uuid 列插空串会报语法错）")
	}
	// stale 判定对实例级要看整组告警
	if !strings.Contains(funcBodyRCA(t, worker, "func (s *Service) markRunningStale("),
		"t.incident_id = f.incident_id") {
		t.Error("markRunningStale 对实例级调查必须看整组告警 —— 只看宿主单会漏判证据变化")
	}
	// 预算按作用域算
	if !strings.Contains(funcBodyRCA(t, worker, "func (s *Service) recentAutoRuns("),
		"incident_id") {
		t.Error("recentAutoRuns 必须支持按实例统计（否则同组 5 张单各跑 3 次绕过配额）")
	}
	// enqueueNew 的工单级路径也要排除已有实例级调查的实例
	rcasrc := stripLineComments(readRCASrc(t, "rca.go"))
	enqNew := funcBodyRCA(t, rcasrc, "func (s *Service) enqueueNew(")
	if !strings.Contains(enqNew, "f.incident_id IS NOT NULL AND f.incident_id = t.incident_id") {
		t.Error("enqueueNew 的工单级路径必须排除已有实例级调查的实例 —— 否则同一次故障跑两遍")
	}
	if !strings.Contains(enqNew, "INSERT INTO rca_finding (ticket_id, incident_id,") {
		t.Error("enqueueNew 必须先按实例入队（incident_id 非空，挂宿主单）")
	}
}
