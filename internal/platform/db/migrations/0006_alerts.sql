-- 告警驱动工单：把 alertengine 的事件落成 core 的工单。
--
-- 与 portal 的差异：portal 用「业务组 advisory lock + ticket.Ingest」并单；
-- 这里用 fingerprint 唯一索引 + 冲突更新，语义一样但不需要显式锁。

ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS alert_fingerprint text;
ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS alert_labels jsonb NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS alert_value double precision;
ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS rule_name text NOT NULL DEFAULT '';

-- 同一个 fingerprint 只允许有一张未关闭的工单
CREATE UNIQUE INDEX IF NOT EXISTS uk_core_tickets_open_fp
    ON core_tickets (alert_fingerprint)
    WHERE alert_fingerprint IS NOT NULL AND status <> 'closed';

-- 原始事件流：一张工单可能对应多次触发，复盘时要看得到
CREATE TABLE IF NOT EXISTS core_alert_events (
    id            bigserial PRIMARY KEY,
    fingerprint   text NOT NULL,
    rule_name     text NOT NULL DEFAULT '',
    busi_group_id text NOT NULL DEFAULT '',
    status        text NOT NULL CHECK (status IN ('firing', 'resolved')),
    value         double precision,
    target        text NOT NULL DEFAULT '',
    labels        jsonb NOT NULL DEFAULT '{}'::jsonb,
    at            timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_core_alert_events_fp ON core_alert_events (fingerprint, at DESC);

-- 工单编号：INC-YYYYMMDD-NNN。用序列而不是「当天 max+1」，
-- 后者在并发下会撞号，要加锁才安全。
CREATE SEQUENCE IF NOT EXISTS core_ticket_code_seq START 1;
