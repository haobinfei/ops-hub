-- 0055_model_eval.sql —— 离线评估集（PRD 02 · M7 / PRD 05 §六.6）
--
-- 用户 2026-12-11 拍板：**先回放后灰度**。
--
-- 数据都是现成的：core_tickets（结论）+ core_ticket_alerts（告警集合）+
-- rca_finding（当时的 verdict 与证据快照）。先把历史单子导成 case，
-- 人工标三个标签，作为起始集；灰度积累作持续补充、不替代起始集。
--
-- 三个标签是 PRD 原文定的：
--   real_incident / threshold / data_missing
-- 与 rca_finding.verdict 的取值**同名**，但不是同一个东西 ——
-- verdict 是模型说的，label 是人标的。二者同名会让统计脚本把它们混起来
-- （"verdict 分布"和"评估集分布"是两回事），所以这里加 source 列区分来源。
--
-- 为什么 label 可空：case 是**先导出、后标注**两件事。
-- 导出一批候选不需要人工，标注要。NOT NULL 会把"还没标的"挡在门外，
-- 逼着导出时硬填一个假标签 —— 那比空着危险得多（一致率会算进假标签）。

CREATE TABLE IF NOT EXISTS core_model_eval_cases (
    -- 一张单一个 case：评估集回答的是"这张单该不该建、该判什么"。
    ticket_id  uuid PRIMARY KEY REFERENCES core_tickets(id) ON DELETE CASCADE,

    -- label 为空 = 还没标注。一致率统计**必须排除空标签**，
    -- 否则"没标"会被当成"标了且模型猜错"。
    label      text CHECK (label IS NULL OR label IN (
                   'real_incident', 'threshold', 'data_missing')),

    -- source 区分起始回放集与灰度积累：两者的统计口径要能分开看
    -- （回放集是有标准答案的，灰度是上线后发生的、没有人工复核过）。
    source     text NOT NULL DEFAULT 'replay'
               CHECK (source IN ('replay', 'gray')),

    note       text NOT NULL DEFAULT '',
    labeled_by text NOT NULL DEFAULT '',
    labeled_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS core_model_eval_cases_label_idx
    ON core_model_eval_cases (source, label);

COMMENT ON TABLE core_model_eval_cases IS
    '离线评估集（US-801~809 的共同度量底座）。label 空 = 还没标注，一致率必须排除';
COMMENT ON COLUMN core_model_eval_cases.label IS
    '人工标注（real_incident/threshold/data_missing）。与 rca_finding.verdict 同名但不同源：'
    'verdict 是模型说的，label 是人标的，不可混用';
