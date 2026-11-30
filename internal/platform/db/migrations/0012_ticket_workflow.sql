-- 工单流程对齐 portal：指派 → 确认 → （处理）→ 解决（根因+方案）→ 关闭（复盘）。
--
-- 之前只有 claim / resolve(resolution) / close，缺「指派给别人」和「根因分析」，
-- 实际用起来只能自己认领，也说不清问题到底为什么发生。

ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS assigned_at timestamptz;
ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS reopen_count int NOT NULL DEFAULT 0;

-- 事件类型补 assign / acknowledge / transfer
ALTER TABLE core_ticket_events DROP CONSTRAINT IF EXISTS core_ticket_events_kind_check;
ALTER TABLE core_ticket_events ADD CONSTRAINT core_ticket_events_kind_check
  CHECK (kind IN ('create', 'claim', 'assign', 'transfer', 'acknowledge',
                  'resolve', 'close', 'reopen', 'comment'));
