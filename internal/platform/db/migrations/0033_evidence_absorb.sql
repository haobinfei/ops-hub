-- 0033_evidence_absorb.sql —— 证据孤儿单的归宿
--
-- evidence 告警没有宿主时先建一张孤儿单（source=alert_evidence），
-- 等宿主出现后再并进去。merged_into 记录并到了哪张单：
--   - 审计：孤儿单为什么关的，能直接跳到宿主；
--   - 幂等：后台吸收只处理 merged_into IS NULL 的单，不会重复并。
ALTER TABLE core_tickets
    ADD COLUMN IF NOT EXISTS merged_into uuid REFERENCES core_tickets(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS merged_at   timestamptz;

-- 吸收任务只扫「还没并的孤儿单」，部分索引避免全表扫。
CREATE INDEX IF NOT EXISTS core_tickets_orphan_idx
    ON core_tickets (created_at)
    WHERE source = 'alert_evidence' AND merged_into IS NULL;
