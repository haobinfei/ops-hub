-- 0066_drop_rule_runbook.sql —— 规则不再携带 runbook 字段（ADR 0005）
--
-- 排查手册只有 rca_playbook 一份（按告警规则名正则匹配 + depends_on 组件补齐）；
-- 规则中心里的 per-rule runbook 列从未接入运行期消费者，删除以免两处手册漂移。
ALTER TABLE alert_rules DROP COLUMN IF EXISTS runbook;
