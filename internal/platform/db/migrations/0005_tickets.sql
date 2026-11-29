-- 工单：从 portal 迁入，id 沿用原来的 UUID（外部链接、深链不会断）。
--
-- 与 portal 的差异（刻意统一过）：
-- 1. busi_group_id 外键指向 core_busi_groups(id)，不再是一段裸字符串
-- 2. 人不再存 authd 的 uuid（两套用户 id 空间不同），改存 email + 名字，
--    需要关联时按 email 匹配 —— 迁库时对不上的账号也不会丢信息
-- 3. 保留 code（INC-YYYYMMDD-NNN）作为展示编号

CREATE TABLE IF NOT EXISTS core_tickets (
    id              uuid PRIMARY KEY,
    code            text UNIQUE NOT NULL,
    title           text NOT NULL,
    description     text NOT NULL DEFAULT '',
    status          text NOT NULL DEFAULT 'open'
                    CHECK (status IN ('open', 'in_progress', 'resolved', 'closed')),
    severity        text NOT NULL DEFAULT 'S3',
    source          text NOT NULL DEFAULT 'manual',
    busi_group_id   text NOT NULL REFERENCES core_busi_groups(id),
    creator_email   text NOT NULL DEFAULT '',
    creator_name    text NOT NULL DEFAULT '',
    assignee_email  text NOT NULL DEFAULT '',
    assignee_name   text NOT NULL DEFAULT '',
    root_cause      text NOT NULL DEFAULT '',
    resolution      text NOT NULL DEFAULT '',
    review          text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    acknowledged_at timestamptz,
    resolved_at     timestamptz,
    closed_at       timestamptz,
    imported_from   text NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_core_tickets_group ON core_tickets (busi_group_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_core_tickets_status ON core_tickets (status, created_at DESC);
