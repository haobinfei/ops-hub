-- 工单的活动流：建单、认领、解决、关闭、评论。
-- 详情页的时间线和评论都从这里读，不再靠拼多个时间字段。

CREATE TABLE IF NOT EXISTS core_ticket_events (
    id          bigserial PRIMARY KEY,
    ticket_id   uuid NOT NULL REFERENCES core_tickets(id) ON DELETE CASCADE,
    kind        text NOT NULL CHECK (kind IN ('create', 'claim', 'resolve', 'close', 'reopen', 'comment')),
    actor_email text NOT NULL DEFAULT '',
    actor_name  text NOT NULL DEFAULT '',
    body        text NOT NULL DEFAULT '',
    from_status text NOT NULL DEFAULT '',
    to_status   text NOT NULL DEFAULT '',
    at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_core_ticket_events ON core_ticket_events (ticket_id, at);
