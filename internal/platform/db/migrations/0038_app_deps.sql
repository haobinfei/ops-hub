-- 0038_app_deps.sql —— 应用依赖的外部资源（PRD 05 §#2 依赖证据门）
--
-- 问题：系统原本不知道"这个服务用了这个 DB"。合并只能靠人工在故障树上画因果边，
-- 而画错了会让无关故障被并成一张（两个不相干业务同时报警 → 误并）。
--
-- 来源优先级（source 字段）：
--   pg_stat_activity  最强：pg_stat_activity.application_name 是此刻真实在连的客户端
--   exporter_label    中：DB 侧静态标签 served_app（配置漂移就错）
--   manual            最弱：人工登记，仅作兜底
--
-- last_seen 是关键：只有"近 10 分钟内真实连过"的 app 才算有效依赖。
-- 标签写错、应用下线、遗留连接都能被这条挡住 —— 这是证据门的核心。

CREATE TABLE IF NOT EXISTS core_app_dependencies (
    app_id    text NOT NULL,          -- 业务应用（platform.io/app-id）
    dep_kind  text NOT NULL,          -- postgresql | redis | mq
    dep_id    text NOT NULL,          -- 中间件实例名（pod 名 / 实例 id）
    source    text NOT NULL DEFAULT 'manual',
    conns     double precision NOT NULL DEFAULT 0,  -- 最近一次观测到的连接数
    last_seen timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (app_id, dep_kind, dep_id)
);

-- "这个 DB 被谁用"是合并时的主要查询方向
CREATE INDEX IF NOT EXISTS core_app_deps_by_dep
    ON core_app_dependencies (dep_kind, dep_id, last_seen DESC);
CREATE INDEX IF NOT EXISTS core_app_deps_by_app
    ON core_app_dependencies (app_id, last_seen DESC);

-- incident 之间的关系（父子）。目前只需要一层 affected，禁止成图：
--   一个共享 DB 故障 = 1 个父实例（根因）+ N 个子实例（各业务症状）
-- 子实例保留自己的锚点与订阅者，父实例只记"影响了谁"，不抢走通知。
CREATE TABLE IF NOT EXISTS core_incident_links (
    parent_id uuid NOT NULL REFERENCES core_incidents(id) ON DELETE CASCADE,
    child_id  uuid NOT NULL REFERENCES core_incidents(id) ON DELETE CASCADE,
    role      text NOT NULL DEFAULT 'affected',
    evidence  jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (parent_id, child_id)
);

CREATE INDEX IF NOT EXISTS core_incident_links_child ON core_incident_links (child_id);
