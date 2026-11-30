-- 工单关联告警：一张单挂多条告警。
--
-- 现在建单是 1:1（一个 fingerprint 一张单），但值班需要看到「这个应用现在
-- 还有哪几条在响」——散在各张单里等于没有。
--
-- role / fault_class 是给故障树预留的：
--   role=root      触发这张单的那条
--   role=evidence  只能解释"为什么响"、不该单独建单的（如「内存逼近 limit」）
-- 故障树接入后由求值器写这两列，现在 role 恒为 root。
CREATE TABLE IF NOT EXISTS core_ticket_alerts (
    ticket_id   uuid NOT NULL REFERENCES core_tickets(id) ON DELETE CASCADE,
    fingerprint text NOT NULL,
    rule_id     text NOT NULL DEFAULT '',
    rule_name   text NOT NULL DEFAULT '',
    app_id      text NOT NULL DEFAULT '',
    app_service text NOT NULL DEFAULT '',
    status      text NOT NULL DEFAULT 'firing',   -- firing / resolved
    value       double precision NOT NULL DEFAULT 0,
    role        text NOT NULL DEFAULT 'root',
    fault_class text NOT NULL DEFAULT '',
    first_seen  timestamptz NOT NULL DEFAULT now(),
    last_seen   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (ticket_id, fingerprint)
);

CREATE INDEX IF NOT EXISTS idx_ticket_alerts_fp ON core_ticket_alerts (fingerprint);
CREATE INDEX IF NOT EXISTS idx_ticket_alerts_app ON core_ticket_alerts (app_id, status);

-- 历史单：把已知的那条 fingerprint 补进关联表
INSERT INTO core_ticket_alerts (ticket_id, fingerprint, rule_id, rule_name, app_id, app_service, status, value, first_seen, last_seen)
SELECT t.id, t.alert_fingerprint, coalesce(t.rule_id,''), coalesce(t.rule_name,''),
       coalesce(t.app_id,''), coalesce(t.app_service,''),
       CASE WHEN t.status IN ('resolved','closed') THEN 'resolved' ELSE 'firing' END,
       coalesce(t.alert_value, 0), t.created_at, t.updated_at
FROM core_tickets t
WHERE t.alert_fingerprint IS NOT NULL AND t.alert_fingerprint <> ''
ON CONFLICT DO NOTHING;
