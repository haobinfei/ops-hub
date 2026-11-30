-- 团队建模：一套团队实体，成员多对多，负责人是成员的一种角色。
--
-- 之前「团队」散落两处、语义混乱：
--   groups / group_members（authd 侧，OIDC groups 来源，多对多，但空着）
--   core_busi_groups.owner（core 侧，单字符串存人名，表达不了多负责人/一人多团队）
--
-- 收敛成一套：
--   groups           团队实体（真相源，接飞书/LDAP 时 source/external_id 已就位）
--   group_members    成员 ↔ 团队（多对多，role 区分 owner/member）
--   core_busi_groups 业务组 = 团队 + 资源作用域，通过 team_id 引用 groups
--   core_busi_groups.owner 废弃（人名不该在这里）

-- 1) 成员加角色：owner 是负责人的成员，member 是普通成员
ALTER TABLE group_members ADD COLUMN IF NOT EXISTS role text NOT NULL DEFAULT 'member'
    CHECK (role IN ('owner', 'member'));

-- 2) core_busi_groups 用 team_id 引用团队，废弃 owner 字段
ALTER TABLE core_busi_groups ADD COLUMN IF NOT EXISTS team_id uuid REFERENCES groups(id);
ALTER TABLE core_busi_groups DROP COLUMN IF EXISTS owner;
