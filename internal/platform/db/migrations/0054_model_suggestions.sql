-- 0054_model_suggestions.sql —— 模型建议（PRD 02 · E8 / US-801~809）
--
-- 一张表装全部八类建议（playbook 初稿 / 规则映射 / 分支条件 / 多候选消歧 /
-- verdict 处置 / 误报识别 / 边挖掘 / 跨单合并）。**刻意不按建议类型分表**：
-- 它们共享同一段生命周期（影子入库 → 人看 → 采纳/驳回），而采纳纪律是
-- 一条全局规则（见 internal/model 的 AdoptionFor 白名单）。分成八张表会让
-- 纪律要在八个地方各写一遍 —— 那正是本项目反复踩的"一份判据两处实现"。
--
-- 为什么必须落库、不能只写日志：
--   ① PRD 定的采纳方式默认是**影子模式** —— 建议只入库 + 页面展示，不改行为。
--      跑 4 周统计"建议与人工实际处置的一致率"。没有这张表就统计不出来，
--      而"模型好不好"只能靠感觉。
--   ② 任何自动落地都要留 `source=model` + 冻结输入快照，可回滚。
--      inputs 列存的是"生成这条建议时看到的东西"，模型换了、数据变了之后
--      仍能复盘"它当时为什么这么建议"。

CREATE TABLE IF NOT EXISTS core_model_suggestions (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind        text NOT NULL CHECK (kind IN (
                    'playbook_draft',      -- US-801 playbook 初稿
                    'rule_mapping',        -- US-802 规则 → 类别映射
                    'branch_condition',    -- US-803 分支条件（AND 门 / metric）
                    'disambiguation',      -- US-804 多候选消歧
                    'verdict_action',      -- US-805 verdict 转处置建议
                    'false_positive',      -- US-806 误报识别
                    'edge_mining',         -- US-807 因果边 / 抑制边挖掘
                    'cross_incident_merge' -- US-809 跨单合并建议
                )),

    -- target 是这条建议要改的东西的标识（类别 id / 规则 pattern / 工单 id /
    -- 实例 id / 边 "from>to"）。类型由 kind 决定，所以是 text 而不是各建外键：
    -- 八种 kind 对应八种不同的目标表，用外键得八列且大多数为 NULL。
    -- 它同时是**同目标去重**的依据（见 dedup 唯一索引）。
    target      text NOT NULL DEFAULT '',

    -- payload 是建议的机器可读内容（落库后要被"一键采纳"直接消费）。
    -- 形态由 kind 决定：rule_mapping 是 {pattern, class, notify}，
    -- verdict_action 是 {action, params}，edge_mining 是 {from, to, kind}。
    payload     jsonb NOT NULL DEFAULT '{}'::jsonb,

    -- rationale 是给人看的理由（页面上的"依据"一栏）。
    -- 没有它，采纳按钮就是个盲盒 —— 而 PRD 反复强调"建议要能被验证"。
    rationale   text NOT NULL DEFAULT '',

    -- confidence 0~1，NULL = 模型没给。**不设默认 0.5**：
    -- "没给"与"给了 0.5"是两件事，默认值会把前者伪装成后者，
    -- 而一致率统计里二者必须区分（与 core_quality_alert 的"无样本 ≠ 0%"同一口径）。
    confidence  real,

    -- status 生命周期：pending（等着看）→ accepted / rejected。
    -- 没有 expired：建议不会过期，但**同目标的旧 pending 会被新建议取代**
    -- （见下面 dedup 唯一索引），否则同一个类别会堆十条越来越旧的手稿。
    status      text NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending', 'accepted', 'rejected')),

    -- 采纳后落到哪儿 —— 让"这条建议最后改动了什么"可追溯。
    -- 采纳 ≠ 生效：一键采纳只是把 payload 写进目标表，这里记下改的是哪一行。
    applied_ref text NOT NULL DEFAULT '',

    -- inputs 是**冻结输入快照**（PRD §三.4「任何自动落地都要留 source=model +
    -- 冻结输入快照，可回滚」）。存的是生成时的输入摘要（规则清单、历史共现
    -- 统计、告警集合等），模型迭代后仍能复盘。
    inputs      jsonb NOT NULL DEFAULT '{}'::jsonb,

    decided_by  text NOT NULL DEFAULT '',
    decided_at  timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- 同 (kind, target) 只允许一条 pending：重新生成建议时先取代旧的 pending。
-- 部分唯一索引（WHERE status='pending'）而不是全表唯一：已采纳/已驳回的
-- 历史必须留档 —— 一致率就是拿它们算的，删掉等于把度量一起删了。
CREATE UNIQUE INDEX IF NOT EXISTS core_model_suggestions_pending_uniq
    ON core_model_suggestions (kind, target) WHERE status = 'pending';

CREATE INDEX IF NOT EXISTS core_model_suggestions_status_idx
    ON core_model_suggestions (status, created_at DESC);

COMMENT ON TABLE core_model_suggestions IS
    '模型建议（US-801~809）。默认影子模式：只入库 + 展示，不改行为（PRD §六.5）。'
    '同 (kind,target) 只留一条 pending，历史采纳/驳回留档用于算一致率';
COMMENT ON COLUMN core_model_suggestions.payload IS
    '机器可读的建议内容，形态由 kind 决定；一键采纳直接消费它';
COMMENT ON COLUMN core_model_suggestions.confidence IS
    '0~1，NULL = 模型没给（不设默认值：没给与给了 0.5 必须可区分）';
COMMENT ON COLUMN core_model_suggestions.inputs IS
    '冻结输入快照：生成这条建议时看到的输入摘要，用于事后复盘与回滚';
