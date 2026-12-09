package rca

import (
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
func TestFindingColsMatchesScan(t *testing.T) {
	// scanFinding 里的 Scan(...) 实参个数。数错会直接在这里暴露，
	// 逼着改动者同步 —— 这正是这个测试存在的意义。
	// （加列时先改这里，测试失败就说明忘了改 scanFinding 或 findingCols。）
	const scanArgs = 21
	cols := splitCols(findingCols)
	if len(cols) != scanArgs {
		t.Fatalf("findingCols 有 %d 列，scanFinding 扫 %d 个字段 —— 必须同步改",
			len(cols), scanArgs)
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
