package core

// 2026-12-11 生产实测抓到的三个 500 的防回归断言。
//
// 三处的共同点：**编译过、vet 过、单测全绿，只在真连库访问那个接口时才炸**，
// 而接口只回一句"查询失败"——真实原因（列不存在 / 类型扫不进去 / 旧列名）
// 只在日志里。
//
//	① /api/v1/my-incidents     查 core_tickets.app_owner，该列从未被创建
//	② /api/v1/config/playbooks playbookCols 裸时间列扫进 string
//	③ /api/v1/alerts/metrics   用旧列名 e.busi_group_id（0023 已改名）
//
// 本项目没有真连库测试（#19 待做），所以这一层能做的只有
// "断言这几处 SQL 与它们引用的列确实对得上"。断言很笨，但挡住的正是
// "某个页面点了才 500"这一类只能在生产发现的问题。

import (
	"os"
	"strings"
	"testing"
)

// coreTicketsColumns 从迁移里累加 core_tickets 的全部列名。
//
// 为什么必须真解析迁移、而不是写一份清单常量：这份清单的**全部意义**
// 就是"代码引用的列在迁移里真的建过"。写死常量的话，迁移改了、
// 常量没动，断言照样绿 —— 它变成一句自我实现的判据。
//
// 必须覆盖三种形态，少一种就会把真实存在的列判成缺失
// （首版只认"ALTER + ADD COLUMN 写在同一行"，于是把多行的 incident_id
// 和由 RENAME 得来的 team_name 都误报成不存在）：
//
//	① CREATE TABLE 里的列定义
//	② ALTER TABLE ... ADD COLUMN IF NOT EXISTS（**可能跨行**）
//	③ ALTER TABLE ... RENAME COLUMN old TO new
//
// 做法是按 `;` 切语句、剥注释，再逐条判目标表。不追求完整 SQL 解析。
func coreTicketsColumns(t *testing.T) map[string]bool {
	t.Helper()
	dir := "../platform/db/migrations"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读迁移目录失败: %v", err)
	}
	cols := map[string]bool{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		raw, err := os.ReadFile(dir + "/" + e.Name())
		if err != nil {
			t.Fatalf("读 %s 失败: %v", e.Name(), err)
		}
		for _, stmt := range sqlStatements(string(raw)) {
			lower := strings.ToLower(collapseSpace(stmt))

			// ① CREATE TABLE core_tickets ( ... )：取括号里的列定义首词。
			if i := strings.Index(lower, "create table"); i >= 0 {
				rest := lower[i:]
				if !strings.Contains(rest, "core_tickets") {
					continue
				}
				open := strings.Index(rest, "(")
				closeIdx := strings.LastIndex(rest, ")")
				if open < 0 || closeIdx <= open {
					continue
				}
				for _, part := range strings.Split(rest[open+1:closeIdx], ",") {
					f := strings.Fields(strings.TrimSpace(part))
					if len(f) < 2 {
						continue
					}
					// 跳过表级约束（PRIMARY KEY (...) / UNIQUE (...) / CHECK ...）
					switch f[0] {
					case "primary", "unique", "check", "foreign", "constraint", "exclude":
						continue
					}
					cols[strings.Trim(f[0], `"`)] = true
				}
				continue
			}

			if !strings.Contains(lower, "core_tickets") {
				continue
			}
			// ② ADD COLUMN [IF NOT EXISTS] <name>
			if i := strings.Index(lower, "add column"); i >= 0 {
				rest := lower[i+len("add column"):]
				rest = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), "if not exists"))
				if f := strings.Fields(rest); len(f) > 0 {
					cols[strings.Trim(f[0], ",")] = true
				}
			}
			// ③ RENAME COLUMN old TO new
			if i := strings.Index(lower, "rename column"); i >= 0 {
				rest := lower[i+len("rename column"):]
				if j := strings.Index(rest, " to "); j >= 0 {
					after := strings.Fields(strings.TrimSpace(rest[j+len(" to "):]))
					if len(after) > 0 {
						cols[strings.Trim(after[0], ",;")] = true
					}
				}
			}
			// RENAME TO（整表改名）不产生列，忽略。
		}
	}
	if len(cols) < 10 {
		t.Fatalf("只解析出 %d 个 core_tickets 列，解析逻辑可能失效了（迁移被重构？）", len(cols))
	}
	return cols
}

// sqlStatements 按 `;` 切语句并剥掉 `--` 行注释与空行。
//
// 切语句是为了让"ALTER TABLE core_tickets"与它后面几行的
// "ADD COLUMN IF NOT EXISTS xxx" 落进同一条，跨行写法不再漏判。
func sqlStatements(src string) []string {
	var out []string
	for _, stmt := range strings.Split(src, ";") {
		var kept []string
		for _, ln := range strings.Split(stmt, "\n") {
			if strings.HasPrefix(strings.TrimSpace(ln), "--") {
				continue
			}
			kept = append(kept, ln)
		}
		if s := strings.TrimSpace(collapseSpace(strings.Join(kept, " "))); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// collapseSpace 把连续空白压成一个空格（多行 ALTER 合并后要靠它做字段切分）。
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// TestSubscriptionQueryColumnsExist 断言订阅视图引用的每张列都真的建过。
//
// 这条正是 /api/v1/my-incidents 那个 500 的护栏：tk.app_owner 从未被创建，
// 而订阅视图的 unit 测试全绿 —— 因为它们测的是 IncidentScope / MyAffected
// 这些纯函数，谁也没去问"SQL 里的列存在吗"。
func TestSubscriptionQueryColumnsExist(t *testing.T) {
	src := funcBody(t, readCoreFile(t, "subscription_api.go"), "func (s *Server) handleMyIncidents(")
	cols := coreTicketsColumns(t)

	// 订阅查询里以 tk./t. 前缀引用 core_tickets 的列，逐个核对存在性。
	// 只取形如 tk.<name> 的标识符，排除 SQL 关键字与函数。
	for _, ref := range []struct {
		expr string
		col  string
	}{
		{"tk.severity", "severity"},
		{"tk.app_owner", "app_owner"},
		{"tk.status", "status"},
		{"tk.id", "id"},
		{"tk.incident_id", "incident_id"},
		{"tk.team_name", "team_name"},
	} {
		if !strings.Contains(src, ref.expr) {
			t.Errorf("订阅查询里应当有 %s（若已改写请同步更新本测试）", ref.expr)
			continue
		}
		if !cols[ref.col] {
			t.Errorf("订阅查询引用了 core_tickets.%s，但**没有任何迁移建过这一列**：\n"+
				"症状是 /api/v1/my-incidents 直接 500「查询失败」，\n"+
				"而纯函数单测全绿（它们不碰 SQL 里的列名）。", ref.col)
		}
	}
}

// TestCoreTicketsAppOwnerIsWrittenWhenAlertBuilt 断言两张建单 SQL 都带 app_owner。
//
// 光有列还不够：列存在但 INSERT 不写，它永远是空串，
// 于是"受影响应用的负责人"永远是空 —— 而订阅视图按 owner 判归属的那一级
// 静默失效（不报错，只是永远匹配不上）。
//
// ⚠️ 判据必须**逐条 INSERT**看，不能数 `app_id, app_service, app_owner, app_tier`
// 这个子串出现几次：ingest.go 里 core_alert_events 的 INSERT（第 84 行附近）
// 写的是一模一样的列清单，把它的那次出现算进来的话，漏掉一处建单仍能得到
// 2 次命中、断言照样绿。（首版就是这么写的，注入验证时实测到了这个假绿。）
func TestCoreTicketsAppOwnerIsWrittenWhenAlertBuilt(t *testing.T) {
	src := readCoreFile(t, "ticket/ingest.go")

	// 只取"往 core_tickets 插单"的语句，逐条判。
	stmts := sqlStatements(src)
	writes := 0
	for _, st := range stmts {
		lower := strings.ToLower(st)
		if !strings.Contains(lower, "insert into core_tickets") {
			continue
		}
		writes++
		if !strings.Contains(st, "app_owner") {
			t.Errorf("有一条 INSERT INTO core_tickets 没有写 app_owner：\n%s\n"+
				"少写一处的表现是那类单的 owner 永远为空，\n"+
				"订阅视图按 owner 的归属判定静默失效（不报错，只是永远匹配不上）",
				truncate(st, 220))
		}
	}
	if writes < 2 {
		t.Fatalf("只找到 %d 条 INSERT INTO core_tickets，应当有 2 条"+
			"（普通建单 + 证据孤儿单）—— 建单入口被重构了？本测试要跟着改", writes)
	}

	// 值列表里也要真的传进去（列名写了、$n 没给，SQL 会报参数个数不匹配）。
	if !strings.Contains(src, "appService, appOwner, appTier") {
		t.Error("ingest.go 的参数列表里没有 appOwner —— 列写了却没传值")
	}
}

// truncate 用于把过长的 SQL 片段裁短后放进失败信息。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + " …"
}

// TestPlaybookColsFormatsTimestamps 断言 playbookCols 的时间列走了 to_char。
//
// PlaybookRow 把 created_at / updated_at 声明成 string，而 pgx 的
// timestamptz codec 只认 TimestamptzScanner（只有 *time.Time 实现）——
// 裸列扫进 *string 得到 scanPlanFail，整条查询报
// "cannot scan timestamptz into *string"。
//
// 判据是"这两个列被 to_char 包着"，不是"文件里出现过 to_char"：
// 后者在别名、其它查询里都可能命中，挡不住把裸列改回去。
func TestPlaybookColsFormatsTimestamps(t *testing.T) {
	src, err := os.ReadFile("../rca/playbook_admin.go")
	if err != nil {
		t.Fatalf("读 ../rca/playbook_admin.go 失败: %v", err)
	}
	text := string(src)
	const marker = "playbookCols = `"
	i := strings.Index(text, marker)
	if i < 0 {
		t.Fatal("找不到 playbookCols 定义（改名了？这个测试要跟着改）")
	}
	body := text[i+len(marker):]
	if k := strings.Index(body, "`"); k >= 0 {
		body = body[:k]
	}
	for _, col := range []string{"created_at", "updated_at"} {
		if !strings.Contains(body, "to_char("+col) {
			t.Errorf("playbookCols 里 %s 必须是 to_char(%s, ...)：\n"+
				"PlaybookRow 把它声明成 string，而 pgx 扫不了 timestamptz → *string。\n"+
				"裸列的后果是 /api/v1/config/playbooks 直接 500「查询失败」。\n"+
				"全仓其它 8 处 string 接时间列都是 to_char，别只抄隔壁的 config/branches\n"+
				"（它没炸只是因为 fault_branches 压根没有时间列）。", col, col)
		}
	}
}

// TestAlertMetricsUsesRenamedTeamColumn 断言度量查询没有残留旧列名。
//
// core_alert_events.busi_group_id 在迁移 0023 就改名成 team_name 了
// （同批还有 core_tickets 的那一列）。旧名不会给出"列不存在"以外的提示，
// 症状是整条 SQL 报错、/api/v1/alerts/metrics 只回"度量查询失败"。
func TestAlertMetricsUsesRenamedTeamColumn(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "alert_metrics.go"), "func (s *Server) computeAlertMetrics(")
	if strings.Contains(body, "busi_group_id") {
		t.Error("alert_metrics.go 里还有旧列名 busi_group_id：\n" +
			"core_alert_events 的这一列在迁移 0023 已改名 team_name，\n" +
			"写旧名会让整个度量查询报错（页面只显示「度量查询失败」）")
	}
	// 反向：确认它确实用了新名（否则上面那条在"整段 SQL 被删掉"时也绿）。
	if !strings.Contains(body, "e.team_name") {
		t.Error("度量查询里找不到 e.team_name —— 静默条件按团队过滤的那三处呢？\n" +
			"整段删掉也能让上一条断言变绿，所以这里反向钉一下它在场")
	}
}

// TestRenamedColumnHasNoStaleReferences 兜底扫全仓：旧列名不该在任何活代码里。
//
// 单点断言容易漏（这次就是三处都漏了）。全仓扫一遍，加新的地方也会被挡。
// 只看 .go，且剥掉注释 —— 注释里解释"这一列改过名"是允许的、也是应该的。
func TestRenamedColumnHasNoStaleReferences(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读 internal/core 失败: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") ||
			strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(e.Name())
		if err != nil {
			t.Fatalf("读 %s 失败: %v", e.Name(), err)
		}
		if strings.Contains(stripLineComments(string(raw)), "busi_group_id") {
			t.Errorf("%s 里出现旧列名 busi_group_id（0023 已改名 team_name）——\n"+
				"这类残留的症状是某条查询整体报错，而接口只回一句笼统的失败提示", e.Name())
		}
	}
}
