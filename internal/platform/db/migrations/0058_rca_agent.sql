-- 0058_rca_agent.sql —— 多 Agent 根因分析引擎的落库列
--
-- 解决什么：RCA 的底层执行引擎从单体 Holmes 换成独立的 Python 多 Agent 服务
-- （rca-agent：白泽分诊 → 烛阴/谛听/后土并行取证 → 獬豸裁决 → 神农开方 →
-- 司命验收）。切换本身只改配置（RCA_ENGINE），但有两件事实必须能逐条留痕，
-- 否则复盘时「这条结论谁给的、有没有开过方」只能靠翻日志猜：

--   engine      本次调查用的哪个引擎。必须逐条记录而不是只存全局配置：
--               同一张单可能先跑了 Holmes、后来切到 multi_agent，甚至同一天
--               灰度期间两条引擎并行——只有记录本身能回答「这句话是谁说的」。
--
--   remediation 神农产出的自愈提案（JSONB）。它不是结论的一部分，而是★独立
--               的一等公民：值班人要按它审批、ops-hub 要按 actions[].executor
--               路由到宿主 agent 或 tfrun 执行，执行完还要回传验收。
--
--               为什么用 JSONB 而不是拆成列：提案是**嵌套**结构（actions 数组
--               里每步都有 executor/action/target/params/precheck/rollback），
--               拆列等于把「提案」这个整体打碎成十几个可空列，读的时候还得
--               自己拼回去；而它的读写都是整存整取（神农写、页面/闸门读），
--               没有按单字段查询的需求。将来真要按动作名检索，再加表达式索引。
--
-- 空值语义（页面必须能区分，不能都显示成「没有」）：
--   remediation IS NULL  = 没开过方（Holmes 引擎 / 裁决为非真实故障 / 未开启自愈）
--   remediation = {...}   = 神农给出了提案，eligible 字段进一步区分
--                           「可自愈」与「评估过但判定不可自愈」

ALTER TABLE rca_finding
    ADD COLUMN IF NOT EXISTS engine text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS remediation jsonb;

COMMENT ON COLUMN rca_finding.engine IS
    '本次调查的执行引擎：holmes | multi_agent。空 = 迁移前的老数据（当时只有 Holmes）。';

COMMENT ON COLUMN rca_finding.remediation IS
    '神农产出的自愈提案快照（含 risk_level / requires_approval / actions[]）。'
    'NULL = 没开过方（Holmes 引擎 / 非真实故障 / 未开启自愈）；非 NULL 时看 eligible 判是否可自愈。';

-- 页面按单展示「这条单上有没有待审批的自愈提案」时用。
-- 部分索引：绝大多数行 remediation 为 NULL，全表索引纯属浪费。
CREATE INDEX IF NOT EXISTS rca_remediation_idx ON rca_finding (ticket_id)
    WHERE remediation IS NOT NULL;
