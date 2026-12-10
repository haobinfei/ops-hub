-- 0046_merge_feedback.sql —— 人工反馈：并错了 / 不该抑制（PRD 02 · E7 / US-702）
--                        + 拆分留痕与「别再并回去」（US-105 后半）
--
-- 为什么要有这张表：告警收敛到现在全是"机器自己判断"，没人能说"这单并错了"。
-- 结果是 —— 合并准确率、误抑制率**永远查不出来**，调参只能凭感觉。
-- 这是降噪闭环里唯一缺的一环：先有人能标，才有率可言。
--
-- 三个 kind 分成两类，刻意**不合成一个"问题"字段**：
--
--   判断类（进分子，用于算率）：
--     merge_wrong          并错了 —— 某张单其实不是这次故障。US-702「合并准确率」的分子。
--     should_not_silence   不该抑制 —— 某条静默把真告警压住了。US-702「误抑制率」的分子。
--
--   指令类（不进分子）：
--     split_off            别再并回去 —— 拆分动作产生。这是人给引擎的**指令**，
--                          不是对引擎的判断，所以不能算进准确率（否则拆分一次
--                          就等于自证"机器错了"，把人工操作算成评估结果）。
--
-- 撤销用 revoked_at 软删而不是 DELETE：**"标错又改回来"本身就是信号**
-- （说明判据不好用、或者页面误导），而且硬删会让历史准确率凭空变好。
--
-- 外键全部 ON DELETE SET NULL，**坚决不用 CASCADE**：
--   实例被回收 / 静默被清掉之后，"这单当时被标过并错了"必须留下。
--   否则一次清理就让准确率回升，度量就成了骗自己的工具 —— 这正好是
--   这组数字存在的意义的反面。

CREATE TABLE IF NOT EXISTS core_merge_feedback (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind        text NOT NULL
                CHECK (kind IN ('merge_wrong', 'should_not_silence', 'split_off')),

    -- 被误并的对象：工单（拆分的对象）与它当时所属的实例。
    -- should_not_silence 时都可以为空（误抑制是规则的问题，不是某张单的问题）。
    ticket_id   uuid REFERENCES core_tickets(id) ON DELETE SET NULL,
    incident_id uuid REFERENCES core_incidents(id) ON DELETE SET NULL,

    -- 被误抑制的对象：那条静默。rule_name / fingerprint 是标记当时的快照 ——
    -- 静默到期失效后仍要能复盘"当初压住的是哪条规则"。
    --
    -- split_off 也用 fingerprint：排斥判定发生在建单**之前**（Resolve 阶段），
    -- 那一刻还拿不到单 id，而 fingerprint 从告警里就有，所以按
    -- (fingerprint, incident_id) 记排斥。
    silence_id  uuid REFERENCES core_alert_silences(id) ON DELETE SET NULL,
    rule_name   text NOT NULL DEFAULT '',
    fingerprint text NOT NULL DEFAULT '',

    -- 理由：不能是一堆没有理由的标记，否则复盘时无从下手。
    reason      text NOT NULL DEFAULT '',

    -- source 区分「人工点的」与「拆分自动记的」：
    -- 拆分自动记的那条不算"人工判断"，统计时可以分开看。
    source      text NOT NULL DEFAULT 'manual'
                CHECK (source IN ('manual', 'split')),
    reported_by text NOT NULL DEFAULT '',

    revoked_at  timestamptz,
    revoked_by  text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- 同一张单同一种标记只能有一条未撤销的：重复点"并错了"不该把分子翻倍。
-- 带上 fingerprint 是为了让 split_off 例外 —— 一张单可能有多条告警
-- （多个 fingerprint），拆一次要写多条排斥；而 merge_wrong 的
-- fingerprint 恒为 ''，(kind, ticket_id, '') 仍然唯一。
--
-- ticket_id 可空（误抑制标记没有单），用部分索引把 NULL 排除在外。
CREATE UNIQUE INDEX IF NOT EXISTS core_merge_feedback_ticket_uniq
    ON core_merge_feedback (kind, ticket_id, fingerprint)
    WHERE revoked_at IS NULL AND ticket_id IS NOT NULL;

-- 同一条静默上的"不该抑制"标记去重：同一条静默连点几次不能把
-- 误抑制率抬上去。
CREATE UNIQUE INDEX IF NOT EXISTS core_merge_feedback_silence_uniq
    ON core_merge_feedback (kind, silence_id)
    WHERE revoked_at IS NULL AND silence_id IS NOT NULL;

-- 统计走这个索引：按 kind 求分子（窗口内、未撤销）。
CREATE INDEX IF NOT EXISTS core_merge_feedback_kind_idx
    ON core_merge_feedback (kind, created_at DESC)
    WHERE revoked_at IS NULL;

-- 引擎每来一条告警都要查一次排斥（热路径），单独给它一个最窄的索引：
-- 只覆盖 split_off、未撤销，键就是 fingerprint。
CREATE INDEX IF NOT EXISTS core_merge_feedback_split_idx
    ON core_merge_feedback (fingerprint, incident_id)
    WHERE kind = 'split_off' AND revoked_at IS NULL;

-- 页面按实例/工单查标记（工单详情显示"这单被标过并错了"）。
CREATE INDEX IF NOT EXISTS core_merge_feedback_incident_idx
    ON core_merge_feedback (incident_id) WHERE incident_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS core_merge_feedback_ticket_idx
    ON core_merge_feedback (ticket_id) WHERE ticket_id IS NOT NULL;

COMMENT ON TABLE core_merge_feedback IS
    '人工反馈：并错了 / 不该抑制 / 别再并回去（US-702、US-105）。合并准确率与误抑制率的唯一数据来源';
COMMENT ON COLUMN core_merge_feedback.source IS
    'manual=人工点的，split=拆分操作自动记的；统计人工判断时只看 manual';
COMMENT ON COLUMN core_merge_feedback.fingerprint IS
    '告警指纹快照。split_off 用它做排斥匹配（判定发生在建单之前，那时还没单 id）';
