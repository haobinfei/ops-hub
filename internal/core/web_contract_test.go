package core

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// 跨端一致性：**前端路由/能力与后端判权必须说同一件事**。
//
// 为什么值得一个 Go 测试去读前端源文件：
//   这两种不一致的症状都**不报错**，只是"某处点不动"，最难查 ——
//   ① `domains.js` 的 cap 比后端松 → 导航里看得见，点进去 403。
//   ② `domains.js` 的 cap 比后端紧 → 页面在导航里消失，用户以为功能没了。
//
// 本项目已经栽过同类："一份判据两处实现"（PRD 02 §0 #11：后端与前端各写了一份
// "判急"，后端那版漏了 `After=0` → 排序排反）。那两个文件是两个语言、没法共享
// 代码，所以只能在这里把**必须一致的那一点**断言下来。
//
// 这不是通用的"前端规范检查"：只断言后端真正依赖的两个契约点。
// web/ 与本仓库同仓，CI 的 `go test ./...` 会一起检出；文件不在就**直接失败**
// （不是 skip）—— 位置变了要有人来改这个测试，而不是它悄悄不跑了。

// subscriptionDomainCap 是订阅视图域的要求。
//
// 后端 `handleMyIncidents` 判的是 `authz.TicketRead`（**不是 alert:read**），
// 所以前端注册表的 cap 也必须是 ticket:read。这一条尤其容易写错 ——
// 按直觉给"故障"配 alert:read 看着很合理，但那会让没有告警权限的研发
// 进不去自己的订阅视图，而"研发没有告警权限也能看自己的故障"正是它独立成域的理由。
func TestWebDomainCapMatchesBackend(t *testing.T) {
	js := readWebFile(t, "../../web/src/domains.js")

	// 从注册表里切出订阅视图域那一条（靠 key 定位，不靠行号）。
	key := "key: 'my-incident'"
	idx := strings.Index(js, key)
	if idx < 0 {
		t.Fatalf("web/src/domains.js 里找不到 %s —— 订阅视图域被改名或删了。\n"+
			"改名的同时必须更新这个测试，否则它会静默失效。", key)
	}
	// 取该条目的整段（到下一个条目的 `key:` 或数组结束 `];` 为止）。
	rest := js[idx:]
	end := len(rest)
	for _, stop := range []string{"\n    key: ", "\n  },"} {
		if at := strings.Index(rest[len(key):], stop); at >= 0 {
			if at+len(key) < end {
				end = at + len(key)
			}
		}
	}
	entry := rest[:end]

	if !strings.Contains(entry, "cap: 'ticket:read'") {
		t.Errorf("订阅视图域的 cap 必须是 ticket:read（与 handleMyIncidents 的判权一致）。\n"+
			"配成 alert:read 会让没有告警权限的研发进不去自己的订阅视图 ——\n"+
			"而『研发没有告警权限也能看自己的故障』正是它独立成域的理由。\n"+
			"该条目实际内容：\n%s", entry)
	}
	if strings.Contains(entry, "cap: 'alert:read'") {
		t.Error("订阅视图域不能配 alert:read")
	}
	// 路径要与通知深链对得上（incidentURL 之外的入口，这里只保证不自相矛盾）。
	if !strings.Contains(entry, "path: '/my-incident'") {
		t.Errorf("订阅视图域的 path 应为 /my-incident，实际：\n%s", entry)
	}
}

// ticketEventKindsFromMigration 从最新的 CHECK 约束里取出允许的 kind 集合。
//
// 取"最后一个出现的"约束：迁移是顺序执行的，后者覆盖前者。
func ticketEventKindsFromMigration(t *testing.T) map[string]bool {
	t.Helper()
	last := lastTicketKindConstraint(t)
	allowed := map[string]bool{}
	for _, m := range regexp.MustCompile(`'([a-z_]+)'`).FindAllStringSubmatch(last, -1) {
		allowed[m[1]] = true
	}
	return allowed
}

// lastTicketKindConstraint 返回最后一个（也就是当前生效的）CHECK 约束正文。
func lastTicketKindConstraint(t *testing.T) string {
	t.Helper()
	files, err := os.ReadDir("../../internal/platform/db/migrations")
	if err != nil {
		t.Fatalf("读迁移目录失败: %v", err)
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".sql") {
			names = append(names, f.Name())
		}
	}
	sort.Strings(names) // 文件名以 4 位序号开头，字典序 = 执行序

	// 只认 **core_ticket_events** 的 kind 约束。不能用一个宽的
	// `CHECK (kind IN (...))`：core_incident_edges / core_merge_feedback
	// / core_fault_branches 都有同形的约束（值完全不同），宽匹配会把
	// 别的表的集合当成"上一版"，报出一堆假缺失（本次第一版就踩了）。
	re := regexp.MustCompile(`(?s)CHECK \(kind IN \((.*?)\)\)`)
	named := regexp.MustCompile(`(?s)core_ticket_events_kind_check\s+CHECK \(kind IN \((.*?)\)\)`)
	initial := regexp.MustCompile(`(?s)CREATE TABLE IF NOT EXISTS core_ticket_events(.*?)\);`)

	var last string
	for _, n := range names {
		b, err := os.ReadFile("../../internal/platform/db/migrations/" + n)
		if err != nil {
			t.Fatalf("读 %s 失败: %v", n, err)
		}
		s := string(b)
		if m := named.FindStringSubmatch(s); m != nil {
			last = m[1]
			continue
		}
		// 0007 是建表语句里的内联约束（还没有名字），它是基线。
		if m := initial.FindStringSubmatch(s); m != nil {
			if k := re.FindStringSubmatch(m[1]); k != nil {
				last = k[1]
			}
		}
	}
	if last == "" {
		t.Fatal("找不到任何 core_ticket_events.kind 的 CHECK 约束 —— 迁移结构变了要改这个测试")
	}
	return last
}

// TestTicketEventKindConstraintIsMonotonic 钉住"改约束时不许丢掉已有值"。
//
// 这是本次（0052 加 merge_back）真实踩到的坑：写新迁移时凭记忆/照抄上一版
// 的 kind 列表，而真正"上一版"是**更晚**的那个迁移 —— 我照抄了 0047，
// 于是 0048 才加进去的 'claim_request' 被静默删掉。后果是订阅者点
// 「申请接手」时写事件报约束冲突（用户看到 500），而所有编译、vet、
// 现有测试全绿 —— 没有任何东西会主动提醒。
//
// 每个"加 kind"的迁移都必须让约束**单调增长**：新集合 ⊇ 旧集合。
// 这条测试逐版本比对，专门抓"某一次改列表时抄错了版本"。
func TestTicketEventKindConstraintIsMonotonic(t *testing.T) {
	files, err := os.ReadDir("../../internal/platform/db/migrations")
	if err != nil {
		t.Fatalf("读迁移目录失败: %v", err)
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".sql") {
			names = append(names, f.Name())
		}
	}
	sort.Strings(names)

	// 与 lastTicketKindConstraint 同源：只认 core_ticket_events 的约束，
	// 否则会把别的表（edges / merge_feedback / fault_branches）的 kind
	// 列表当成同一序列比对，报出一堆假缺失。
	re := regexp.MustCompile(`(?s)core_ticket_events_kind_check\s+CHECK \(kind IN \((.*?)\)\)`)
	initial := regexp.MustCompile(`(?s)CREATE TABLE IF NOT EXISTS core_ticket_events(.*?)\);`)
	inline := regexp.MustCompile(`(?s)CHECK \(kind IN \((.*?)\)\)`)
	kindRe := regexp.MustCompile(`'([a-z_]+)'`)

	var prev map[string]bool
	var prevFile string
	for _, n := range names {
		b, err := os.ReadFile("../../internal/platform/db/migrations/" + n)
		if err != nil {
			t.Fatalf("读 %s 失败: %v", n, err)
		}
		s := string(b)
		var body string
		if m := re.FindStringSubmatch(s); m != nil {
			body = m[1]
		} else if m := initial.FindStringSubmatch(s); m != nil {
			if k := inline.FindStringSubmatch(m[1]); k != nil {
				body = k[1]
			}
		}
		if body == "" {
			continue
		}
		cur := map[string]bool{}
		for _, k := range kindRe.FindAllStringSubmatch(body, -1) {
			cur[k[1]] = true
		}
		if prev != nil {
			var dropped []string
			for k := range prev {
				if !cur[k] {
					dropped = append(dropped, k)
				}
			}
			if len(dropped) > 0 {
				sort.Strings(dropped)
				t.Errorf("%s 的 kind 列表比 %s 少了 %v —— 改约束必须照抄**上一版**再追加，"+
					"不能从更早的版本抄（会静默丢掉后来加的值，写库时才报约束冲突）",
					n, prevFile, dropped)
			}
		}
		prev, prevFile = cur, n
	}
}

// 前端的时间线 kind 映射必须覆盖**后端真的会写进时间线**的那些 kind。
//
// 少一条不会报错，只会把生词直接显示给用户（例如时间线上出现一个 `split`）。
// 后端写事件的唯一落点是 `feedback_api.go` 与 `ticket/write.go` 的 addEvent，
// 这里用"约束允许的 kind"减去"已知只落在别的表、永不进时间线"的那几个来近似。
//
// 为什么要减：0047 的 CHECK 同时允许 `split` 与 `merge_wrong`，但
// `merge_wrong` 只写 `core_merge_feedback`（grep 全仓无 INSERT 到 events），
// 从没进过时间线。要求前端为它准备文案等于要求一条走不到的分支。
func TestWebTicketKindMetaCoversTimelineKinds(t *testing.T) {
	allowed := ticketEventKindsFromMigration(t)

	// 只在别的表、不进工单时间线的 kind（改这里要同时确认全仓没有 INSERT 进 events）。
	notInTimeline := map[string]bool{
		"merge_wrong": true, // 只写 core_merge_feedback
	}
	// 前端 KIND_META 里已映射的 kind。
	vue := readWebFile(t, "../../web/src/views/Tickets.vue")
	at := strings.Index(vue, "const KIND_META")
	if at < 0 {
		t.Fatal("Tickets.vue 里找不到 KIND_META —— 改了要同步这个测试")
	}
	body := vue[at:]
	if end := strings.Index(body, "};"); end > 0 {
		body = body[:end]
	}
	mapped := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\s*([a-z_]+):\s*\{`).FindAllStringSubmatch(body, -1) {
		mapped[m[1]] = true
	}

	var missing []string
	for k := range allowed {
		if notInTimeline[k] {
			continue
		}
		if !mapped[k] {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("前端 KIND_META 缺少这些 kind：%v\n"+
			"后端会把它们写进时间线，缺一条就会把生词直接显示给用户。", missing)
	}

	// 反向：前端映射了约束不允许的 kind = 那条分支永远走不到（或约束漏了值）。
	var unknown []string
	for k := range mapped {
		if !allowed[k] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	if len(unknown) > 0 {
		t.Errorf("前端 KIND_META 映射了 CHECK 约束里没有的 kind：%v\n"+
			"要么是约束忘了加值（写库会失败），要么是前端多了一条走不到的分支。", unknown)
	}
}

// readWebFile 读仓库里的前端文件。读不到就**失败**（不是 skip）：
// 这两个契约点的位置变了必须有人来改测试，而不是让它悄悄不跑。
func readWebFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(rel)
	if err != nil {
		t.Fatalf("读 %s 失败（前端文件位置变了？这个测试要跟着改）: %v", rel, err)
	}
	return string(b)
}

// 后端下发了父子字段，前端必须真的渲染出来 —— 否则就是"接口改了、页面没改"。
//
// 这是本项目最熟悉的一类静默失效：`is_resource` / `children` 在 JSON 里好好的，
// 列表上看不出任何异常（那一列本来就是空的），而"10 个症状 = 1 个共同根因"
// 这个 PRD 05 #2 的全部价值**一点都没落到页面上**。没有任何报错、没有任何
// 日志，只有"这个功能好像没做"。
//
// 断言的是"页面读了这几个字段"，不是具体排版：排版会变，字段名与后端是契约。
func TestWebRendersIncidentLinks(t *testing.T) {
	vue := readWebFile(t, "../../web/src/views/Alert.vue")
	for _, field := range []string{"incOpen.parents", "incOpen.children", "inc.is_resource"} {
		if !strings.Contains(vue, field) {
			t.Errorf("Alert.vue 里没有用到 %s —— 后端下发了父子关联但前端没渲染，"+
				"「10 个症状 = 1 个共同根因」在页面上等于没做（而且不会有任何报错）", field)
		}
	}
	// 父子详情要能点进对端实例：不能点的话运维只能自己复制 id 去搜。
	for _, fn := range []string{"openIncident(p.id)", "openIncident(c.id)"} {
		if !strings.Contains(vue, fn) {
			t.Errorf("Alert.vue 里没有 %s —— 关联实例行不可点，运维得自己找那个实例", fn)
		}
	}
}

// 预览接口的 kinds 必须与 notify.AllKinds() 是**同一份**。
//
// 写死一份列表的话，新增 kind 时预览页的下拉框会少一项，而前端不报错 ——
// 只是那一类通知永远没机会在配置阶段被看到，等真出事才发现模板写错了。
func TestPreviewKindsComeFromAllKinds(t *testing.T) {
	src := readWebFile(t, "notify_preview_api.go")
	if !strings.Contains(src, "kindStrings()") {
		t.Error("预览接口的 kinds 不再来自 notify.AllKinds() —— 又会漂成两份")
	}
	api := readWebFile(t, "notify/dispatcher.go")
	if !strings.Contains(api, "func AllKinds()") {
		t.Fatal("notify.AllKinds() 不在了，测试要跟着改")
	}
}
