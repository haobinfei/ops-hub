package core

// 值班轮换规则的源码级契约断言（PRD 02 · E3 / US-305，实施计划 #7 后半）。
//
// 为什么需要这一层：本项目已经栽过好几次同一类坑 —— 纯函数写得很好、单测
// 钉得很牢，但**流程里没接上**（`RestartNotify` 是死代码、`Classify` 只被
// grep 保护、`BranchCountByClass` 无调用方）。轮换的接线点比它们都多：
//
//	保存规则 → 校验 → 写成员 → 铺班 → 落库 → 页面显示当前/下一班
//
// 其中任何一环断掉，症状都是**"规则看着配好了，班次一条没有"**或
// **"页面上写着张三、通知发给了李四"**，而所有纯函数测试都是绿的。
//
// 本项目还没有真连库/真起 http 的测试（#19 待做），所以到这里为止：断言
// 关键调用确实出现了、顺序确实对了、判据只有一处实现。

import (
	"strings"
	"testing"
)

// 保存规则与铺班必须在**同一个事务**里，且铺班在提交之前。
//
// 分开做的话（先存规则、再另起一次铺班），铺班失败时规则已经落库了 ——
// 页面显示"保存成功"，值班表却一条班次都没有。而"规则配好了但没人值班"
// 与"这两天确实不用值班"在页面上长得一样。
func TestRosterSaveAppliesInSameTx(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "oncall_roster_api.go"), "func (s *Server) upsertRoster(")
	if !strings.Contains(body, "applyRosterSQL(ctx, tx,") {
		t.Error("upsertRoster 必须在**同一个事务**里铺班（applyRosterSQL(ctx, tx, …)）：\n" +
			"分开做的话铺班失败时规则已经存下来了 —— 页面说保存成功、通知永远叫不到人")
	}
	if strings.Contains(body, "applyRosterSQL(ctx, s.db,") {
		t.Error("upsertRoster 里不能拿 s.db 铺班（绕开事务）：\n" +
			"那样规则与班次不共命运，回滚不了")
	}
	// 顺序：铺班必须在 Commit 之前。写在 Commit 之后的话，铺班压根不在
	// 那个事务里（而且 tx 已经结束，调用会直接报错）—— 断言顺序才能挡住
	// "看起来在事务里、其实在事务后"。
	apply := strings.Index(body, "applyRosterSQL(ctx, tx,")
	commit := strings.Index(body, "tx.Commit(ctx)")
	if apply < 0 || commit < 0 || apply > commit {
		t.Error("铺班必须排在 tx.Commit 之前：排在后面的话它根本不在事务里")
	}
}

// 铺班只写**生成班次**，且绝不修改已存在的班次。
//
// 两条判据缺一不可：
//   - `WHERE roster_id IS NOT NULL` 是部分唯一索引的谓词。少了它 PostgreSQL
//     猜不出该用哪个索引（同一张表上还有别的唯一约束），直接报错；
//     或者更糟 —— 换个写法把人工班次也算进来，人工排的班次之间就互相冲突，
//     而"双人值班"是 0044 明确允许的需求。
//   - 全函数不许出现 UPDATE/DELETE：铺班是"缺的补上"，不是"重排一遍"。
//     重排会覆盖人工调过的那几班（有人换班、有人请假，都是人工改的）。
func TestApplyRosterNeverRewritesExistingShifts(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "oncall_roster_api.go"), "func applyRosterSQL(")
	if !strings.Contains(body, "ON CONFLICT (roster_id, starts_at) WHERE roster_id IS NOT NULL DO NOTHING") {
		t.Error("铺班必须是 `ON CONFLICT (roster_id, starts_at) WHERE roster_id IS NOT NULL DO NOTHING`：\n" +
			"少了谓词 PostgreSQL 猜不出该用哪个唯一索引；写成先查后插则并发下会产生重复行（或 500）")
	}
	for _, forbidden := range []string{"UPDATE core_oncall_shifts", "DELETE FROM core_oncall_shifts"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("铺班函数里不该出现 %q：\n"+
				"铺班是「缺的补上」，重排/删除会覆盖人工调过的班次（换班、请假都是人工改的）", forbidden)
		}
	}
	if !strings.Contains(body, "roster_id, roster_name") {
		t.Error("铺班必须同时写入 roster_id 与 roster_name：\n" +
			"前者用来判「这条规则铺了哪些」（删规则时定位、幂等靠它），后者是规则名快照 —— " +
			"规则改名或删除后，历史班次仍要能看出它是哪个规则铺的")
	}
}

// 删规则：先用 roster_id 定位并清掉**未开始的**生成班次，再删规则。
//
// 顺序反了就没法做：ON DELETE SET NULL 一执行，roster_id 全变 NULL，之后就
// 再也分不清"哪些班次是这条规则铺的、哪些是人手排的" —— 只能全留（留下
// 幽灵班次，通知照旧按它们叫人，但页面上查不到是谁排的）或全删（连人工
// 班次一起删）。只有 `starts_at > now()` 的能删：已经生效过的班次是审计事实。
//
// ⚠️ 这里**必须取出那一条 DELETE 语句**再断言，不能整函数 grep `starts_at > $2`：
// 注入验证时把 `AND` 改成 `OR`（`WHERE roster_id = $1 OR starts_at > $2`）
// 用整函数 grep 是**假绿**的 —— 那个子串照样在，但语义已经变成"删掉这条规则
// 的全部班次 **加上** 所有未来的班次"（人工排的也会被删）。
// 与 merge_back_contract_test.go 里 `statementStartingWith` 的教训同源。
func TestDeleteRosterClearsFutureShiftsFirst(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "oncall_roster_api.go"), "func (s *Server) deleteRoster(")
	delShifts := strings.Index(body, "DELETE FROM core_oncall_shifts")
	delRoster := strings.Index(body, "DELETE FROM core_oncall_rosters")
	if delShifts < 0 || delRoster < 0 {
		t.Fatal("deleteRoster 必须依次删「未开始的生成班次」与「规则」两样")
	}
	if delShifts > delRoster {
		t.Error("必须先清班次再删规则：反过来的话 ON DELETE SET NULL 已经把 roster_id 清空，" +
			"再也定位不到这条规则铺的班次 —— 只能全留（幽灵班次）或全删（连人工的也删）")
	}
	// 只取清班次那一条语句（从它的开头到行尾），断言语义而不是子串存在性。
	delStmt := ""
	if i := strings.Index(body, "DELETE FROM core_oncall_shifts"); i >= 0 {
		rest := body[i:]
		if j := strings.Index(rest, "`"); j > 0 {
			delStmt = rest[:j]
		} else {
			delStmt = rest
		}
	}
	// 把换行与多余空白折起来，便于断言完整条件。
	flat := strings.Join(strings.Fields(delStmt), " ")
	if !strings.Contains(flat, "WHERE roster_id = $1 AND starts_at > $2") {
		t.Errorf("清班次那条 DELETE 的条件必须**同时**限定「这条规则」与「未开始」：\n"+
			"应为 `WHERE roster_id = $1 AND starts_at > $2`，实际是 %q\n"+
			"写成 OR 会把这条规则的全部班次（含已生效的审计事实）**以及**所有未来的"+
			"班次一起删掉 —— 包括人工排的；少任一半边则留下幽灵班次或改写历史", flat)
	}
}

// 铺班只有一条实现：保存时、手动续铺时都走它。
//
// 两条路径各写一遍 SQL 的话，迟早出现"保存时铺的班对、手动续铺的不对"
// （或反过来），而两处代码单看都是对的。
func TestRosterApplyHasOneImplementation(t *testing.T) {
	api := readCoreFile(t, "oncall_roster_api.go")
	if n := strings.Count(funcBody(t, api, "func applyRosterSQL("), "INSERT INTO core_oncall_shifts"); n != 1 {
		t.Errorf("applyRosterSQL 里应当恰好有 1 条 INSERT，得到 %d 条", n)
	}
	// 手动续铺必须复用同一条路径，而不是再写一遍 INSERT。
	manual := funcBody(t, api, "func (s *Server) handleApplyOncallRoster(")
	if strings.Contains(manual, "INSERT INTO core_oncall_shifts") {
		t.Error("handleApplyOncallRoster 里不该自己写 INSERT —— 必须调 s.applyRoster：" +
			"两条路径各写一遍，迟早出现「保存时铺的对、手动续铺的不对」")
	}
	if !strings.Contains(manual, "s.applyRoster(r.Context()") {
		t.Error("handleApplyOncallRoster 必须调用 s.applyRoster(...)（与保存时同一条铺班路径）")
	}
	if n := strings.Count(api, "INSERT INTO core_oncall_shifts"); n != 1 {
		t.Errorf("整个 oncall_roster_api.go 里应只有 1 处 INSERT core_oncall_shifts，得到 %d 处", n)
	}
}

// 校验必须在写库之前，且用的是 ValidateRoster。
//
// 校验写到写库之后（或者干脆不校验）的话，一条"成员没填联系方式"的规则会
// 保存成功、铺出一堆叫不到人的班次 —— 而"这一班没人接"与"这一班确实不用
// 接"在页面上没有区别。
func TestRosterValidatesBeforeWriting(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "oncall_roster_api.go"), "func (s *Server) upsertRoster(")
	chk := strings.Index(body, "ValidateRoster(in)")
	ins := strings.Index(body, "INSERT INTO core_oncall_rosters")
	if chk < 0 {
		t.Fatal("upsertRoster 必须调 ValidateRoster(in) —— 校验只能有一份实现（纯函数那份）")
	}
	if ins < 0 {
		t.Fatal("upsertRoster 必须写 core_oncall_rosters")
	}
	if chk > ins {
		t.Error("校验必须排在写库之前：写在后面的话非法规则已经落库了，" +
			"而铺班铺出来的班次叫不到人")
	}
}

// 轮换顺序只能有一个来源：表单里成员的排列顺序。
//
// 让前端同时传 idx 就是第二份判据 —— 两者不一致时（拖拽后忘了重排、或只
// 改了一个）没人能回答"到底按哪个轮"，而症状只是"排给了隔壁那个人"。
func TestRosterMemberOrderIsDerivedFromPosition(t *testing.T) {
	api := readCoreFile(t, "oncall_roster_api.go")
	norm := funcBody(t, api, "func normalizeMemberIdx(")
	if !strings.Contains(norm, "m.Idx = i") {
		t.Error("normalizeMemberIdx 必须把 idx 派生为数组下标（m.Idx = i）：\n" +
			"让调用方决定 idx 就是第二份判据，与排列顺序不一致时没人知道该按哪个轮")
	}
	body := funcBody(t, api, "func (s *Server) upsertRoster(")
	if !strings.Contains(body, "normalizeMemberIdx(in.Members)") {
		t.Error("upsertRoster 必须先 normalizeMemberIdx(in.Members) 再落库：\n" +
			"少了这一步，请求里带的 idx 会直接进库 —— 而请求里的 idx 来自前端，" +
			"不一定与成员顺序一致")
	}
}

// 路由必须注册，且四件事各有一条。
func TestRosterRoutesAreRegistered(t *testing.T) {
	src := readCoreFile(t, "server.go")
	for _, route := range []string{
		`GET /api/v1/oncall-rosters`,
		`POST /api/v1/oncall-rosters`,
		`POST /api/v1/oncall-rosters/{id}/apply`,
		`DELETE /api/v1/oncall-rosters/{id}`,
	} {
		if !strings.Contains(src, route) {
			t.Errorf("server.go 里没有注册 %q —— 接口写了但页面点不动（404），"+
				"而这类缺失在纯函数测试里完全不可见", route)
		}
	}
}

// 未启用时不许铺班，而且必须**明说**（返回 warning），不许静默不铺。
//
// 静默不铺的话，用户点"保存"看到成功、去值班表却一条班次都没有 ——
// 原因（那个开关没打开）与症状离得非常远。
func TestDisabledRosterExplainsWhyNothingWasApplied(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "oncall_roster_api.go"), "func applyRosterSQL(")
	if !strings.Contains(body, "r.Enabled") {
		t.Error("applyRosterSQL 必须先判 r.Enabled —— 未启用的规则不该铺班")
	}
	up := funcBody(t, readCoreFile(t, "oncall_roster_api.go"), "func (s *Server) upsertRoster(")
	if !strings.Contains(up, "warn = ") {
		t.Error("未启用时要返回 warning 文案（而不是静默不铺）：\n" +
			"用户看到「保存成功」、值班表却空的，只能来问运维 —— 而原因就在这个开关上")
	}
}
