-- 0063_alert_rules_center.sql —— 规则中心：DB 为唯一真相源（ADR 0003）
--
-- 七张新表：
--   alert_rules / alert_rule_edges                 生效版物化表（只读）
--   alert_rule_drafts / alert_rule_draft_edges     共享草稿工作区（按规则一份）
--   alert_rule_locks                               规则级检出锁（编辑会话租约）
--   alert_rule_releases                            不可变全量快照（版本历史）
--   alert_rule_state                               单行 active_version 指针
--
-- 发布在一个事务里完成「写 release + 物化生效表 + 切指针」；回滚是前向的
-- （取目标 payload 生成新版本，active_version 只增不回拨）。
--
-- 旧的 fault_* 表与 fault_class / needs_eval* 列**不在迁移里 drop**：
-- 历史清零是独立运维脚本，必须先清数据再删表/列（ADR 0003 §10），
-- 迁移由进程启动自动执行，不能承担这个顺序。

CREATE TABLE IF NOT EXISTS alert_rules (
    id              text PRIMARY KEY,
    name            text NOT NULL DEFAULT '',
    expr            text NOT NULL,
    for_seconds     int NOT NULL DEFAULT 0 CHECK (for_seconds >= 0),
    recover_seconds int NOT NULL DEFAULT 300 CHECK (recover_seconds > 0),
    severity        text NOT NULL CHECK (severity IN ('S1', 'S2', 'S3')),
    team_name       text NOT NULL,
    cluster         text NOT NULL DEFAULT '',
    datasource      text NOT NULL DEFAULT 'vm' CHECK (datasource IN ('vm', 'loki')),
    labels          jsonb NOT NULL DEFAULT '{}'::jsonb,
    annotations     jsonb NOT NULL DEFAULT '{}'::jsonb,
    enabled         boolean NOT NULL DEFAULT true,
    notify          text NOT NULL CHECK (notify IN ('ticket', 'evidence')),
    scope           text CHECK (scope IS NULL OR scope IN ('entity', 'object')),
    signal          text CHECK (signal IS NULL OR signal IN ('threshold', 'point', 'availability')),
    runbook         text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS alert_rule_edges (
    from_rule text NOT NULL REFERENCES alert_rules(id) ON DELETE CASCADE,
    to_rule   text NOT NULL REFERENCES alert_rules(id) ON DELETE CASCADE,
    kind      text NOT NULL CHECK (kind IN ('causes', 'suppresses', 'implies', 'explains', 'masks')),
    scope     text NOT NULL CHECK (scope IN ('global', 'same_cluster', 'same_node', 'same_service', 'depends_on')),
    "equal"   text NOT NULL DEFAULT '',
    note      text NOT NULL DEFAULT '',
    PRIMARY KEY (from_rule, to_rule, kind),
    CHECK (from_rule <> to_rule)
);

CREATE INDEX IF NOT EXISTS alert_rule_edges_to_idx ON alert_rule_edges (to_rule, kind);

CREATE TABLE IF NOT EXISTS alert_rule_drafts (
    rule_id      text PRIMARY KEY,
    base_version int NOT NULL DEFAULT 0,
    rev          int NOT NULL DEFAULT 1,
    updated_by   text NOT NULL DEFAULT '',
    updated_at   timestamptz NOT NULL DEFAULT now(),
    deleted      boolean NOT NULL DEFAULT false,
    payload      jsonb NOT NULL DEFAULT '{}'::jsonb
);

CREATE TABLE IF NOT EXISTS alert_rule_draft_edges (
    rule_id   text NOT NULL,
    from_rule text NOT NULL,
    to_rule   text NOT NULL,
    kind      text NOT NULL CHECK (kind IN ('causes', 'suppresses', 'implies', 'explains', 'masks')),
    scope     text NOT NULL CHECK (scope IN ('global', 'same_cluster', 'same_node', 'same_service', 'depends_on')),
    "equal"   text NOT NULL DEFAULT '',
    note      text NOT NULL DEFAULT '',
    PRIMARY KEY (rule_id, from_rule, to_rule, kind),
    CHECK (from_rule <> to_rule)
);

CREATE TABLE IF NOT EXISTS alert_rule_locks (
    rule_id      text PRIMARY KEY,
    owner        text NOT NULL,
    holder_email text NOT NULL,
    holder_name  text NOT NULL DEFAULT '',
    acquired_at  timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL
);

CREATE TABLE IF NOT EXISTS alert_rule_releases (
    version      int PRIMARY KEY,
    payload      jsonb NOT NULL,
    published_at timestamptz NOT NULL DEFAULT now(),
    published_by text NOT NULL DEFAULT '',
    note         text NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS alert_rule_state (
    id             smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    active_version int NOT NULL DEFAULT 0,
    updated_at     timestamptz NOT NULL DEFAULT now()
);

INSERT INTO alert_rule_state (id, active_version) VALUES (1, 0)
ON CONFLICT (id) DO NOTHING;

-- 实例锚点从「故障类别」改为「锚点规则 id」。旧列 fault_class 等运维窗口
-- 执行 deploy/sql/drop_fault_class.sql 时再 drop；新代码不再读写旧列。
ALTER TABLE core_incidents
    ADD COLUMN IF NOT EXISTS anchor_rule_id text NOT NULL DEFAULT '';
