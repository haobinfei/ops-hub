-- catalog 维度：告警事件与工单都带 app_id / app_service / app_owner。
--
-- 数据来源是样本标签（platform.io/app-id 经 KSM 变成 label_platform_io_app_id），
-- 存成列是为了能按应用聚合、加索引；完整的标签仍在 labels jsonb 里。
ALTER TABLE core_alert_events ADD COLUMN IF NOT EXISTS app_id text NOT NULL DEFAULT '';
ALTER TABLE core_alert_events ADD COLUMN IF NOT EXISTS app_service text NOT NULL DEFAULT '';
ALTER TABLE core_alert_events ADD COLUMN IF NOT EXISTS app_owner text NOT NULL DEFAULT '';

ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS app_id text NOT NULL DEFAULT '';
ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS app_service text NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_events_app ON core_alert_events (app_id, at DESC);
CREATE INDEX IF NOT EXISTS idx_tickets_app ON core_tickets (app_id, created_at DESC);
