package core

// 重启类计数（PRD 05 #11 / PRD 02 US-204）的**接线**断言。
//
// 这一轮的失效方式与 #2 形状相同：判据与展示分散在四个层，
// 任何一段断掉都**不报错**，只是"这块好像没做"：
//
//	faulttree 分档纯函数          → route 没调用它        → 阈值永远只是页面上的说明文字
//	事件表统计（唯一事实来源）     → 读接口另查一遍        → 页面的数与分档的数分叉
//	时间线降噪判据                → onFiring 仍每次写     → 一晚上刷几百条评论
//	读接口下发 restart            → 前端两个页面没渲染    → 功能等于没做
//
// 而且本项目没有真连库测试（#19 待做），所以只能断言"关键调用确实出现了"。
// 断言看着笨，挡住的正是"写完了但没通电"。

import (
	"strings"
	"testing"
)

// TestRouteActuallyTiersRestartRules 断言 route 真的调用了平台分档。
//
// 没有这条：faulttree.RestartNotify 写了、测试钉得很牢、页面上还显示着
// 「1~3 次 evidence / >10 次 S1」这张只读表 —— 而分诊路径从来不调用它。
// 于是"每个 Pod 重启都建单"这条投诉一点没变，且没有任何报错。
func TestRouteActuallyTiersRestartRules(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "ticket/ingest.go"), "func (s *Store) route(")
	if !strings.Contains(body, "faulttree.IsRestartRule(") {
		t.Error("route 里必须先用 faulttree.IsRestartRule 判断是不是重启类：\n" +
			"少了它，所有规则都会走分档，非重启类告警会被按\"窗口内触发次数\"误降为证据")
	}
	if !strings.Contains(body, "s.applyRestartTier(") {
		t.Error("route 里必须调用 s.applyRestartTier：\n" +
			"少了它，US-501 的分档阈值永远只是页面上的一段只读说明文字，" +
			"分诊行为与改造前完全一样（每个 Pod 重启都建单）")
	}
}

// TestRestartTierUsesThePureFunction 断言分档走的是 faulttree.RestartNotify，
// 而不是在 ticket 包里重写一套次数阈值。
//
// 一份判据两处实现是本项目明令禁止的：页面显示的阈值来自 faulttree，
// 若这里再写一遍 `count > 10`，两处迟早漂移成"说明说 >10、实际按 >5 判"。
func TestRestartTierUsesThePureFunction(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "ticket/ingest.go"), "func (s *Store) applyRestartTier(")
	if !strings.Contains(body, "faulttree.RestartNotify(") {
		t.Error("applyRestartTier 必须调用 faulttree.RestartNotify —— " +
			"分档阈值只能有一处实现（PRD 05 §六.3 的落点就是它）")
	}
	if !strings.Contains(body, "faulttree.RestartWindow") {
		t.Error("分档理由里必须带上 faulttree.RestartWindow 的窗口：" +
			"页面要写\"近 N 分钟\"，两处各写一个 5 分钟迟早分叉")
	}
}

// TestRestartTierIsAppliedToEverySurface 断言平台建议的严重度在建单前
// **一次性套用**，而不是在各自的 INSERT 里再判断一次。
//
// 一张单的严重度出现在三处：incident 通知、core_tickets.severity、
// core_ticket_alerts.severity。漏掉任一处就会出现"单子是 S1、通知说 S2"，
// 而两处代码单看都对。
func TestRestartTierIsAppliedToEverySurface(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "ticket/ingest.go"), "func (s *Store) Ingest(")
	if !strings.Contains(body, "severityRank(") {
		t.Error("Ingest 里必须在分诊后统一套用严重度覆盖（severityRank 比较）：\n" +
			"否则 S1 分档改不动单子的 severity，通知与页面会各说各话")
	}
	// 覆盖必须发生在 Resolve 之前：incident 通知带的是 ev.Severity，
	// 晚于它套用的话通知里还是旧级别。
	sev := strings.Index(body, "severityRank(")
	inc := strings.Index(body, "s.incidents.Resolve(")
	if sev >= 0 && inc >= 0 && sev > inc {
		t.Error("严重度覆盖必须写在 s.incidents.Resolve 之前：\n" +
			"Resolve 之后套用的话，incident 升级通知里带的是旧严重度")
	}
}

// TestTimelineIsNotSpammedByFlaps 断言压制分支只在状态变化时写时间线。
//
// 改造前每压一次写一条：一条每 3 分钟抖一次的告警一晚上能刷几百条评论，
// 把"谁什么时候动过这张单"淹掉。而"干脆不写"又会被 US-203 否掉。
func TestTimelineIsNotSpammedByFlaps(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "ticket/ingest.go"), "func (s *Store) onFiring(")
	if !strings.Contains(body, "ShouldNoteFlap(") {
		t.Error("onFiring 的压制分支必须用 ShouldNoteFlap 决定要不要写时间线：\n" +
			"少了它，每一次压制都写一条评论 —— 时间线被刷屏（US-204 的验收点之一）")
	}
	// 判据必须来自 UPDATE ... RETURNING 的**旧值**：先 SELECT 再 UPDATE 的话，
	// 两个 worker 会读到同样的旧值、各自决定写，又变成两条。
	if !strings.Contains(body, "RETURNING flap_count - 1") {
		t.Error("必须用 UPDATE ... RETURNING 取到压制**前**的 flap_count：\n" +
			"上一版本的并发下会重复判定「第一次压制」，不写挂锁就会重放两条")
	}
}

// TestRestartSummaryComesFromEventStream 断言重启次数派生自事件表，
// 而不是新增一个计数列。
//
// 用户 2026-12-10 拍板「单源派生，不新建表」：引擎边沿触发，
// core_alert_events 每条 firing 就是一次真实的"起来了"，它本来就是
// 这件事的唯一事实来源。另存一列等于把同一件事实存两份，迟早对不上。
func TestRestartSummaryComesFromEventStream(t *testing.T) {
	src := readCoreFile(t, "ticket/restart.go")
	if !strings.Contains(src, "FROM core_alert_events") {
		t.Error("重启汇总必须从 core_alert_events 派生（用户拍板的单源方案）：" +
			"改用计数列会让\"页面的次数\"与\"分档的次数\"变成两套判据")
	}
	// 两次查询（count 拿准数 + LIMIT 拿明细）是刻意的：一条疯狂抖动的告警
	// 一小时能有上万条，全量拉回来只为了数个数不值得；Count 又必须准（它决定分档）。
	if !strings.Contains(src, "count(*)::int FROM core_alert_events") {
		t.Error("Count 必须用 count(*) 独立查：明细有 LIMIT，" +
			"拿明细长度当次数会把\"已截断\"静默变成\"只有这么多次\" —— 而次数决定分档")
	}
	if !strings.Contains(src, "faulttree.RestartWindow") {
		t.Error("窗口必须用 faulttree.RestartWindow：与分档同一个常量，" +
			"两处各写一个 5 分钟会出现\"页面 7 次、却按 10 次判了 S1\"")
	}
}

// TestIncidentRestartSummaryDedupes 断言实例级汇总做了去重。
//
// 同一 fingerprint 可能同时挂在该实例的多张单上（历史单 + 当前单），
// 不去重会把同一次重启数成两次 —— 次数直接翻倍，而页面上看不出哪里错了。
func TestIncidentRestartSummaryDedupes(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "ticket/restart.go"), "func (s *Store) IncidentRestartSummary(")
	if !strings.Contains(body, "SELECT DISTINCT") {
		t.Error("实例级重启汇总必须 SELECT DISTINCT：\n" +
			"同一 fingerprint 挂在多张单上时，同一次重启会被数成多次，次数翻倍而无人察觉")
	}
	if !strings.Contains(body, "faulttree.IsRestartRule(") {
		t.Error("实例级汇总必须在 Go 里用 faulttree.IsRestartRule 过滤规则名：" +
			"写进 SQL 就会与 faulttree 那份判据漂移（分档认、页面不认）")
	}
}

// TestRestartIsExposedToBothPages 断言两个页面都拿到了数据。
//
// 后端算得再对，页面不渲染就等于没做。**逐文件**断言而不是整文件 grep：
// #2 已经栽过一次 —— 整文件 grep 在"只删了一处调用"时依然命中，测试全绿
// 而症状正是"列表标了、点进去没有"。
func TestRestartIsExposedToBothPages(t *testing.T) {
	// ① 工单详情接口：从关联告警里找重启类，用**命中那条**的指纹去统计
	tkBody := funcBody(t, readCoreFile(t, "tickets_api.go"), "func (s *Server) handleGetTicket(")
	if !strings.Contains(tkBody, "restartAlertOf(") {
		t.Error("handleGetTicket 必须调 restartAlertOf 找重启类告警：\n" +
			"用 t.RuleName 判的话，建单那条不是重启类、后并入的才是时整块漏掉，" +
			"而页面上什么都不显示 —— 看起来与\"这条不是重启类\"一模一样")
	}
	if !strings.Contains(tkBody, "s.tickets.RestartSummary(") {
		t.Error("handleGetTicket 必须调用 s.tickets.RestartSummary")
	}
	// ② 实例详情接口（US-204 的验收原话是"incident 上有重启次数与时间分布"）
	incBody := funcBody(t, readCoreFile(t, "incidents_api.go"), "func (s *Server) handleGetIncident(")
	// 断言**带 incID** 的那一次调用，而不只是"函数名出现了"：
	// 注入验证时发现，只断言名字的话，把参数悄悄换成 "" 依然全绿 ——
	// 那种改法编译通过、调用也在，只是永远算出空结果，
	// 症状是"实例页永远不显示重启汇总"，与"这次故障确实没有重启类告警"长得一样。
	if !strings.Contains(incBody, "IncidentRestartSummary(r.Context(), incID)") {
		t.Error("handleGetIncident 必须用**该实例的 id** 调 IncidentRestartSummary：\n" +
			"验收要求是\"incident 上有重启次数与时间分布\"，只在工单上下发不满足；\n" +
			"参数不是 incID 的话会永远算出空结果（不报错，只是这块从不出现）")
	}
	// ③ 两个页面都用同一个组件渲染（两份实现必然给出两种说法）
	for _, f := range []string{"views/Alert.vue", "views/Tickets.vue"} {
		src := readWebFile(t, "../../web/src/"+f)
		if !strings.Contains(src, "<RestartBlock") {
			t.Errorf("%s 里必须渲染 <RestartBlock：后端算得再对，页面不显示等于没做", f)
		}
	}
}

// TestRestartBlockDoesNotJudge 断言展示组件不自己判断"算不算严重"。
//
// 前端重推一遍分档（比如自己写 count > 10）就是第二套阈值：
// 后端的说明与他显示的不一致时，没人知道该信哪个。
func TestRestartBlockDoesNotJudge(t *testing.T) {
	src := readWebFile(t, "../../web/src/components/RestartBlock.vue")
	for _, bad := range []string{"> 10", ">= 10", "> 3", ">= 4"} {
		if strings.Contains(src, bad) {
			t.Errorf("RestartBlock.vue 里出现了阈值比较 %q：\n"+
				"分档阈值只能有一处实现（faulttree.RestartNotify），"+
				"前端重推一遍必然与后端漂移。应该直接用后端下发的 tier/severity。", bad)
		}
	}
	if !strings.Contains(src, "r.value.tier") {
		t.Error("RestartBlock.vue 必须使用后端下发的 tier（判据收口，见 PRD 02 §0 #11）")
	}
}
