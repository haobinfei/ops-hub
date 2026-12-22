-- drop_fault_class.sql —— 清完历史数据后 drop 废弃表与列（ADR 0003 §10）
--
-- ⚠️ 执行顺序不可反：必须先执行 deploy/sql/cleanup_alert_history.sql
-- 清空历史告警/工单/实例，再执行本脚本。否则删表时的外键级联
-- （ON DELETE SET NULL）会误伤 core_merge_feedback 等本应保留的表。
--
-- 执行：psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f deploy/sql/drop_fault_class.sql
BEGIN;

DROP TABLE IF EXISTS fault_edges;
DROP TABLE IF EXISTS fault_rule_map;
DROP TABLE IF EXISTS fault_branches;
DROP TABLE IF EXISTS fault_classes;

ALTER TABLE core_tickets
    DROP COLUMN IF EXISTS fault_class,
    DROP COLUMN IF EXISTS fault_runbook,
    DROP COLUMN IF EXISTS needs_eval,
    DROP COLUMN IF EXISTS needs_eval_at;

ALTER TABLE core_ticket_alerts
    DROP COLUMN IF EXISTS fault_class;

ALTER TABLE core_incidents
    DROP COLUMN IF EXISTS fault_class;

COMMIT;
