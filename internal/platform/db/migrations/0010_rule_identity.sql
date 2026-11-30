-- 告警事件/工单要同时记住规则的 ID 和名字。
--
-- 之前只存了一个 rule_name，但写进去的是 ev.Rule.ID（12 位十六进制），
-- 页面上看到的是 "5f6a95f59e15"，值班人根本不知道是哪条规则。
--
-- 新口径：rule_name 存人看的名字，rule_id 存标识。
ALTER TABLE core_alert_events ADD COLUMN IF NOT EXISTS rule_id text NOT NULL DEFAULT '';
ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS rule_id text NOT NULL DEFAULT '';

-- 历史数据：rule_name 里其实是 ID，挪到 rule_id，名字留空（页面上会退回显示 ID）
UPDATE core_alert_events
SET rule_id = rule_name, rule_name = ''
WHERE rule_id = '' AND rule_name ~ '^[0-9a-f]{12}$';

UPDATE core_tickets
SET rule_id = rule_name, rule_name = ''
WHERE rule_id = '' AND rule_name ~ '^[0-9a-f]{12}$';
