-- 0052_merge_back.sql —— 重新并回（PRD 02 · E1 / US-105 后半的反向入口）
--
-- 0047 给拆分开了事件 kind，但只开了**单向门**：拆出去的单再也并不回来。
-- 后果不是"少一个功能"，而是**拆分没人敢用** —— 一个"点了就没法回头"的
-- 按钮，人会在点之前先犹豫，而 US-105 要的恰恰是"人能随手纠正引擎"。
-- 所以补一个反向 kind：merge_back。
--
-- 为什么与 split 分开而不是复用 split：
--   split         —— 人把单从实例里拆出来（incident_id : A → NULL）
--   merge_back    —— 人把拆出去的单再并回去（incident_id : NULL → A/新实例）
-- 两者是**方向相反的状态变更**。合成一个的话，"拆了几次"与"并回几次"
-- 在时间线与统计里就分不开，而这两个数在调参时是相反的两件事：
--   拆得多 = 引擎并得太宽；并回得多 = 拆得太随意（判据不好用）。
-- 这正是合表后无法回答、也不该用别的方式猜的问题。
--
-- 注意 merge_back 是**真正会写进 core_ticket_events** 的 kind
-- （feedback_api.go 的并回事务里 INSERT），所以前端 KIND_META 必须有它 ——
-- web_contract_test.go 的 TestWebTicketKindMetaCoversTimelineKinds 会钉住这点。

-- 注意：kind 列表必须**照抄上一版迁移**（当前是 0048）再追加新值。
-- 不能从更早的版本（如 0047）抄 —— 0048 加进列表的 'claim_request' 会被
-- 悄悄丢掉，而那会让"订阅者申请接手"写事件直接失败（写库报约束冲突），
-- 却没有任何编译期/运行期提示。契约测试
-- TestTicketEventKindConstraintIsMonotonic 会钉住这条（本次就是这么发现的）。
ALTER TABLE core_ticket_events DROP CONSTRAINT IF EXISTS core_ticket_events_kind_check;
ALTER TABLE core_ticket_events ADD CONSTRAINT core_ticket_events_kind_check
  CHECK (kind IN ('create', 'claim', 'assign', 'transfer', 'acknowledge',
                  'resolve', 'close', 'reopen', 'comment',
                  'rca', 'rca_failed', 'rca_accepted',
                  'split', 'merge_wrong',
                  'claim_request',
                  'merge_back'));

-- 被并回的单数（与 split_count 对称，但**语义不同**）。
--
-- split_count 是"这个实例被拆走过多少张单"的累计事件计数（同
-- anchor_up_count / reopen_count 的口径）：拆了又并回，两者都各 +1。
-- 刻意**不做净量**：并回时若把 split_count 也减回去，实例上就再也看不出
-- "它曾被人工拆过又被并回" —— 而"拆了又并回"本身就是判据不好用的信号
-- （人先判它不属于本次故障，后来又改口），正是复盘时要看的东西。
-- 这也是它单独计数而不是复用 alert_count 的原因：alert_count 是净量
-- （拆分 -1、并回 +1），问"这个实例现在吸了多少条告警"看它；
-- 问"它历史上被拆过几次"看 split_count。
ALTER TABLE core_incidents
    ADD COLUMN IF NOT EXISTS merge_back_count int NOT NULL DEFAULT 0;

COMMENT ON COLUMN core_incidents.split_count IS
    '这个实例被拆走过的单数（US-105）。累计事件计数，并回不回落 —— 与 anchor_up_count 同口径';
COMMENT ON COLUMN core_incidents.merge_back_count IS
    '被并回的单数（US-105 反向入口）。与 split_count 同样累计、不回退；两者一起看能识别"拆了又并回"';
