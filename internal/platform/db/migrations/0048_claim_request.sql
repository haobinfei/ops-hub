-- 0048_claim_request.sql —— 订阅者「申请接手」进工单时间线（PRD 02 · E3 / US-302）
--
-- 为什么需要一个新的 kind 而不是复用 claim：
--
--   US-302 明确「订阅者只能评论 / 关注 / 申请接手，**不能改状态**」。
--   而现有的 claim（认领）**本身就是状态转换**：open → in_progress，
--   并且写 acknowledged_at —— 后者正是升级判据的输入（未确认才会升级）。
--
--   如果复用它，研发点一下"申请接手"就会把这单变成处理中、同时停掉升级倒计时。
--   结果是：运维还没看，升级已经不可能发生了。这不是"接手"，是"悄悄接管"。
--
-- 所以拆成两个动作：
--   claim          —— 运维认领：状态 → in_progress，ack 落地，升级停（有权限的人做）
--   claim_request  —— 订阅者申请：**只记一条事件**，状态与 ack 都不动，
--                     等运维看到后自行认领（或指派给申请人）
--
-- kind 是 CHECK 约束，加值必须改约束 —— 不能靠"前端不认识会 fallback"，
-- 那样约束就形同虚设（0030 加 rca*、0047 加 split 时是同一套做法）。

ALTER TABLE core_ticket_events DROP CONSTRAINT IF EXISTS core_ticket_events_kind_check;
ALTER TABLE core_ticket_events ADD CONSTRAINT core_ticket_events_kind_check
  CHECK (kind IN ('create', 'claim', 'assign', 'transfer', 'acknowledge',
                  'resolve', 'close', 'reopen', 'comment',
                  'rca', 'rca_failed', 'rca_accepted',
                  'split', 'merge_wrong',
                  'claim_request'));

-- 「谁申请过接手」要能查出来（运维在详情页看到"研发 A 申请接手"才知道该转给他）。
-- 只索引未结束的单：已关闭的单不会再有人申请，查它没意义。
CREATE INDEX IF NOT EXISTS core_ticket_events_claimreq_idx
    ON core_ticket_events (ticket_id)
    WHERE kind = 'claim_request';
