-- core 模块的表。core 与 authd 共用一个库，但表归属清晰：
-- core_* 归 cored 写，authd 不碰；users/sessions 归 authd，cored 只读。

CREATE TABLE IF NOT EXISTS core_approvals (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    domain       text NOT NULL,
    title        text NOT NULL,
    requester    text NOT NULL,
    requester_id uuid,
    reason       text NOT NULL DEFAULT '',
    risk         text NOT NULL DEFAULT 'low' CHECK (risk IN ('low', 'mid', 'high')),
    impact       text NOT NULL DEFAULT '',
    params       jsonb NOT NULL DEFAULT '[]'::jsonb,
    cap          text NOT NULL,
    sla_minutes  int  NOT NULL DEFAULT 60,
    status       text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    decided_at   timestamptz,
    decided_by   text,
    comment      text NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_core_approvals_pending ON core_approvals (created_at) WHERE status = 'pending';

-- 审计：只追加，不修改。谁在什么时候对哪个对象做了什么。
CREATE TABLE IF NOT EXISTS core_audit (
    id        bigserial PRIMARY KEY,
    at        timestamptz NOT NULL DEFAULT now(),
    actor     text NOT NULL,
    actor_id  uuid,
    action    text NOT NULL,
    object    text NOT NULL,
    object_id text NOT NULL DEFAULT '',
    detail    jsonb NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX IF NOT EXISTS idx_core_audit_at ON core_audit (at DESC);
