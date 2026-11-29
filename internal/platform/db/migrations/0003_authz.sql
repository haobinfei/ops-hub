-- 能力模型的三层：业务组（资源归属）、角色绑定（谁在什么范围拥有什么角色）。
-- 能力清单不落库 —— 它是代码常量，见 internal/core/authz/caps.go。

-- 审批单要带资源归属：判定「他能不能批这张单」需要知道目标在哪个 namespace
ALTER TABLE core_approvals ADD COLUMN IF NOT EXISTS namespace text NOT NULL DEFAULT '';

-- 业务组：资源的归属单位。id 用可读名（pg-ha），因为它会出现在 scope 里、日志里。
CREATE TABLE IF NOT EXISTS core_busi_groups (
    id          text PRIMARY KEY,
    name        text NOT NULL,
    owner       text NOT NULL DEFAULT '',
    description text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- namespace → 业务组。这是 CMDB 落地前的归属来源，刻意做成一张能整体替换的表。
CREATE TABLE IF NOT EXISTS core_busi_group_ns (
    namespace     text PRIMARY KEY,
    busi_group_id text NOT NULL REFERENCES core_busi_groups(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_bgns_group ON core_busi_group_ns (busi_group_id);

-- 角色绑定：(主体, 角色, 范围)。scope_type=global 时 scope_id 为空。
CREATE TABLE IF NOT EXISTS core_role_bindings (
    id            bigserial PRIMARY KEY,
    subject_type  text NOT NULL CHECK (subject_type IN ('user', 'group')),
    subject_id    text NOT NULL,
    role          text NOT NULL,
    scope_type    text NOT NULL CHECK (scope_type IN ('global', 'busi_group')),
    scope_id      text NOT NULL DEFAULT '',
    granted_by    text NOT NULL DEFAULT '',
    granted_at    timestamptz NOT NULL DEFAULT now(),
    UNIQUE (subject_type, subject_id, role, scope_type, scope_id)
);
CREATE INDEX IF NOT EXISTS idx_rb_subject ON core_role_bindings (subject_type, subject_id);
