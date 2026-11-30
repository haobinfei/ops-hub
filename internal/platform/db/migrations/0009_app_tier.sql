-- tier（P0/P1/P2）只在 deployment 的 label 上有，pod 侧没有。
-- alertd 的 AppEnricher 会用 service 反查补上，这里落成列便于按级别排序/过滤。
ALTER TABLE core_alert_events ADD COLUMN IF NOT EXISTS app_tier text NOT NULL DEFAULT '';
ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS app_tier text NOT NULL DEFAULT '';
