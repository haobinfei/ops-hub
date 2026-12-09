-- 0037_alert_policy.sql —— 升级策略（页面可配）
--
-- 为什么进库而不是写配置：升级时长直接影响"研发什么时候被叫"，运维要根据
-- 实际响应时间自己调，改一次不该走发版。所以做成表 + 页面。
--
-- 一个严重级别一行：
--   after_seconds  多久没"确认"就升级（0 = 不升级，只进群）
--   channels       升级时用哪些渠道（im / phone）
--
-- 判据是「未确认」（core_tickets.acknowledged_at 为空），不是「未解决」：
-- 解决一次故障通常几十分钟，用未解决会变成人人都在升级。

CREATE TABLE IF NOT EXISTS core_escalation_policy (
    severity     text PRIMARY KEY,
    after_seconds int NOT NULL DEFAULT 900,
    channels     text[] NOT NULL DEFAULT ARRAY['im']::text[],
    note         text NOT NULL DEFAULT '',
    updated_at   timestamptz NOT NULL DEFAULT now(),
    updated_by   text NOT NULL DEFAULT ''
);

-- 与 PRD 05 §六.1 的建议值一致：S1 5 分钟、S2 15 分钟、S3 不升级。
-- ON CONFLICT DO NOTHING：已有配置不覆盖（部署脚本可能重复执行）。
INSERT INTO core_escalation_policy (severity, after_seconds, channels, note) VALUES
    ('S1', 300,  ARRAY['im','phone']::text[], '入口 5xx、核心库不可用：研发同步进场'),
    ('S2', 900,  ARRAY['im']::text[],         '单服务降级：15 分钟没人确认再叫研发'),
    ('S3', 0,    ARRAY['im']::text[],         '不升级，只进运维群')
ON CONFLICT (severity) DO NOTHING;
