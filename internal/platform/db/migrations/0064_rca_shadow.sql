-- 0064_rca_shadow.sql —— 多 Agent 引擎影子模式（只入库展示，不改任何行为）
--
-- 背景：把 RCA 引擎从 Holmes 切到多 Agent（rca-agent）之前，需要先用真实
-- 流量验证新引擎的结论质量。切 RCA_ENGINE 是整体生效的：Holmes 的结论会被
-- 替掉、神农的自愈提案会进待审批。影子模式让两条引擎对同一次调查并行工作：
--
--   rca_finding         正式结论（仍是 Holmes 写的；采纳/通知/自愈只看它）
--   rca_shadow_finding  影子结论（多 Agent 写的，独立一张表，只读对照）
--
-- 为什么单独一张表而不是给 rca_finding 加 shadow_* 列：
--   1. 影子结论永远不能被当成正式结论 —— 分表之后所有按 rca_finding 工作的
--      路径（采纳、自愈审批、终态通知、重跑/复核）天然看不到它；
--   2. 一次调查两条结论各自有 status/analysis/verdict/evidence/error/duration，
--      塞进同一行会变成七八个可空列，读的时候还得额外判断「是空还是没跑」。
-- 同一条 finding 每个引擎最多一条影子记录（UNIQUE），重复运行直接覆盖。

CREATE TABLE IF NOT EXISTS rca_shadow_finding (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    finding_id  uuid NOT NULL REFERENCES rca_finding(id) ON DELETE CASCADE,
    engine      text NOT NULL DEFAULT 'multi_agent',
    status      text NOT NULL DEFAULT 'running'
                CHECK (status IN ('running', 'done', 'failed')),
    model       text NOT NULL DEFAULT '',
    analysis    text NOT NULL DEFAULT '',
    verdict     text NOT NULL DEFAULT '',
    evidence    jsonb NOT NULL DEFAULT '[]'::jsonb,
    remediation jsonb,
    agent_trace jsonb,
    error       text NOT NULL DEFAULT '',
    duration_ms int NOT NULL DEFAULT 0,
    started_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (finding_id, engine)
);

-- 页面按 finding_id 一条条取影子结论（List / ListByIncident 挂载用）。
CREATE INDEX IF NOT EXISTS rca_shadow_finding_finding_idx ON rca_shadow_finding (finding_id);

COMMENT ON TABLE rca_shadow_finding IS
    '影子引擎（multi_agent）对同一次调查的并行结论。只用于与正式结论对照，不参与采纳/自愈/通知。';
