-- 云端资源清单：Terraform 看不见的那一半。
--
-- 和 core_iac_resources（state 快照）分开存：两者来源不同、更新节奏不同，
-- 混在一张表里会分不清"这条是 state 里的"还是"云上扫到的"——
-- 而"未纳管"的定义恰恰就是「云上有、state 里没有」。
CREATE TABLE IF NOT EXISTS core_iac_inventory (
    account_id uuid NOT NULL REFERENCES core_iac_cloud_accounts(id) ON DELETE CASCADE,
    provider   text NOT NULL,
    rtype      text NOT NULL,                    -- vpc / vswitch / security_group / ecs
    rid        text NOT NULL,                    -- 云侧 ID
    rname      text NOT NULL DEFAULT '',
    region     text NOT NULL DEFAULT '',
    status     text NOT NULL DEFAULT '',
    vpc_id     text NOT NULL DEFAULT '',
    vswitch_id text NOT NULL DEFAULT '',
    attrs      jsonb NOT NULL DEFAULT '{}',
    synced_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, provider, rtype, rid)
);
CREATE INDEX IF NOT EXISTS idx_iac_inventory_account ON core_iac_inventory (account_id, rtype);

-- 每个账号同步哪些类型。空数组 = 用默认范围（网络 + 计算）。
-- 存 key 而不是布尔列：加类型时不用改表。
ALTER TABLE core_iac_cloud_accounts
    ADD COLUMN IF NOT EXISTS inventory_types jsonb NOT NULL DEFAULT '[]'::jsonb;
