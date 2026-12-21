package core

// 重新并回（PRD 05 #8 遗留 / PRD 02 US-105 后半）的**接线**断言。
//
// 这一轮最危险的失效方式是"并了回去，但排斥记录还在"：
// 排斥门在 Decide 阶段（建单之前）查 core_merge_feedback，所以
// **只把 incident_id 设回去而不撤销那条 split_off 记录**，单会看着并回去了，
// 而同一个实例从此再也吸不到这条告警 —— 下一条同类告警会因为排斥门
// 另建一张新单，而症状（"怎么又建单了"）离原因（"有条历史排斥没撤"）隔两层。
// 编译、vet、既有测试全都不会报错。
//
// 本项目没有真连库测试（#19 待做），只能断言关键语句确实出现在正确的位置。
// 断言看着笨，挡住的正是"写完了但没通电"。

import (
	"strings"
	"testing"
)

// TestMergeBackRevokesRepelRecords 断言并回事务真的撤销了 split_off 记录。
//
// 没有这条：并回接口只改 core_tickets.incident_id，排斥门继续挡住同指纹，
// 页面上"并回成功"、实际该实例再也不吸这条告警 —— 且毫无痕迹。
func TestMergeBackRevokesRepelRecords(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) mergeBack(")
	if !strings.Contains(body, "UPDATE core_merge_feedback SET revoked_at") {
		t.Error("mergeBack 必须撤销 split_off 排斥记录（置 revoked_at）：\n" +
			"少了它，单并回去了但排斥门仍挡着同指纹 —— 页面显示成功、实际静默失效")
	}
	// 撤销必须限定到 kind='split_off'：宽撤会把「并错了」「不该抑制」这些
	// 判断类标记也一并抹掉，直接改变准确率数字。
	//
	// ⚠️ 必须锁定**那条 UPDATE 语句**再查，不能在整个函数体里 grep：
	// mergeBack 里另有一条 SELECT 也带 `kind = 'split_off'`（读原实例用），
	// 整函数 grep 时删掉 UPDATE 里的条件它照样命中 SELECT —— 断言假绿。
	// （本条断言的第一版就是这么被注入②证伪的。）
	stmt := statementStartingWith(body, "UPDATE core_merge_feedback SET revoked_at")
	if stmt == "" {
		t.Fatal("找不到撤销排斥的 UPDATE 语句 —— 改写法了要同步这个测试")
	}
	if !strings.Contains(stmt, "kind = 'split_off'") {
		t.Error("撤销排斥的 UPDATE 必须限定 kind = 'split_off' —— " +
			"不能宽撤，否则会抹掉判断类标记（「并错了」/「不该抑制」直接改变准确率）")
	}
	// 还必须是同一张单的：少了 ticket_id 会把别的单的排斥一起撤掉。
	if !strings.Contains(stmt, "ticket_id = $1::uuid") {
		t.Error("撤销排斥必须限定 ticket_id —— 否则会撤销其他工单的排斥记录")
	}
	// 软删而不是 DELETE：撤了又拆回去这件事本身是信号；硬删会让它消失。
	if strings.Contains(body, "DELETE FROM core_merge_feedback") {
		t.Error("撤销排斥必须软删（revoked_at），不能 DELETE —— 硬删会让准确率与历史凭空变好")
	}
	// 撤的条数必须回给前端：0 条意味着"没有任何排斥被撤"，
	// 这是一条要显式讲出来的事实（否则半成品状态不可见）。
	if !strings.Contains(body, "tag.RowsAffected()") {
		t.Error("必须把撤销条数回给调用方 —— 0 条（没撤到任何排斥）是必须可见的状态")
	}
}

// statementStartingWith 从 body 里取出以 prefix 开头的那条 SQL 语句
// （到反引号结束或 200 字符为止）。
//
// 用途：在一个函数体里区分**多条结构相似的 SQL**（例如同一张表的
// SELECT 与 UPDATE 都带同样的 WHERE 条件）。整函数 grep 挡不住
// "改的是 A 语句、命中却来自 B 语句"，这类断言假绿很难自己发现。
func statementStartingWith(body, prefix string) string {
	i := strings.Index(body, prefix)
	if i < 0 {
		return ""
	}
	rest := body[i:]
	if j := strings.Index(rest, "`"); j > 0 && j < 200 {
		return rest[:j]
	}
	if len(rest) > 200 {
		return rest[:200]
	}
	return rest
}

// TestMergeBackSetsOwnershipAndCount 断言并回真的改了归属、且刷新了目标实例计数。
func TestMergeBackSetsOwnershipAndCount(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) mergeBack(")
	if !strings.Contains(body, "SET incident_id = $2::uuid") {
		t.Error("mergeBack 必须把单的 incident_id 设成目标实例")
	}
	// alert_count 是净量：拆分 -1、并回 +1。少了它，实例上的
	// "吸了多少条告警"永远比实际少 —— 而这个数是页面与调参都在看的。
	if !strings.Contains(body, "alert_count = alert_count + 1") {
		t.Error("并回必须回退 alert_count（+1，与拆分的 -1 对称）")
	}
	// merge_back_count 必须独立计数：与 split_count 一起看，才能识别
	// "拆了又并回"（判据不好用的信号）。
	if !strings.Contains(body, "merge_back_count = merge_back_count + 1") {
		t.Error("并回必须累加 merge_back_count（与 split_count 对称的独立计数）")
	}
}

// TestMergeBackDoesNotRollBackSplitCount 断言 split_count **不**被回退。
//
// 这是用户 2026-12-10 的显式拍板：split_count 是累计事件计数（同
// anchor_up_count / reopen_count 的口径），拆了又并回就各 +1。
// 若这里顺手写个 `split_count = split_count - 1`，实例上就再也看不出
// "它曾被人工拆过又被并回" —— 而那个信号恰恰是判据不好用的证据。
func TestMergeBackDoesNotRollBackSplitCount(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) mergeBack(")
	if strings.Contains(body, "split_count = split_count - 1") ||
		strings.Contains(body, "split_count - 1") {
		t.Error("并回不得回退 split_count —— 它是累计事件计数（用户拍板：留着\"曾被拆过\"的历史）")
	}
}

// TestMergeBackReopensOrigWithCleanTimestamps 断言重开原实例时清掉了
// resolved_at / closed_at。
//
// 只把 status 改成 open、却留着"已于 X 恢复"的时间戳，页面会显示
// "进行中 · 已于 X 恢复"—— 一个自相矛盾的实例，比不重开更让人怀疑。
func TestMergeBackReopensOrigWithCleanTimestamps(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) mergeBack(")
	if !strings.Contains(body, "status = 'open'") {
		t.Error("并回必须能把原实例重开为 open（否则原实例收口后无处可并）")
	}
	if !strings.Contains(body, "resolved_at = NULL") || !strings.Contains(body, "closed_at = NULL") {
		t.Error("重开原实例必须同时清 resolved_at / closed_at —— " +
			"否则页面上会出现\"进行中 · 已于 X 恢复\"这种自相矛盾的状态")
	}
}

// TestMergeBackWritesTimeline 断言并回写了时间线（kind=merge_back）。
//
// 与拆分对称：不写的话，第二天来看谁也说不清"这张单为什么又回到实例里了"，
// 而"合并决策可审计"是 US-105 的全部要求。
func TestMergeBackWritesTimeline(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) mergeBack(")
	if !strings.Contains(body, "'merge_back'") {
		t.Error("并回必须往 core_ticket_events 写一条 kind='merge_back' —— " +
			"不写的话这次操作在事后完全不可复盘（US-105 要求可审计）")
	}
	// 目标是新实例时必须讲出来：否则人以为并回了原实例，
	// 实际进了同键的另一个实例，而这件事无从察觉。
	if !strings.Contains(body, "并回原实例 id=") || !strings.Contains(body, "并回同合并键的实例 id=") {
		t.Error("时间线文案必须区分\"并回原实例\"与\"并回同键的新实例\" —— " +
			"两种结果对用户是完全不同的事实")
	}
}

// TestMergeBackUsesThePureFunctionForTarget 断言目标选择走 PlanMergeBack。
//
// 一份判据两处实现是本项目明令禁止的：目标选择涉及"原实例状态 / 同键实例 /
// 能否重开"三个变量的组合，在接口里再写一遍 if-else 必然与纯函数漂移，
// 而漂移的表现是"并进了错误的实例"（不报错、看不出）。
func TestMergeBackUsesThePureFunctionForTarget(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) mergeBack(")
	if !strings.Contains(body, "PlanMergeBack(") {
		t.Error("目标选择必须调用 PlanMergeBack 纯函数 —— 不能在 handler 里另写一套判定")
	}
	if !strings.Contains(body, "plan.OK") {
		t.Error("必须按 plan.OK 决定是否拒绝 —— 否则纯函数的拒绝条件形同虚设")
	}
	if !strings.Contains(body, "plan.TargetIncidentID") {
		t.Error("落库必须用 plan.TargetIncidentID 作为归属目标")
	}
}

// TestMergeBackRefusalIs400NotEmpty 断言拒绝走 400 而不是 200/500。
//
// 拒绝是**用户操作问题**（单已经在实例里 / 没有拆分记录）：
// 回 200 会让页面显示"并回成功"而实际什么都没做（最坏的一种），
// 回 500 会把用户推向"服务坏了"的错误判断。
func TestMergeBackRefusalIs400NotEmpty(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) handleMergeBackTicket(")
	if !strings.Contains(body, "errMergeBackRefused") {
		t.Error("handler 必须区分\"前提不成立\"与\"服务故障\" —— 前者要回 400 + 具体原因")
	}
	if !strings.Contains(body, "http.StatusBadRequest") {
		t.Error("拒绝并回必须回 400（用户操作问题），不能是 200 或 500")
	}
	if !strings.Contains(body, "mergeBackRefuseMessage(err)") {
		t.Error("400 的响应必须带上具体中文原因，否则用户只能对着一个 400 猜")
	}
}

// TestMergeBackIsExposedToThePage 断言前端真的调了并回接口、且给了入口。
//
// 只断定后端开了接口是不够的：接口在而页面没有任何按钮 = 功能等于没做，
// 这正是 #8 上一轮"拆分做了、反向入口没做"的形态。
func TestMergeBackIsExposedToThePage(t *testing.T) {
	api := readWebFile(t, "../../web/src/lib/api.js")
	if !strings.Contains(api, "mergeBackTicket") ||
		!strings.Contains(api, "/merge-back") {
		t.Error("api.js 必须封装并回接口（POST /tickets/{id}/merge-back）")
	}
	vue := readWebFile(t, "../../web/src/views/Tickets.vue")
	// 逐处断言，不整文件 grep：要的是"按钮真的出现在该出现的分支里"。
	// 整文件 grep 挡不住"挂在错误的 v-if 下"（#2 那轮的真实教训）。
	if !strings.Contains(vue, "@click=\"mergeBackOpen = true\"") {
		t.Error("工单页必须有人能点到的「并回实例」入口")
	}
	if !strings.Contains(vue, "f.kind === 'split_off'") {
		t.Error("「并回实例」按钮必须挂在 kind=split_off 的分支上 —— " +
			"挂错分支会让非拆分标记也显示并回按钮（点了必然失败）")
	}
	if !strings.Contains(vue, "await api.mergeBackTicket(") {
		t.Error("并回动作必须真的调用接口")
	}
	// 结果是新实例时必须照实显示：人以为复原了、实际进了别的实例。
	if !strings.Contains(vue, "r.target_is_orig") {
		t.Error("页面必须按 target_is_orig 区分\"并回原实例\"与\"并回同键新实例\"的提示")
	}
}

// TestSplitOffStaysUnrevocableStandalone 断言 split_off 仍然不能单独撤销。
//
// 这是本轮之前就定下的纪律（见 handleRevokeFeedback 的注释）：
// 撤了排斥但单还在实例外，下一条告警会静默并回去。
// 本轮新增的反向入口是**唯一**正确的撤销方式（归属 + 排斥一起处理），
// 所以那条限制必须留着 —— 否则就成了"两个入口能做同一件事、其中一个做错"。
func TestSplitOffStaysUnrevocableStandalone(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) handleRevokeFeedback(")
	// 这条判断在 SELECT 之后（读 kind），所以直接 grep 函数体是安全的 ——
	// 只有一处 If（不像 mergeBack 那样有两条相似 SQL）。
	if !strings.Contains(body, "kind == FeedbackSplitOff") {
		t.Error("handleRevokeFeedback 必须继续拒绝单独撤销 split_off —— " +
			"撤了排斥但单没并回，下一条告警会静默并回去")
	}
	if !strings.Contains(body, "StatusConflict") {
		t.Error("拒绝单独撤销 split_off 应回 409（语义冲突），而不是 500")
	}
	// 拒绝的文案必须指向正确出口（并回），否则用户只会看到"不能撤销"
	// 而不知道该点哪里 —— 一个新入口存在却没人知道，等于没做。
	if !strings.Contains(body, "重新并") {
		t.Error("拒绝单独撤销时必须提示改用「并回」入口，否则用户不知道正确出口在哪")
	}
}

// ---- 显式指定目标实例（ADR 0002 Q5 遗留项）----
//
// 三条判断都要有：存在（404）、同合并键（400）、对目标实例有写权限（403）。
// 任何一条漏掉，表现都是"并进去了"但并错了地方 —— 不报错、看不出。

func TestMergeBackExplicitTargetIsWiredEndToEnd(t *testing.T) {
	api := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) handleMergeBackTicket(")
	// 请求体必须声明这个字段：readJSON 是 DisallowUnknownFields，
	// 缺了字段前端一传就被拒（400 请求格式错误，且错误被 _ 吞掉更难查）。
	if !strings.Contains(api, `json:"target_incident_id"`) {
		t.Error("并回请求体必须声明 target_incident_id 字段")
	}
	// 形态校验：非法 uuid 会让 PG 抛 22P02 → 500，必须先在 400 挡掉。
	if !strings.Contains(api, `badIDField("target_incident_id"`) {
		t.Error("target_incident_id 必须先过 badIDField（非法 uuid 挡住 400）")
	}
	// 存在性：查不到实例要回 404 + 明确文案，不能带一个空 id 往下走。
	if !strings.Contains(api, "MergeBackRefuseTargetGone") {
		t.Error("目标实例不存在必须回明确文案（MergeBackRefuseTargetGone）")
	}
	// 权限：按**目标实例下工单的团队**判 —— 与实例级 RCA（rcaIncident）同一口径。
	if !strings.Contains(api, "canWriteIncident(") {
		t.Error("显式指定目标必须判对目标实例的 ticket:write（实例层无团队模型，取实例下工单团队）")
	}
	if !strings.Contains(api, "http.StatusForbidden") {
		t.Error("无权把单并进目标实例必须回 403")
	}
	// 目标 id 必须传进 mergeBack 事务（在事务内做同键校验）。
	if !strings.Contains(api, "s.mergeBack(r.Context(), t, targetID,") {
		t.Error("目标实例 id 必须传入 mergeBack —— 同键校验在事务内做，不能在 handler 外边查边改")
	}
}

func TestMergeBackExplicitTargetValidatesSameKey(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) mergeBack(")
	// 显式分支必须走 PlanMergeBackTo（纯函数），不能在这里再写一套判定。
	if !strings.Contains(body, "PlanMergeBackTo(") {
		t.Error("显式指定目标必须走 PlanMergeBackTo 纯函数 —— 不能在事务里另写一套同键判定")
	}
	// 目标存在 + 同键校验在事务内重读（targetID 存在性/键/状态）。
	if !strings.Contains(body, "SELECT status, merge_key FROM core_incidents WHERE id = $1::uuid") {
		t.Error("事务内必须重读目标实例的 status / merge_key（handler 里查过的可能已经变了）")
	}
	// 工单自己的键必须按建单口径**重算**：工单表没有 merge_key 列。
	if !strings.Contains(body, "ticketMergeKeyTx(") {
		t.Error("显式分支必须用 ticketMergeKeyTx 重算这张单的合并键（工单表里没有 merge_key 列）")
	}
	// 原实例被删（hasRecord && origInc == \"\"）只应在**自动分支**拒绝：
	// 显式分支正是它文案里说的"请手工指定目标实例"的出路。
	if !strings.Contains(body, "if targetID != \"\" {") {
		t.Error("mergeBack 必须区分显式分支与自动分支")
	}
}

func TestTicketMergeKeyReusesIngestIdentity(t *testing.T) {
	// 重算合并键必须复用建单时那套函数（dimsOf/depOf/scopeOf + MergeKey），
	// 另写一份的话改口径就静默漂移：同键校验要么永远拒绝、要么被兜底放行。
	body := funcBody(t, readCoreFile(t, "feedback_api.go"), "func (s *Server) ticketMergeKeyTx(")
	if !strings.Contains(body, "ticket.IdentityOfRow(") {
		t.Error("ticketMergeKeyTx 必须走 ticket.IdentityOfRow（与 Ingest 同一套 dimsOf/depOf/scopeOf）")
	}
	if !strings.Contains(body, "incident.MergeKeyOf(") {
		t.Error("ticketMergeKeyTx 必须走 incident.MergeKeyOf（与引擎同一份 MergeKey 实现）")
	}
	if strings.Contains(body, "dimsOf(") || strings.Contains(body, "depOf(") {
		t.Error("ticketMergeKeyTx 不能自己再写一份取维度/依赖的逻辑 —— 口径漂移会静默")
	}
}

func TestMergeBackExplicitTargetIsExposedToThePage(t *testing.T) {
	api := readWebFile(t, "../../web/src/lib/api.js")
	if !strings.Contains(api, "target_incident_id") {
		t.Error("api.mergeBackTicket 必须能带 target_incident_id")
	}
	vue := readWebFile(t, "../../web/src/views/Tickets.vue")
	if !strings.Contains(vue, "mb-target") || !strings.Contains(vue, "mergeBackTarget") {
		t.Error("并回弹窗必须有可选的目标实例输入框")
	}
	// 显式目标并进去的结果必须照实区分（不是"并回同键实例"那个自动文案）。
	if !strings.Contains(vue, "r.explicit_target") {
		t.Error("toast 必须按 explicit_target 区分「并进指定实例」与自动选择目标")
	}
	if !strings.Contains(vue, "r.reopened_target") {
		t.Error("toast 必须提示目标实例被重开（目标不是原实例时）")
	}
}
