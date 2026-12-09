-- 0036_incidents.sql —— 故障实例（incident）模型，方案 B · M1
--
-- 为什么要有这张表：现在所有合并都挂在工单上（"找宿主单"），一次故障
-- 只要有 page 级告警就各自建单，孤儿单还得靠 merged_into 事后吸收。
-- incident 是「一次故障」这个对象本身：告警并到它，工单挂在它下面。
--
-- 关键字段：
--   merge_key     合并键。集群内是 <level>:<value>|<class>，集群外共享资源是 dep:<kind>:<id>。
--                 只对未关闭的 incident 唯一 —— 同一个键同时只能有一个活着的故障。
--   dims          锚点维度（jsonb）。回退到哪一级也记在这里，事后能复盘"凭什么并的"。
--   anchor_level  cluster / node / service / namespace / dep，锚点只上移不回落。
--   merge_decision 最近一次合并决策：候选数、依据的边、为什么选它。合并错了好查。

CREATE TABLE IF NOT EXISTS core_incidents (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    fault_class    text NOT NULL DEFAULT '',
    anchor_level   text NOT NULL DEFAULT '',
    dims           jsonb NOT NULL DEFAULT '{}'::jsonb,
    merge_key      text NOT NULL DEFAULT '',
    scope          text NOT NULL DEFAULT '',      -- cluster:<name> / global
    status         text NOT NULL DEFAULT 'open'
                   CHECK (status IN ('open', 'resolved', 'closed')),
    alert_count    int NOT NULL DEFAULT 0,
    opened_at      timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    resolved_at    timestamptz,
    closed_at      timestamptz,
    merge_decision jsonb NOT NULL DEFAULT '{}'::jsonb
);

-- 同一个合并键只允许一个未关闭的 incident（并发下靠它去重，不靠应用层判断）
CREATE UNIQUE INDEX IF NOT EXISTS core_incidents_live_key
    ON core_incidents (merge_key) WHERE status <> 'closed';

CREATE INDEX IF NOT EXISTS core_incidents_status
    ON core_incidents (status, updated_at DESC);

-- 工单挂到 incident 上。可为空：历史单不回填，人工建单也不属于任何故障实例。
ALTER TABLE core_tickets
    ADD COLUMN IF NOT EXISTS incident_id uuid REFERENCES core_incidents(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS core_tickets_incident_idx
    ON core_tickets (incident_id) WHERE incident_id IS NOT NULL;

-- 降噪度量要按 incident 看「被合并」（一个 incident 带了几张工单）
COMMENT ON COLUMN core_tickets.incident_id IS '所属故障实例；方案 B M1 起使用，历史单为空';
