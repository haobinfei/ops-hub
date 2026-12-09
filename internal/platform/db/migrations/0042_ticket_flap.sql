-- 0042_ticket_flap.sql —— 工单抖动标记（PRD 02 · E2 / US-203、US-204）
--
-- 为什么需要落库：抖动冷却的判据是「单刚被解决，同一告警又在响」。
-- 这个判定发生在 Ingest 里（此刻人不在场），
--   flap_count  冷却期内被压下的复发次数
--   flapping    是否已判定为抖动（1 小时内复发 ≥3 次）
-- 前端要显示「抖动中 · 已压下 N 次」，值班才知道"这条一直在抖，
-- 该去调阈值或加 for"，而不是以为系统漏了告警。只压制不标记等于把噪音藏起来。
--
-- 两列都给默认值，历史单无需回填。

ALTER TABLE core_tickets
    ADD COLUMN IF NOT EXISTS flap_count int NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS flapping   boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN core_tickets.flap_count IS
    '抖动冷却期内被压下的复发次数（不重开单，只累加）';
COMMENT ON COLUMN core_tickets.flapping IS
    '1 小时内复发 ≥3 次：该调阈值或给规则加 for，是抖动治理的出口';
