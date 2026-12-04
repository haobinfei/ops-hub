-- 按地址修复漂移：记录这次 apply 只作用于哪些资源。
--
-- 空数组 = 不是修复，是全量（plan/apply/destroy 都走原有语义）。
-- 存地址而不是存「漂移条目 id」：地址能直接喂给 terraform -target，
-- 也便于事后对账，不依赖漂移表是否被清理过。
ALTER TABLE core_iac_runs
    ADD COLUMN IF NOT EXISTS targets jsonb NOT NULL DEFAULT '[]'::jsonb;
