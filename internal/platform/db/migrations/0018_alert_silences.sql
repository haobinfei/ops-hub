-- 告警静默：命中就「不建单」，但事件照记（证据不丢）。
--
-- 值班场景：发布期间 5xx 会连响十几分钟、已知问题每天重复报、维护窗口要压住。
-- 没有静默，值班就被噪音淹没，前面做的「按团队过滤」也白费一半。
--
-- 匹配是「多维度 AND」：每个维度空着就不限制。至少要有 rule_pattern 或 team，
-- 否则等于静默一切（太危险，建单接口里挡）。

CREATE TABLE IF NOT EXISTS core_alert_silences (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- 匹配条件
    rule_pattern text NOT NULL DEFAULT '',  -- glob，如 "serving*" / "* 5xx *"
    team         text NOT NULL DEFAULT '',  -- 团队名（serving/platform）
    label_key    text NOT NULL DEFAULT '',  -- 标签匹配，如 "app_id"
    label_value  text NOT NULL DEFAULT '',
    -- 时间窗口
    starts_at    timestamptz NOT NULL DEFAULT now(),
    ends_at      timestamptz NOT NULL,
    -- 元信息
    reason       text NOT NULL DEFAULT '',
    created_by   text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now()
);

-- 查「当前生效」的静默走这个索引
CREATE INDEX IF NOT EXISTS idx_silence_window ON core_alert_silences (starts_at, ends_at);
