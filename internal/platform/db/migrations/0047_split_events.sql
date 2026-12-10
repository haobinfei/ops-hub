-- 0047_split_events.sql —— 拆分动作进工单时间线（PRD 02 · E1 / US-105 后半）
--
-- 拆分是一次**状态变更**（这张单的 incident_id 从 A 变成空），必须留在
-- 时间线上：否则第二天来看，谁也说不清"这张单为什么不在那个实例里了"，
-- 而"合并决策可审计"恰恰是 US-105 的全部要求。
--
-- kind 是 CHECK 约束，加值必须改约束 —— 不能靠"前端不认识会 fallback"，
-- 那样约束就形同虚设（0030 加 rca* 时是同一套做法）。
--
-- 两个新 kind 分开而不是共用一个 "split"：
--   split          —— 人把单从实例里拆出来（有 incident_id 变化）
--   merge_wrong    —— 人标记"这单并错了"（不改归属，只是判定）
-- 合成一个的话，统计"拆了几次"与"标了几次并错"就分不开，
-- 而这两个数在调参时是完全不同的两件事（一个是处置动作，一个是评价）。

ALTER TABLE core_ticket_events DROP CONSTRAINT IF EXISTS core_ticket_events_kind_check;
ALTER TABLE core_ticket_events ADD CONSTRAINT core_ticket_events_kind_check
  CHECK (kind IN ('create', 'claim', 'assign', 'transfer', 'acknowledge',
                  'resolve', 'close', 'reopen', 'comment',
                  'rca', 'rca_failed', 'rca_accepted',
                  'split', 'merge_wrong'));

-- 拆分时实例侧的留痕：被拆走之后，实例的 alert_count 要减回去
-- （它是「这个实例累计吸了多少条告警」的计数，拆走不算它吸过）。
-- 但**不能没有下限**：计数是累加的，历史数据可能对不上，
-- 减成负数的话页面显示"-1"，比不减更让人困惑。
ALTER TABLE core_incidents
    ADD COLUMN IF NOT EXISTS split_count int NOT NULL DEFAULT 0;

COMMENT ON COLUMN core_incidents.split_count IS
    '被拆走的单数（US-105）。与 anchor_up_count 同样单独计数：merge_decision 会被覆盖';
