-- 0040_notify_log.sql —— 通知去重记录（PRD 02 · E3）
--
-- 为什么必须落库：内存版去重重启就忘，而通知循环会重启（发版、OOM、漂移），
-- 重启后同一故障又发一遍 —— 值班会收到重复告警。去重是"不重复打扰"的唯一保证。
--
-- dedup_key = (根因 incident, 接收者, 渠道, 事件类型)。
-- 故意不含"受影响应用集合"：影响面变化走 update 事件单独去重，
-- 否则一次故障会随着每个新症状重复叫人。

CREATE TABLE IF NOT EXISTS core_notify_log (
    dedup_key  text PRIMARY KEY,
    sent_at    timestamptz NOT NULL DEFAULT now()
);

-- 清理用：超过 30 天的记录没有任何去重价值（实例早关了）
CREATE INDEX IF NOT EXISTS core_notify_log_sent_at ON core_notify_log (sent_at);
