package rca

import (
	"os"
	"strings"
	"testing"
)

// findingCols 与 scanFinding 的扫描参数个数必须一致。
//
// 为什么值得单独测：这两处隔了十几行，加一列（#10 就一次加了 stale /
// rerun_reason / rerun_of / needs_review / alert_count 五列）很容易只改一处。
// 症状是整条查询报 "number of field descriptions must equal number of
// destinations"，而页面只显示"查询失败"，真实原因只在日志里。
//
// 同 2026-12-09 工单页那次事故（core_tickets 的列清单与 scan 错位）：
// 纯函数测试对这类结构性错误完全无感，只能靠字面量断言兜。
// countScanArgs 数出 scanFinding 里 Scan(...) 的实参个数（顶层逗号分隔）。
//
// 为什么必须真数而不是写个常量：这个测试的**全部意义**就是「加列时忘了改另一边」。
// 写死 `const scanArgs = 22` 的话，改动者把列删了、常量没动，测试照样绿 ——
// 它变成了一句自我实现的断言，什么都不防。（注入验证时实测到了这一点：
// 删掉一个 Scan 参数，测试仍然通过。）
//
// 不追求完整 Go 语法解析，只处理这个函数里的实际形态：实参都是简单标识符
// （&f.XXX / &evidence / new(...) / 字面量），没有嵌套括号与字符串逗号。
func countScanArgs(t *testing.T, src string) int {
	t.Helper()
	i := strings.Index(src, "func scanFinding(")
	if i < 0 {
		t.Fatal("找不到 scanFinding —— 被改名了？这个测试要跟着改")
	}
	body := src[i:]
	j := strings.Index(body, ".Scan(")
	if j < 0 {
		t.Fatal("scanFinding 里没有 Scan( 调用")
	}
	body = body[j+len(".Scan("):]
	// 到配对的右括号为止（实参里没有嵌套括号，数第一层即可）
	depth, end := 1, -1
	for k, r := range body {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = k
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		t.Fatal("Scan( 的右括号没找到")
	}
	args := 0
	for _, part := range strings.Split(body[:end], ",") {
		if strings.TrimSpace(part) != "" {
			args++
		}
	}
	return args
}

func TestFindingColsMatchesScan(t *testing.T) {
	cols := splitCols(findingCols)
	args := countScanArgs(t, readRCASrc(t, "rca.go"))
	if len(cols) != args {
		t.Fatalf("findingCols 有 %d 列，scanFinding 扫 %d 个字段 —— 必须同步改",
			len(cols), args)
	}
}

// rerun_of 是可空列（老数据 NULL），必须扫进 *string 或 ::text 后判空。
// 扫进 string 会重现工单页那次「可空列扫进非指针类型」的错误。
func TestFindingColsNullableRerunOf(t *testing.T) {
	if !strings.Contains(findingCols, "rerun_of::text") {
		t.Fatal("rerun_of 可空，列清单里必须 ::text；否则扫 NULL 会报错")
	}
}

// alert_count 是算出来的（jsonb_array_length），不能是列。
// 写成列名会在 alert_snapshot 为 NULL 时返回 NULL，扫进 int 直接报错。
func TestFindingColsAlertCountComputed(t *testing.T) {
	if !strings.Contains(findingCols, "jsonb_array_length(alert_snapshot)") {
		t.Fatal("alert_count 必须由 jsonb_array_length 算，不能直接取列名")
	}
}

// rcad 启动时的列检查必须覆盖 rca_finding 的每个新增列。
//
// 不检查的后果是「半上线」：迁移还没跑完，rcad 就起来了，那一轮查询报错、
// 被 logx.Error 记下然后 return —— 功能静默退化，日志里只有一条错误，
// 而「重跑」「待复核」「豁免」全都悄无声息地不工作。
// rca 已经为这个坑付出过一次代价（severity/labels 那次），所以这里钉住新列。
func TestRCadWaitsForEveryNewColumn(t *testing.T) {
	src, err := os.ReadFile("../rca/../../cmd/rcad/main.go")
	if err != nil {
		// 从 internal/rca 跑测试时路径是 cmd/rcad/main.go
		src, err = os.ReadFile("../../cmd/rcad/main.go")
		if err != nil {
			t.Skipf("读不到 cmd/rcad/main.go（工作目录不在预期位置）: %v", err)
		}
	}
	text := string(src)
	for _, col := range []string{
		"stale", "rerun_of", "anchor_up_seen", "review_skip_reason", "anchor_up_count",
		// 0058 多 Agent 引擎：engine / remediation 结果落库要用，
		// 缺了会让「跑完写回」整条 UPDATE 失败。
		"engine", "remediation",
		// 0059 自愈执行生命周期。缺 remediation_status 时 sweep 的
		// 「扫非终态」整轮报错，自愈永远停在 executing；
		// 缺后面几个会让落回执的 UPDATE 失败（列不存在）——
		// 表现为司命明明给了结论，页面却一直转圈。
		"remediation_status", "remediation_job_ids", "remediation_verify",
		"remediation_error", "remediation_finished_at", "remediation_notified_at",
		// 司命验收要拿它当「原故障背景」，缺了只能现拼（那时告警已恢复）。
		"original_ask",
		// 0062 实例级调查覆盖面：缺了它实例级查询/领取/补偿整轮报错。
		"incident_id",
	} {
		// 检查的是「有一步 SELECT ... column_name = '<col>'」，不是注释里提了就算
		if !strings.Contains(text, "column_name = '"+col+"'") {
			t.Errorf("rcad 的 waitForSchema 没有等待列 %s —— "+
				"半上线时相关查询会整轮静默失败", col)
		}
	}
}

// splitCols 按逗号切列清单并去掉空白，忽略空项。
// 不能直接 strings.Split：列清单是带缩进的多行字符串，
// 换行处的空白会让 len 多算，测试就会假失败。
func splitCols(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// computeNewRules 是 US-406「上次 N 条 / 这次 M 条」的核心：
// 真正有价值的是「多了什么」，不是两个数字。
func TestComputeNewRules(t *testing.T) {
	prev := []map[string]any{
		{"rule": "PG 连接数高"},
		{"rule": "5xx 比例高"},
	}
	cur := []map[string]any{
		{"rule": "PG 连接数高"},
		{"rule": "5xx 比例高"},
		{"rule": "OOM Kill"},
	}
	got := computeNewRules(prev, cur)
	if len(got) != 1 || got[0] != "OOM Kill" {
		t.Errorf("应识别出新增的 OOM Kill，得到 %v", got)
	}
}

// 同一条规则有多条实例时只算一次 —— 运维关心「多了一种告警」而非「多了几条」。
func TestComputeNewRulesDedupes(t *testing.T) {
	prev := []map[string]any{{"rule": "5xx"}}
	cur := []map[string]any{
		{"rule": "5xx"}, {"rule": "OOM"}, {"rule": "OOM"}, {"rule": "OOM"},
	}
	got := computeNewRules(prev, cur)
	if len(got) != 1 || got[0] != "OOM" {
		t.Errorf("同规则多条应去重成一个，得到 %v", got)
	}
}

// 首次调查（没有上一次）不该报「新增了全部」—— 那会把首屏染成一片红。
func TestComputeNewRulesFirstRunIsEmpty(t *testing.T) {
	cur := []map[string]any{{"rule": "A"}, {"rule": "B"}}
	if got := computeNewRules(nil, cur); got != nil {
		t.Errorf("首次调查不该标新增，得到 %v", got)
	}
	if got := computeNewRules([]map[string]any{}, cur); got != nil {
		t.Errorf("空的上一次也不该标新增，得到 %v", got)
	}
	// 反向：这次为空（比如模型侧没采到告警）时也不该造出负数差异
	if got := computeNewRules(cur, nil); got != nil {
		t.Errorf("本次为空不该标新增，得到 %v", got)
	}
}

// 没有 rule 字段的脏数据不该让整件事崩，也不该占一个空名。
func TestComputeNewRulesIgnoresEmptyRuleNames(t *testing.T) {
	prev := []map[string]any{{"rule": "A"}}
	cur := []map[string]any{{"rule": ""}, {"rule": "B"}, {}}
	got := computeNewRules(prev, cur)
	if len(got) != 1 || got[0] != "B" {
		t.Errorf("空规则名应被忽略，只保留 B，得到 %v", got)
	}
}
