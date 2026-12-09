-- 0045_rca_rerun.sql —— RCA 重跑策略（PRD 02 §2.6 / E4，实施计划 #10）
--
-- 解决什么：现在只有「从来没有过调查记录」的新单会自动跑（enqueueNew 里那句
-- NOT EXISTS）。合并、锚点升级之后证据明显变多了，结论却停在第一次的快照上
-- （rca_finding.alert_snapshot 冻结在调查开始那一刻）—— 这是评审里点名的
-- 「合并/吸收后结论不更新」（03-故障树逻辑评审 §5）。
--
-- 本迁移只加三个列 + 一个索引，策略逻辑在 rca/rerun.go（纯函数）与
-- rca 的 worker 里。为什么策略不写进 SQL：6 个场景 + 去抖 + 预算上限
-- 是一棵判断树，用 SQL 表达既难读又难测；纯函数能在测试里把每个场景的
-- 边界钉死（尤其是「已采纳但锚点升级」这种最危险的组合）。

ALTER TABLE rca_finding
    -- stale：调查**已经跑起来**之后证据又变了。不打断在跑的模型调用
    -- （打断会浪费已经花掉的预算，还可能拿到半截结论），标一下，
    -- 跑完立刻补一次。没这一列的话只能二选一：要么打断，要么永远不补。
    ADD COLUMN IF NOT EXISTS stale boolean NOT NULL DEFAULT false,
    -- stale 是给 pending/running 用的；这是「为什么补这一次」，
    -- 页面上要显示出来 —— 否则用户看到又跑了一遍，不知道是被什么触发的。
    ADD COLUMN IF NOT EXISTS rerun_reason text NOT NULL DEFAULT '',
    -- 指向上一次调查，用于「上次 N 条 / 这次 M 条」的 alert_snapshot 对比
    -- （US-406）。不靠 ticket_id + started_at 排序去猜，那是脆弱关联。
    ADD COLUMN IF NOT EXISTS rerun_of uuid REFERENCES rca_finding(id) ON DELETE SET NULL,
    -- 已采纳结论 + 锚点升级 = 结论可能已经过时，但绝不能静默覆盖。
    -- 标出来让人来看（US-404）。它和 stale 的区别：stale 是「系统要补跑」，
    -- 这是「请人复核已有的结论」，动作方是人不是机器。
    ADD COLUMN IF NOT EXISTS needs_review boolean NOT NULL DEFAULT false,
    -- anchor_up_seen：本行调查开始时，所属 incident 的 anchor_up_count 是多少。
    -- 判定「锚点升级过没有」必须与**这次调查看到的**比，不能与全局比 ——
    -- 只看全局的话，锚点升级过一次之后所有老调查都会被判成「变了」，无限重跑。
    -- 没有 incident（历史单 / 平局无归属）时为 0，与 core_incidents 的默认值一致。
    ADD COLUMN IF NOT EXISTS anchor_up_seen int NOT NULL DEFAULT 0;

-- 「该补跑的有哪些」是 worker 每轮要查的：待执行 + 还没准备过。
-- 用部分索引，只索引真正会被扫到的那一小撮行。
CREATE INDEX IF NOT EXISTS rca_stale_idx ON rca_finding (stale) WHERE stale;
CREATE INDEX IF NOT EXISTS rca_review_idx ON rca_finding (needs_review) WHERE needs_review;

COMMENT ON COLUMN rca_finding.stale IS
    '调查开始后证据又变了：跑完立即补一次（不打断在跑的调用）。补偿幂等，见 rca/rerun.go';
COMMENT ON COLUMN rca_finding.rerun_reason IS
    '这次重跑是被什么触发的（merge / anchor_up …），页面展示用';
COMMENT ON COLUMN rca_finding.rerun_of IS
    '上一次调查的 id，用于 alert_snapshot 的「上次 N 条 / 这次 M 条」对比';
COMMENT ON COLUMN rca_finding.needs_review IS
    '已采纳的结论遇上锚点升级：结论可能过时，等人工复核。绝不自动覆盖';
COMMENT ON COLUMN rca_finding.anchor_up_seen IS
    '本次调查开始时 incident 的 anchor_up_count，用于判定「锚点升级过没有」';
