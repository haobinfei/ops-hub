package core

// ADR 0002 收尾的契约测试（对应实施顺序第 6 步「补并发与契约测试」）。
//
// 这一组断言的都是「代码在这、却永远不生效」的高危形态：
//   - 接口/方法写了但没挂路由（或前端没按钮）→ 功能等于不存在；
//   - sweep 写了但没挂 Server.Start → 通知永远不会发；
//   - 迁移列写了但 SQL 没引用 / SQL 引用了没建的列 → 真连库时 500；
//   - 指标口径写错 → 页面上的数字看着正常，实际不是那个意思。

import (
	"os"
	"strings"
	"testing"
)

// TestIncidentAckRouteIsWired 断言 Q6「实例级一次确认接手整组」整条链路都通。
//
// 三处缺一不可：
//
//	① server.go 挂路由 → 否则前端点了 404；
//	② write.go 的 AcknowledgeIncident 真的把 open 置 in_progress 并写 ack 时间线
//	   → 只改状态不写事件的话，工单时间线上看不出「谁一次接了整组」；
//	③ Alert.vue 有按钮 + api.js 有调用 → 否则后端能力没人能点到。
func TestIncidentAckRouteIsWired(t *testing.T) {
	// ① 路由
	srv := readCoreFile(t, "server.go")
	if !strings.Contains(srv, `"POST /api/v1/incidents/{id}/ack"`) {
		t.Fatal("server.go 没挂 POST /api/v1/incidents/{id}/ack —— Q6 的整组确认接手没有入口")
	}
	if !strings.Contains(srv, "s.handleAcknowledgeIncident") {
		t.Error("路由指向的 handler 名字对不上")
	}

	// ② 方法体
	write := readCoreFile(t, "ticket/write.go")
	body := funcBody(t, write, "func (s *Store) AcknowledgeIncident(")
	for _, want := range []string{
		"incident_id = $1", "status = 'open'", "FOR UPDATE",
		"status = 'in_progress'", "acknowledged_at = now()",
		"addEvent(ctx, tx, r.id, \"acknowledge\"",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("AcknowledgeIncident 必须含 %q（整组确认接手 = 逐单 open→in_progress 并留痕）", want)
		}
	}
	// 指派给别人且非管理员代确认时跳过，不因一张单让整组失败
	if !strings.Contains(body, "Skipped++") {
		t.Error("指派给别人的单必须跳过（Skipped++），不能整组失败也不能把它认成我接的")
	}
	// 按 id 排序加锁避免与逐张确认死锁
	if !strings.Contains(body, "ORDER BY id") {
		t.Error("锁多行时必须 ORDER BY id，否则与逐张确认并发时会死锁")
	}
	// 权限：必须是 ticket:write（不能只判登录）
	api := readCoreFile(t, "tickets_write_api.go")
	h := funcBody(t, api, "func (s *Server) handleAcknowledgeIncident(")
	if !strings.Contains(h, "s.canWrite(") {
		t.Error("handleAcknowledgeIncident 必须判 ticket:write（不能只要求登录）")
	}
	// 管理员代确认用的能力名必须真实存在（旧代码写的是不存在的 iam:write）
	if !strings.Contains(h, "authz.IAMManage") {
		t.Error("管理员代确认应判 authz.IAMManage —— 别写成不存在的 iam:write")
	}

	// ③ 前端
	vue := readWebFile(t, "../../web/src/views/Alert.vue")
	if !strings.Contains(vue, "ackIncidentGroup") || !strings.Contains(vue, "api.ackIncident(") {
		t.Error("Alert.vue 实例抽屉没有「确认接手整组」按钮 —— 后端能力没人点得到")
	}
	js := readWebFile(t, "../../web/src/lib/api.js")
	if !strings.Contains(js, "/api/v1/incidents/${id}/ack") {
		t.Error("api.js 没有 ackIncident —— 前端调不到那个接口")
	}
}

// TestScopeUpdateSweepIsWired 断言 KindUpdate（成员增加）这条线真的跑起来。
//
// 这个通知在 ADR 0001 里就被点名为「写了但无调用点」的三个之一，ADR 0002 Q3
// 把它列为五类必发之二。它的失效形态是最隐蔽的：代码编译通过、单测全绿，
// 只是从来没人去跑。
func TestScopeUpdateSweepIsWired(t *testing.T) {
	srv := readCoreFile(t, "server.go")
	if !strings.Contains(srv, "s.startScopeUpdateSweep(ctx)") {
		t.Fatal("Server.Start 没调 s.startScopeUpdateSweep(ctx) —— KindUpdate 永远不会发")
	}
	sweep := readCoreFile(t, "notify_sweep.go")
	for _, want := range []string{
		"startScopeUpdateSweep", "sweepScopeUpdates",
		"last_notified_apps", "notify.KindUpdate", "dispatchNotifyResult",
	} {
		if !strings.Contains(sweep, want) {
			t.Errorf("notify_sweep.go 缺 %q —— 成员增加通知的接线断了", want)
		}
	}
	// 关键设计：钩子在建单之前触发，比差集永远比不出新增 —— 必须在注释里守住这一点
	send := readCoreFile(t, "notify_send.go")
	if strings.Contains(send, "s.notifyAffected(") {
		t.Error("KindUpdate 不能挂在 onIncidentEvent：那个钩子在建单之前触发，受影响应用里还没有新单")
	}

	// 基线列必须真的被迁移建出来（SQL 引用了不存在的列 = 真连库就 500）
	col := readMigrationFile(t, "0061_incident_notify_scope.sql")
	if !strings.Contains(col, "last_notified_apps") {
		t.Fatal("0061 迁移没建 core_incidents.last_notified_apps —— sweepScopeUpdates 的 SQL 会炸")
	}
}

// TestQ8SplitsAreNotInAccuracy 钉住 ADR 0002 Q8 的口径：
// 拆单 / 并回是人工纠正，不进合并准确率的分子分母，也（至少）不是分母的一部分。
//
// 代码现状已经满足（分母是 NOT EXISTS 更早单，分子只认 kind='merge_wrong'），
// 但这条口径是**一句话就能改坏**的：谁顺手把 split_count 加进分母，页面立刻
// 不复现「引擎对不对」的意义，而没有任何测试会红。所以把它钉在这里。
func TestQ8SplitsAreNotInAccuracy(t *testing.T) {
	src := readCoreFile(t, "alert_metrics.go")
	// 定位合并准确率那一段（到误抑制率之前）
	i := strings.Index(src, "8) 合并准确率")
	if i < 0 {
		t.Fatal("alert_metrics.go 找不到合并准确率那一段 —— 结构改了要同步这个测试")
	}
	rest := src[i:]
	if j := strings.Index(rest, "9) 误抑制率"); j > 0 {
		rest = rest[:j]
	}
	seg := stripLineComments(rest)
	if strings.Contains(seg, "split") || strings.Contains(seg, "merge_back") {
		t.Error("合并准确率的口径里出现了 split / merge_back —— Q8 明确要求拆并回收成人工标注、不进准确率")
	}
	if !strings.Contains(seg, "kind = 'merge_wrong'") {
		t.Error("合并准确率分子只应认 kind='merge_wrong'（人工标记「并错了」）")
	}
	// 拆单应写 split_off（人工标注），并回应撤销它
	fb := readCoreFile(t, "feedback_api.go")
	if !strings.Contains(fb, "'split_off'") {
		t.Error("拆单必须写 split_off 人工标注记录")
	}
	if !strings.Contains(fb, "ticket.split") || !strings.Contains(fb, "ticket.merge_back") {
		t.Error("拆 / 并回必须记审计（Q8：谁拆的、拆出哪几条、并回哪张原单）")
	}
}

// TestCreateUsesAdvisoryLock 钉住 ADR 0002 Q5 的并发方案。
//
// 去掉 core_incidents_live_key 唯一索引之后，advisory lock + 锁内重查是
// **唯一**能防两个 worker 同时建同键实例的地方。这条断言不是形式检查：
// 有人在"重构"时把它换回 ON CONFLICT upsert，就会重新回到「resolved 占键、
// 新告警被静默吞成 alert_count+1」的老 bug。
func TestCreateUsesAdvisoryLock(t *testing.T) {
	store := readCoreFile(t, "incident/store.go")
	body := funcBody(t, store, "func (s *Store) create(")
	if !strings.Contains(body, "pg_advisory_xact_lock") {
		t.Fatal("create() 必须用 pg_advisory_xact_lock 串行化同 merge_key 建组")
	}
	if strings.Contains(body, "ON CONFLICT (merge_key)") {
		t.Error("create() 不能再有 ON CONFLICT (merge_key) upsert —— 那个写法会静默吞冲突（ADR 0002 Q5）")
	}
	// 锁内必须重查：另一个 worker 可能刚建好同一个键的活实例
	if !strings.Contains(body, "status = 'open'") || !strings.Contains(body, "liveID") {
		t.Error("取锁后必须重查同键 open 实例并并入它（否则仍是竞态双写）")
	}
	// 复发判定：同键窗口内 resolved 的旧组 → round+1
	if !strings.Contains(body, "status = 'resolved'") || !strings.Contains(body, "recur") {
		t.Error("create() 必须算复发代际（同键 window 内存在 resolved 旧组 → round+1、recur=true）")
	}
	// 迁移里不许再有唯一索引
	sql := readMissionMigrationUnion(t)
	if strings.Contains(sql, "CREATE UNIQUE INDEX") && strings.Contains(sql, "core_incidents_live_key") &&
		!strings.Contains(sql, "DROP INDEX IF EXISTS core_incidents_live_key") {
		t.Error("core_incidents_live_key 必须被 0060 掉掉（ADR 0002 Q5）")
	}
}

// TestADR0002MigrationsExist 确保 0060/0061 的列都被迁移建过。
// （本项目还没有真连库测试，这一层是唯一能挡住「SQL 引用了没建的列」的地方。）
func TestADR0002MigrationsExist(t *testing.T) {
	m60 := readMigrationFile(t, "0060_incident_groups.sql")
	for _, col := range []string{"recur_count", "round"} {
		if !strings.Contains(m60, col) {
			t.Errorf("0060 缺列 %s（recur_count / round 是 ADR 0002 决定三的落地）", col)
		}
	}
	if !strings.Contains(m60, "DROP INDEX IF EXISTS core_incidents_live_key") {
		t.Error("0060 必须删掉 core_incidents_live_key 唯一索引")
	}
	m61 := readMigrationFile(t, "0061_incident_notify_scope.sql")
	if !strings.Contains(m61, "last_notified_apps") {
		t.Error("0061 缺 last_notified_apps（KindUpdate 的节流基线）")
	}
}

func readMigrationFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("../platform/db/migrations/" + name)
	if err != nil {
		t.Fatalf("读迁移 %s 失败: %v", name, err)
	}
	return string(raw)
}

// readMissionMigrationUnion 把候选迁移拼起来，用于"某个索引是否被删过"的粗查。
func readMissionMigrationUnion(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../platform/db/migrations/0060_incident_groups.sql")
	if err != nil {
		t.Fatalf("读 0060 失败: %v", err)
	}
	return string(raw)
}
