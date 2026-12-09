-- 0043_incident_anchor_up.sql —— 锚点升级计数（PRD 02 · E7 / US-703）
--
-- 为什么要单独一列：锚点升级的痕迹现在只在 core_incidents.merge_decision 里，
-- 而那个字段**每次并入都被覆盖**（store.touch 的 UPDATE ... merge_decision = $2）。
-- 所以事后只能看到"最后一次并入时有没有升级"，升级次数无从统计 ——
-- 而"锚点升级次数"正是 US-703 健康度要看的一项（升级太频繁说明分诊不准）。
--
-- 用累加计数而不是事件表：目前只有"数据难解释"才需要逐次留痕，
-- 计数足够回答"最近这波故障里锚点被抬了几次"。

ALTER TABLE core_incidents
    ADD COLUMN IF NOT EXISTS anchor_up_count int NOT NULL DEFAULT 0;

COMMENT ON COLUMN core_incidents.anchor_up_count IS
    '锚点被上移的次数累加（US-703）。merge_decision 会被覆盖，所以单独计数';
