package core

// 父子关联（PRD 05 §#2）的**接线**断言。
//
// 为什么需要单独一层：这次改动的形状决定了它的失效方式全都是静默的。
//
//	引擎算出了 LinkChildren/LinkParents  →  Store 没写进表 → 页面上没有"共同根因"
//	表里写了关系                        →  通知层不认      → 10 个 app 各叫一次
//	通知层压住了子                      →  升级候选没过滤  → 症状被单独升级、打扰研发
//	读接口查了 links                    →  前端没渲染      → 功能等于没做
//
// 四段里任何一段断掉，症状都只是"这块好像没做"，**没有任何报错**，
// 而且每个包自己的单测都是绿的（判据对、SQL 对、模板对，只是没接上）。
// 本项目已经栽过两次同一类坑（见 quality_alert_contract_test.go 头注释）。
//
// 这些断言读源码，看着笨；它们挡住的正是"写完了但没通电"。

import (
	"strings"
	"testing"
)

// readIncidentFile 读 internal/core/incident 下的源文件。
func readIncidentFile(t *testing.T, name string) string {
	t.Helper()
	return readCoreFile(t, "incident/"+name)
}

// TestStoreActuallyWritesLinks 断言 create 与 touch **都**把关系落库了。
//
// 只在一个分支里调 linkIncidents 是最容易犯的错：共享资源首次出现走 create，
// 但"症状先到、根因后到"时根因告警走的是……其实也是 create（新键）。
// 而**业务实例先到、资源实例后到**那一半走的是 create（资源实例新建）；
// 反过来"资源实例已存在、业务告警后到"走的是 decideInner + merge/create，
// 那条路必须由 touch 补关系。少一处，"两个到达顺序收敛成同一个结果"
// 这条验收标准就只在其中一个顺序上成立。
func TestStoreActuallyWritesLinks(t *testing.T) {
	src := readIncidentFile(t, "store.go")
	for _, fn := range []string{"func (s *Store) create(", "func (s *Store) touch("} {
		body := funcBody(t, src, fn)
		if !strings.Contains(body, "s.linkIncidents(ctx, tx,") {
			t.Errorf("%s 里没有调用 s.linkIncidents —— 引擎算出的父子关系不会被落库。\n"+
				"表现：父子判定全对、单测全绿，而 core_incident_links 永远空表，\n"+
				"页面上的「共同根因」一块永远不出现（没有任何报错）。", fn)
		}
	}
	// 反向：必须在事务里写。裸 pool.Exec 会让"实例建好了但关系没写"在
	// 崩溃/重启时留下一个看起来正常、实际没有父子的实例。
	if strings.Contains(src, "s.pool.Exec(ctx, `\n\t\t\tINSERT INTO core_incident_links") {
		t.Error("写 core_incident_links 必须走传入的事务，不能直接用 pool")
	}
}

// TestLinkIncidentsHandlesBothDirections 断言两个方向都写了。
//
// 只写 LinkChildren 的话，**父方向看得见子、子方向看不见父**：
// 从资源实例点进去能看到"受影响 10 个"，从那 10 个业务实例点进去
// 却没有"共同根因"那一块 —— 而两处代码单看都对。这正是 linkable
// 收成一个谓词要防的那件事，落库侧同样要防。
func TestLinkIncidentsHandlesBothDirections(t *testing.T) {
	body := funcBody(t, readIncidentFile(t, "store.go"), "func (s *Store) linkIncidents(")
	if !strings.Contains(body, "d.LinkChildren") {
		t.Error("linkIncidents 没有处理 d.LinkChildren（父方向）")
	}
	if !strings.Contains(body, "d.LinkParents") {
		t.Error("linkIncidents 没有处理 d.LinkParents（子方向）—— " +
			"会出现「父看得见子、子看不见父」的单向关系")
	}
	// 幂等：重放/并发重复写不该报错（报错会让上层以为归属失败而回退到无归属建单）
	if !strings.Contains(body, "ON CONFLICT (parent_id, child_id) DO NOTHING") {
		t.Error("写 links 必须是 ON CONFLICT DO NOTHING 的幂等写入")
	}
}

// TestResolveReportsResourceIdentity 断言 Resolve 把"我是父还是子"告诉上层。
//
// 通知层要靠它执行「只发父、抑制子」。让通知层自己查库反推，等于把
// 共享资源判据写第二遍 —— 而两套判据一定漂移，然后"为什么这条通知
// 有时发有时不发"就没人答得上来。
func TestResolveReportsResourceIdentity(t *testing.T) {
	body := funcBody(t, readIncidentFile(t, "store.go"), "func (s *Store) Resolve(")
	for _, need := range []string{"IsResource:", "IsResourceKey", "ParentIDs:", "ChildIDs:"} {
		if !strings.Contains(body, need) {
			t.Errorf("Resolve 没有下发 %s —— 通知层拿不到父子身份，\n"+
				"「只发父、抑制子」就只能靠它自己再判一次（两份判据）", need)
		}
	}
}

// TestChildSymptomsAreNotSuppressed 断言症状实例**不再被父抑制**（ADR 0002 Q3）。
//
// 2026-12-10 曾拍板「只发父、抑制子」；2026-12-19 用户改判：
// 取消父子抑制，五类必发（首次触发 / 成员增加 / 全部恢复 / 复发 / 孤立告警）。
// 理由：父是否"代表得了"子，是随时间变化的推断；压住的代价是子实例
// 恢复/复发/升级全都不说话 —— 而"收敛不能丢失通知"是先决条件。
//
// 降噪改由**把同一实例内的成员合并成一条通知**承担，不靠不发。
//
// 这条断言是反向的：它挡住有人把抑制分支偷偷加回来。
func TestChildSymptomsAreNotSuppressed(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "notify_send.go"), "func (s *Server) onIncidentEvent(")
	if !strings.Contains(body, "s.notifyFiringR(") {
		t.Error("onIncidentEvent 必须在新建实例时调用 notifyFiringR（带代际）发通知；" +
			"ADR 0002 Q3 起父子不再互相抑制，子实例也要单独通知")
	}
	// 反向：不得再出现「有父且自己不是资源实例 → 直接 return」这类抑制分支。
	// 仍允许拿 ParentIDs 打一条日志（证明症状自己在发通知），但那个 if 块里
	// 不能出现 return —— 有就是抑制分支又加回来了。
	code := stripLineComments(body)
	if idx := strings.Index(code, "len(e.ParentIDs) > 0"); idx >= 0 {
		rest := code[idx:]
		if open := strings.Index(rest, "{"); open >= 0 {
			if close := strings.Index(rest[open:], "\n\t}"); close >= 0 {
				if strings.Contains(rest[open:open+close], "return") {
					t.Error("onIncidentEvent 的 ParentIDs 分支里出现了 return —— " +
						"ADR 0002 Q3 已取消父子抑制，父与子各自按状态转换通知")
				}
			}
		}
	}
}

// TestNotifyFiringCarriesChildrenApps 断言父的通知里带上受影响清单。
//
// 父（资源实例）自己常一张工单都没有（DB 告警建的是资源实例，
// 归属看分诊）。清单必须从**子实例的工单**里取 —— 不然那条
// 「共同根因」通知会写着"受影响 0 个应用"，而实际上有 10 个。
//
// 逻辑在 notifyFiringR（带代际）；notifyFiring 只剩一层默认代际的委托，
// 所以断言读 notifyFiringR 的函数体。
func TestNotifyFiringCarriesChildrenApps(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "notify_send.go"), "func (s *Server) notifyFiringR(")
	if !strings.Contains(body, "s.affectedAppsOf(ctx, childIDs)") {
		t.Error("notifyFiringR 必须用 affectedAppsOf 从子实例取受影响清单：\n" +
			"父自己没有工单，不这么做通知会写「受影响 0 个应用」")
	}
	if !strings.Contains(body, "ev.Affected = apps") {
		t.Error("取到的清单必须真的赋给事件（算了不用是同一类静默失效）")
	}
}

// TestAnchorUpWritesTimelineBeforeNotifying 断言锚点升级**先留痕再通知**。
//
// 顺序反了的话，没配通知渠道的环境里"锚点什么时候因为什么升的"这条
// 信息**永远不存在** —— 而它是事后复盘的唯一依据（US-103 明确要求）。
// 通知失败只是少一条消息，留痕失败是丢了事实。
func TestAnchorUpWritesTimelineBeforeNotifying(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "notify_send.go"), "func (s *Server) noteAnchorUp(")
	traceAt := strings.Index(body, "IncidentSystemEvent(")
	notifyAt := strings.Index(body, "s.dispatchNotify(")
	if traceAt < 0 {
		t.Fatal("noteAnchorUp 必须往时间线留痕（US-103 要求锚点升级可复盘）")
	}
	if notifyAt < 0 {
		t.Fatal("noteAnchorUp 必须通知当前值班面（US-304）")
	}
	if traceAt > notifyAt {
		t.Error("必须先留痕再通知：反过来时，通知渠道没配的环境里这条事实就永远丢了")
	}
	// 通知里必须带"由 X 升为 Y"——只说"锚点升级了"等于没说。
	if !strings.Contains(body, "Note:") {
		t.Error("锚点升级通知必须带 Note（由 X 升为 Y）：这句事后重建不了，" +
			"merge_decision 会被后续并入覆盖")
	}
}

// TestEscalationSkipsSymptomsWithOpenParent 断言症状实例不单独升级。
//
// 与"只发父、抑制子"同一条规则的另一半：通知压住了，升级候选没压住的话，
// 症状仍会在 15 分钟后把研发叫起来 —— 对同一件事再打扰一次。
// 而症状的倒计时一旦跑完就升级，父那边可能还在正常处理。
func TestEscalationSkipsSymptomsWithOpenParent(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "incident_escalate.go"), "func (s *Server) escalationCandidates(")
	if !strings.Contains(body, "core_incident_links") {
		t.Error("escalationCandidates 必须排除『父还开着』的症状实例：\n" +
			"通知压住了子、升级没压住的话，同一件事会绕过抑制再打扰研发一次")
	}
	if !strings.Contains(body, "p.status = 'open'") && !strings.Contains(body, "p.status='open'") {
		t.Error("过滤必须以「父仍开着」为条件：父已恢复时症状该正常升级（否则没人接手）")
	}
}

// TestAffectedAppsIncludesChildren 断言父的影响面统计到子。
//
// 升级通知（给研发）里的"受影响应用"来自 affectedApps。父自己没有工单，
// 不把子算进来的话，研发收到的那条升级通知会写"受影响 0 个应用"，
// 而实际有 10 个 —— 研发据此判断该不该介入，数字错了判断就错了。
func TestAffectedAppsIncludesChildren(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "incident_escalate.go"), "func (s *Server) affectedApps(")
	if !strings.Contains(body, "core_incident_links") {
		t.Error("affectedApps 必须把子实例的工单算进来（父自己没有工单）")
	}
}

// TestIncidentAPIExposesLinksToPage 断言读接口真的查了 links、且前端字段名对得上。
//
// 两处都要断：后端查了但字段名与前端不一致，页面上那一列**永远是空的** ——
// 而空列看起来就像"这次故障没有共同根因"，与"功能没做"分不出来。
func TestIncidentAPIExposesLinksToPage(t *testing.T) {
	api := readCoreFile(t, "incidents_api.go")
	if !strings.Contains(api, "s.fillIncidentLinks(") {
		t.Fatal("详情接口没有调用 fillIncidentLinks —— links 表的读侧没接线")
	}
	// 两个方向都要查：只查一个方向会出现"父看得见子、子看不见父"。
	for _, tbl := range []string{"WHERE l.child_id = $1", "WHERE l.parent_id = $1"} {
		if !strings.Contains(api, tbl) {
			t.Errorf("fillIncidentLinks 少了 %q 这个方向 —— 关系会变成单向的", tbl)
		}
	}
	// 列表接口只填数量（100 行各带明细就是 100 次额外查询）。
	if !strings.Contains(api, "l.child_id = i.id") || !strings.Contains(api, "l.parent_id = i.id") {
		t.Error("列表接口要带父子数量：不然列表上看不出「这行是共同根因」，" +
			"而这正是点进去的理由")
	}
	// 判据必须来自引擎（incident.IsResourceKey），不能在这层按 anchor_level 自己推。
	//
	// ⚠️ 必须**逐接口**断言，不能只 grep 整个文件有没有出现过这个函数名。
	// 第一版就是这么写的，bug 注入立刻证明了它挡不住：把详情接口那一行删掉，
	// 列表接口还留着一行，整文件 grep 依然命中、测试全绿 ——
	// 而那一刻的症状是"列表上标了共同根因、点进去没有"，正是这条测试要防的事。
	for _, fn := range []string{
		"func (s *Server) handleGetIncident(",
		"func (s *Server) handleListIncidents(",
	} {
		if !strings.Contains(funcBody(t, api, fn), "incident.IsResourceKey(") {
			t.Errorf("%s 没有算 is_resource。读侧自己按 anchor_level 推的话，"+
				"与引擎的 scope=global 分支会漂移 —— 同一个实例在通知层是父、在页面上不是。", fn)
		}
	}
}
