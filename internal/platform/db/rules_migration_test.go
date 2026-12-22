package db

import (
	"os"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(rel)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", rel, err)
	}
	return string(b)
}

// TestRulesCenterMigrationContract 迁移契约测试（ADR 0003 测试决策 1）。
func TestRulesCenterMigrationContract(t *testing.T) {
	sql := readRepoFile(t, "migrations/0063_alert_rules_center.sql")
	for _, tbl := range []string{
		"alert_rules", "alert_rule_edges", "alert_rule_drafts", "alert_rule_draft_edges",
		"alert_rule_locks", "alert_rule_releases", "alert_rule_state",
	} {
		if !strings.Contains(sql, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Errorf("迁移 0063 缺表 %s", tbl)
		}
	}
	checks := []struct{ what, want string }{
		{"notify 约束允许 ticket/evidence", "notify          text NOT NULL CHECK (notify IN ('ticket', 'evidence'))"},
		{"scope 约束允许 NULL/entity/object", "scope IS NULL OR scope IN ('entity', 'object')"},
		{"signal 约束允许 NULL/threshold/point/availability", "signal IS NULL OR signal IN ('threshold', 'point', 'availability')"},
		{"边 kind CHECK 含五味", "kind IN ('causes', 'suppresses', 'implies', 'explains', 'masks')"},
		{"边 scope CHECK 含五条件", "scope IN ('global', 'same_cluster', 'same_node', 'same_service', 'depends_on')"},
		{"locks 主键 rule_id", "rule_id      text PRIMARY KEY"},
		{"releases version 唯一主键", "version      int PRIMARY KEY"},
		{"drafts 主键 rule_id", "rule_id      text PRIMARY KEY"},
		{"drafts base_version", "base_version int NOT NULL"},
		{"drafts rev", "rev          int NOT NULL"},
		{"drafts updated_by", "updated_by   text NOT NULL"},
	}
	for _, c := range checks {
		if !strings.Contains(sql, c.want) {
			t.Errorf("迁移 0063 约束缺失: %s（期望片段 %q）", c.what, c.want)
		}
	}
	// 历史清零不进自动迁移
	files, _ := os.ReadDir("migrations")
	for _, f := range files {
		b, _ := os.ReadFile("migrations/" + f.Name())
		if strings.Contains(string(b), "TRUNCATE core_tickets") || strings.Contains(string(b), "cleanup_alert_history") {
			t.Errorf("迁移 %s 不应包含历史清零（ADR 0003 §10：清库是运维脚本，不进自动迁移）", f.Name())
		}
	}
}

// TestCleanupAlertHistoryScriptContract 清理脚本契约。
func TestCleanupAlertHistoryScriptContract(t *testing.T) {
	sql := readRepoFile(t, "../../../deploy/sql/cleanup_alert_history.sql")
	upper := strings.ToUpper(sql)
	auditAt := strings.Index(upper, "INSERT INTO CORE_AUDIT")
	truncAt := strings.Index(upper, "\nTRUNCATE\n")
	commitAt := strings.Index(upper, "COMMIT;")
	if auditAt < 0 || truncAt < 0 || commitAt < 0 {
		t.Fatal("清理脚本必须包含 INSERT INTO core_audit、TRUNCATE、COMMIT")
	}
	if !(auditAt < truncAt && truncAt < commitAt) {
		t.Fatalf("清理脚本顺序必须为 先快照行数写审计 → TRUNCATE → 核对/提交（位置 %d/%d/%d）", auditAt, truncAt, commitAt)
	}
	cleared := []string{
		"core_tickets", "core_ticket_alerts", "core_ticket_events", "core_alert_events",
		"core_incidents", "core_incident_links", "rca_finding", "core_merge_feedback",
		"core_model_eval_cases", "core_notify_log", "core_model_suggestions", "core_quality_alert_state",
	}
	stmt := sql[truncAt : strings.Index(sql[truncAt:], ";")+truncAt]
	for _, tbl := range cleared {
		if !strings.Contains(stmt, tbl) {
			t.Errorf("TRUNCATE 清单缺少 %s", tbl)
		}
	}
	if strings.Contains(strings.ToUpper(stmt), "CASCADE") {
		t.Error("TRUNCATE 不使用 CASCADE（会连带清到清单外的表）")
	}
	untouched := []string{
		"core_audit", "core_alert_silences", "core_app_dependencies",
		"rca_playbook", "core_quality_alert_policy", "core_ticket_code_seq",
	}
	for _, tbl := range untouched {
		if strings.Contains(stmt, tbl) {
			t.Errorf("不动的表 %s 不应出现在 TRUNCATE 清单里", tbl)
		}
	}
	// 一键脚本必须按 备份→清理→可选 drop 的顺序执行，且非交互需显式 --yes
	wrapper := readRepoFile(t, "../../../deploy/sql/cleanup_alert_data.sh")
	for _, want := range []string{"--yes", "--with-drop", "--format=custom", "cleanup_alert_history.sql", "drop_fault_class.sql", "ON_ERROR_STOP=1"} {
		if !strings.Contains(wrapper, want) {
			t.Errorf("cleanup_alert_data.sh 缺少: %s", want)
		}
	}
	backupAt := strings.Index(wrapper, `"$PG_DUMP" --format=custom`)
	cleanupAt := strings.Index(wrapper, `-f "$SCRIPT_DIR/cleanup_alert_history.sql"`)
	dropAt := strings.Index(wrapper, `-f "$SCRIPT_DIR/drop_fault_class.sql"`)
	if backupAt < 0 || cleanupAt < 0 || dropAt < 0 || !(backupAt < cleanupAt && cleanupAt < dropAt) {
		t.Error("cleanup_alert_data.sh 步骤顺序必须是 备份 → cleanup_alert_history → drop_fault_class")
	}
	// drop 脚本必须先清数据后 drop 四表与旧列
	drop := readRepoFile(t, "../../../deploy/sql/drop_fault_class.sql")
	for _, want := range []string{
		"DROP TABLE IF EXISTS fault_edges", "DROP TABLE IF EXISTS fault_rule_map",
		"DROP TABLE IF EXISTS fault_branches", "DROP TABLE IF EXISTS fault_classes",
		"DROP COLUMN IF EXISTS fault_class", "DROP COLUMN IF EXISTS needs_eval",
	} {
		if !strings.Contains(drop, want) {
			t.Errorf("drop 脚本缺少: %s", want)
		}
	}
}
