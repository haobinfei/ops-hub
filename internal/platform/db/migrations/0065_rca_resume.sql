-- 0065_rca_resume.sql —— 调查断点续跑：租约列 / 运行期配置表 / checkpoint schema
--
-- 三层改动：
-- 1. rca_finding 加租约三列（runner_id / heartbeat_at / attempt）：
--    rcad 领取调查时写 runner_id + heartbeat_at，每 10s 续心跳；心跳超时的
--    running 调查被判定为孤儿，重置 pending 由下一个 rcad 实例重领（attempt+1）。
--    同一 finding id 重领 → rca-agent 的 LangGraph thread_id 不变 → 从最近完成
--    的节点续跑。attempt 达到上限后落 failed，避免崩溃循环烧模型额度。
-- 2. rca_runtime_config 单行表：运行期可调参数（孤儿阈值 / 重试上限 / 续跑窗口 /
--    checkpoint TTL）。rcad 与 rca-agent 都直接读这张表（DB 为唯一真相源），
--    页面通过 cored 的 /api/v1/config/rca 修改。默认值与 rca 包里的常量一致。
-- 3. rca_agent schema：rca-agent 的 LangGraph checkpoint 表放独立 schema，
--    不污染 public 与 ops-hub 的 schema_migrations（其表由 rca-agent setup 创建）。

ALTER TABLE rca_finding
    ADD COLUMN IF NOT EXISTS runner_id text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS heartbeat_at timestamptz,
    ADD COLUMN IF NOT EXISTS attempt int NOT NULL DEFAULT 0;

COMMENT ON COLUMN rca_finding.runner_id IS
    '当前持有这条 running 调查的 rcad 实例 id（租约）。空 = 未持有/已回收。';
COMMENT ON COLUMN rca_finding.heartbeat_at IS
    '持有者最后一次心跳时间；心跳超过 orphan_after_seconds 视为孤儿可回收。';
COMMENT ON COLUMN rca_finding.attempt IS
    '本次调查已被领取的次数（领取时 +1）。达到 max_attempts 后中断不再重排，直接 failed。';

CREATE TABLE IF NOT EXISTS rca_runtime_config (
    id                     smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    orphan_after_seconds   int NOT NULL DEFAULT 120 CHECK (orphan_after_seconds BETWEEN 30 AND 3600),
    max_attempts           int NOT NULL DEFAULT 3 CHECK (max_attempts BETWEEN 1 AND 10),
    resume_window_minutes  int NOT NULL DEFAULT 30 CHECK (resume_window_minutes BETWEEN 1 AND 1440),
    checkpoint_ttl_hours   int NOT NULL DEFAULT 24 CHECK (checkpoint_ttl_hours BETWEEN 1 AND 720),
    updated_by             text NOT NULL DEFAULT '',
    updated_at             timestamptz NOT NULL DEFAULT now()
);

INSERT INTO rca_runtime_config (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

COMMENT ON TABLE rca_runtime_config IS
    '根因调查断点续跑的运行期配置（单行，页面「配置管理 → 根因调查」可改）。'
    'rcad 与 rca-agent 直接读表；不通过环境变量、不推送同步。';

-- rca-agent 的 LangGraph checkpoint 独立 schema（不给 ops-hub 角色额外权限问题：
-- 同一 DATABASE_DSN 连接，rca-agent 启动时 saver.setup() 在该 schema 内建表）。
CREATE SCHEMA IF NOT EXISTS rca_agent;
