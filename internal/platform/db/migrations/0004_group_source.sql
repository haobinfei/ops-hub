-- 组的来源。现在只有手工（source='manual'），将来接飞书时是 source='feishu'。
-- 加这两列不是为现在的功能服务，是为了让"外部来源的组只读"这条规则
-- 从第一天就有地方落 —— 否则同步接进来之后，手工改过的成员会被下一次同步打回去。
ALTER TABLE groups ADD COLUMN IF NOT EXISTS source text NOT NULL DEFAULT 'manual'
    CHECK (source IN ('manual', 'feishu', 'ldap'));
ALTER TABLE groups ADD COLUMN IF NOT EXISTS external_id text;
CREATE UNIQUE INDEX IF NOT EXISTS uk_groups_external
    ON groups (source, external_id) WHERE external_id IS NOT NULL;
