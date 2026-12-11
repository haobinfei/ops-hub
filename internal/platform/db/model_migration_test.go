package db

import (
	"os"
	"strings"
	"testing"
)

// 0054 / 0055 是 #18（大模型三批）的迁移。两处最容易静默失效的地方：
//
//	① kind 的 CHECK 值域漏一类 → 那一类建议永远存不进去，
//	   而报错发生在 INSERT 时（页面点"生成建议"得 500），
//	   "少一类"从表面上完全看不出来
//	② label 写成 NOT NULL     → 导出与标注必须同时发生，
//	   逼着导出时硬填假标签，一致率把假标签算进去
//
// 本项目没有真连库测试（#19 待做），所以断言的是"这两张表与它们的值域确实在"。
func TestModelSuggestionsMigrationHasAllKinds(t *testing.T) {
	src := stripSQLComments(t, "migrations/0054_model_suggestions.sql")

	if !strings.Contains(src, "CREATE TABLE IF NOT EXISTS core_model_suggestions") {
		t.Fatal("0054 必须建 core_model_suggestions 表（US-801~809 的落点）")
	}
	// 八类建议一个都不能少：分别是 US-801 / 802 / 803 / 804 / 805 / 806 / 807 / 809。
	for _, kind := range []string{
		"playbook_draft", "rule_mapping", "branch_condition",
		"disambiguation", "verdict_action", "false_positive",
		"edge_mining", "cross_incident_merge",
	} {
		if !strings.Contains(src, "'"+kind+"'") {
			t.Errorf("0054 的 kind CHECK 缺 %s：\n"+
				"缺一类的表现是「这一类建议生成时 INSERT 报错」——"+
				"页面上是 500，而「少一类建议」本身完全看不出来", kind)
		}
	}
	// 影子模式的两条地基：冻结输入快照 + 同目标去重。
	if !strings.Contains(src, "inputs      jsonb") {
		t.Error("0054 必须有 inputs 冻结输入快照列：\n" +
			"PRD §三.4 要求「任何自动落地都要留冻结输入快照，可回滚」——" +
			"模型换了之后没有它无法复盘「当时为什么这么建议」")
	}
	if !strings.Contains(src, "WHERE status = 'pending'") {
		t.Error("0054 的 (kind,target) 唯一索引必须是**部分索引**（仅 pending）：\n" +
			"全表唯一会把已采纳/已驳回的历史挤掉，而一致率正是拿它们算的")
	}
	// confidence 必须可空（无默认）：把"模型没给"伪装成"给了 0.5"会让一致率失真。
	if strings.Contains(src, "confidence  real NOT NULL") ||
		strings.Contains(src, "confidence  real DEFAULT") {
		t.Error("confidence 必须可空且无默认值：\n" +
			"「模型没给」与「给了 0.5」是两件事（与 core_quality_alert 的「无样本 ≠ 0%」同一口径）")
	}
}

func TestModelEvalMigrationLabelIsNullable(t *testing.T) {
	src := stripSQLComments(t, "migrations/0055_model_eval.sql")

	if !strings.Contains(src, "CREATE TABLE IF NOT EXISTS core_model_eval_cases") {
		t.Fatal("0055 必须建 core_model_eval_cases 表（离线评估集）")
	}
	// label 三选一 + 可空。
	for _, label := range []string{"real_incident", "threshold", "data_missing"} {
		if !strings.Contains(src, "'"+label+"'") {
			t.Errorf("0055 的 label 值域缺 %s（PRD §六.6 定的三个标签）", label)
		}
	}
	if !strings.Contains(src, "label IS NULL OR label IN") {
		t.Error("0055 的 label 必须是**可空**的三选一：\n" +
			"case 是「先导出、后标注」两件事，NOT NULL 会逼着导出时硬填假标签 ——" +
			"那比空着危险得多（一致率会把假标签算进去）")
	}
	// 回放与灰度必须可区分：两者的统计口径不同（回放有标准答案，灰度没有）。
	if !strings.Contains(src, "'replay'") || !strings.Contains(src, "'gray'") {
		t.Error("0055 的 source 必须区分 replay / gray：\n" +
			"回放集有标准答案、灰度集没有人工复核过，混在一起算一致率会高估")
	}
}

// stripSQLComments 去掉 `--` 注释行。
//
// 必须剥：注释里当然会写 kind 名与 "label IS NULL" 这类片段来**解释**设计，
// 不剥的话这些断言就退化成"注释里提过就算过" —— 删掉真代码照样绿。
func stripSQLComments(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败（迁移改名了？这个测试要跟着改）: %v", path, err)
	}
	var code []string
	for _, ln := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "--") {
			continue
		}
		code = append(code, ln)
	}
	return strings.Join(code, "\n")
}
