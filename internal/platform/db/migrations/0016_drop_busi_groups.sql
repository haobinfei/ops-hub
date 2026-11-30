-- 消掉「业务组」这个冗余中间层。
--
-- 之前有三套并行概念：catalog 的 busi-group、core_busi_groups（业务组）、
-- groups（团队），靠人肉对齐。业务组的「身份」（serving/platform）和团队
-- name 完全重复，是纯冗余。
--
-- 收敛为：团队（groups）是唯一身份。业务组的资源作用域（namespace → 归属）
-- 直接落到团队上，用 groups.name（serving/platform）而不是 uuid —— 因为
-- 工单、告警、规则、权限绑定里存的都是这个 name 字符串，值不变，零数据迁移。

-- 1) core_busi_group_ns：busi_group_id 从「业务组 id」改为「团队 name」
--    先加新列，回填，删旧列（值本来就是 name，直接拷）
ALTER TABLE core_busi_group_ns ADD COLUMN IF NOT EXISTS team_name text;
UPDATE core_busi_group_ns SET team_name = busi_group_id WHERE team_name IS NULL;
ALTER TABLE core_busi_group_ns ALTER COLUMN team_name SET NOT NULL;
-- 删掉旧列的外键和 not-null，再删列（主键是 namespace，不受影响）
ALTER TABLE core_busi_group_ns DROP CONSTRAINT IF EXISTS core_busi_group_ns_busi_group_id_fkey;
ALTER TABLE core_busi_group_ns DROP CONSTRAINT IF EXISTS core_busi_group_ns_busi_group_id_not_null;
ALTER TABLE core_busi_group_ns DROP COLUMN IF EXISTS busi_group_id;

CREATE INDEX IF NOT EXISTS idx_bgns_team ON core_busi_group_ns (team_name);

-- 2) core_tickets.busi_group_id 的外键删掉（值已是团队 name，不再需要引用中间表）
ALTER TABLE core_tickets DROP CONSTRAINT IF EXISTS core_tickets_busi_group_id_fkey;

-- 3) core_busi_groups 表删除（团队 groups 已取代它）
DROP TABLE IF EXISTS core_busi_groups CASCADE;
