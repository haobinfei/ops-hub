-- 0041_escalated_at.sql —— 故障实例的升级标记（PRD 02 · E3 / US-304）
--
-- 为什么需要它：升级扫描每 30 秒一轮。没有这个标记的话，一个未确认的实例
-- 会在每一轮都被判定"该升级"，于是每 30 秒叫一次研发 —— 比不升级还糟。
--
-- 只升一次，升过就落这个时间。如果想"升级后继续催"，应该另做催办逻辑
-- （按更长的间隔重复提醒），而不是把这个标记清掉重来。
ALTER TABLE core_incidents
    ADD COLUMN IF NOT EXISTS escalated_at timestamptz;

-- 扫描条件就是 status='open' AND escalated_at IS NULL
CREATE INDEX IF NOT EXISTS core_incidents_pending_escalation
    ON core_incidents (opened_at)
    WHERE status = 'open' AND escalated_at IS NULL;

COMMENT ON COLUMN core_incidents.escalated_at IS
    '已升级给研发的时间；非空 = 不再自动升级（避免每 30 秒重复叫人）';
