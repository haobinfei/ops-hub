-- 审批接进作业域。
--
-- 作业模板已经有 approve.mode（none / single / dual），但审批表原来只能记「一个结果」。
-- 双人审批需要：
--   1. 知道这一单要几个人批（required_approvals）
--   2. 记下每一次批（core_approval_decisions），否则「谁批过」无从查起
--   3. 知道这单是关于哪个对象的（ref），否则批完不知道该启动什么
--
-- ref 做成 text 而不是 uuid：现在只有作业用（run id），以后发布单/资产可能用
-- 别的标识（版本号、主机名），别为了一个域把类型写死。

ALTER TABLE core_approvals
    ADD COLUMN IF NOT EXISTS required_approvals int  NOT NULL DEFAULT 1,
    ADD COLUMN IF NOT EXISTS ref                text NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS core_approval_decisions (
    id           bigserial PRIMARY KEY,
    approval_id  uuid NOT NULL REFERENCES core_approvals(id) ON DELETE CASCADE,
    decided_by   text NOT NULL,
    decided_by_id uuid,
    decision     text NOT NULL,                -- approve | reject
    comment      text NOT NULL DEFAULT '',
    at           timestamptz NOT NULL DEFAULT now()
);

-- 同一个人对同一单只能留一条决策。双人审批如果允许同一人批两次，等于单人。
CREATE UNIQUE INDEX IF NOT EXISTS uniq_approval_decisions_once
    ON core_approval_decisions (approval_id, decided_by);

CREATE INDEX IF NOT EXISTS idx_approval_decisions_approval
    ON core_approval_decisions (approval_id, at);
