package db

import (
	"os"
	"strings"
	"testing"
)

// TestDropRuleRunbookMigrationContract 迁移契约（ADR 0005）：
// alert_rules.runbook 列被 0066 删除；历史迁移 0063 保持不可变；
// 规则物化 INSERT 不再出现 runbook。
func TestDropRuleRunbookMigrationContract(t *testing.T) {
	sql := stripSQLComments(t, "migrations/0066_drop_rule_runbook.sql")
	if !strings.Contains(sql, "ALTER TABLE alert_rules DROP COLUMN IF EXISTS runbook") {
		t.Error("迁移 0066 必须删除 alert_rules.runbook 列（DROP COLUMN IF EXISTS）")
	}

	// 新迁移编号应排在现有迁移之后（按文件名排序）。
	files, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".sql") {
			names = append(names, f.Name())
		}
	}
	last := names[len(names)-1]
	if last < "0066_drop_rule_runbook.sql" {
		t.Errorf("0066_drop_rule_runbook.sql 应是最新迁移，实际最后一个是 %s", last)
	}

	// 历史迁移 0063 不可篡改：仍保留当时建表时的 runbook 列定义。
	hist := stripSQLComments(t, "migrations/0063_alert_rules_center.sql")
	if !strings.Contains(hist, "runbook") {
		t.Error("历史迁移 0063 不应被修改：它记录的是当时建表时的列")
	}

	// 物化 INSERT 不再写 runbook（否则迁移后物化会失败）。
	store := readRepoFile(t, "../../core/rules/store.go")
	if strings.Contains(store, "INSERT INTO alert_rules") && strings.Contains(store, "runbook") {
		t.Error("core/rules/store.go 的 alert_rules 物化 / 写入不得再出现 runbook 列")
	}
}
