-- 基础设施域（IaC）：Terraform 工作区、运行记录、云账号、资源快照。
--
-- 与作业域的区别，先说清楚免得混淆：
--   作业域 = 「一批机器上各跑一个动作」，一目标一条 task，靠 agent 出站长轮询；
--   基础设施域 = 「一个目录跑一次 terraform」，单实例、长耗时、有 state，靠集群内
--   独立 runner 抢任务（core_iac_runs 就是它的队列）。
--
-- 为什么不复用 core_job_runs：作业的 run 语义是 fan-out + 逐目标状态，这里没有
-- 「目标」概念，但多了 plan 产物、state serial、漂移基线。硬塞进一张表会让两边
-- 的查询都得带上一堆「这一列对我没意义」，后面谁也不敢删。
--
-- 与 Git 的关系：本迁移**不存 HCL**。代码在 GitLab，平台只存元数据与结果。
-- 唯一与代码相关的是 commit_sha —— 必须落库，否则三个月后无法解释「当时跑的是哪份」。

-- 云账号：一个云 + 一个账号 + 一种联邦方式。
-- 不存 AccessKey：cred_mode=oidc 时只有角色 ARN；static 是 IDC 过渡态，只存
-- Secret 的引用名（secret_ref），值在 K8s Secret 里。
CREATE TABLE IF NOT EXISTS core_iac_cloud_accounts (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    provider       text NOT NULL,                    -- aliyun | tencent | aws
    name           text NOT NULL UNIQUE,             -- aliyun-prod
    account_id     text NOT NULL DEFAULT '',         -- 云侧账号 ID（账单/对账用）
    default_region text NOT NULL DEFAULT '',
    cred_mode      text NOT NULL DEFAULT 'oidc',     -- oidc | static
    role_arn       text NOT NULL DEFAULT '',
    secret_ref     text NOT NULL DEFAULT '',         -- 仅 static：K8s Secret 名
    -- 单账号并发上限：不是性能参数，是防把云 API 打到限流（限流后所有 plan 一起失败）
    max_parallel   int  NOT NULL DEFAULT 2,
    created_by     text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);

-- 工作区 = 一个 Git 目录 × 一个云账号 × 一个环境。
-- name 同时决定 backend_key（state 路径），所以 name 一旦创建就不允许改：
-- 改名等于换 state 文件，下一次 plan 会把所有资源当新资源重建。
CREATE TABLE IF NOT EXISTS core_iac_workspaces (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name             text NOT NULL UNIQUE,
    repo_url         text NOT NULL,
    path             text NOT NULL DEFAULT '',
    default_ref      text NOT NULL DEFAULT 'main',
    account_id       uuid NOT NULL REFERENCES core_iac_cloud_accounts(id),
    env              text NOT NULL DEFAULT 'dev',    -- prod | staging | dev
    tf_version       text NOT NULL DEFAULT '1.10',   -- 白名单内，禁止任意版本
    backend_key      text NOT NULL,                  -- <provider>/<env>/<name>
    vars             jsonb NOT NULL DEFAULT '{}',    -- 非敏感变量
    secret_refs      jsonb NOT NULL DEFAULT '{}',    -- 变量名 -> 环境变量名，不存值
    auto_plan        text NOT NULL DEFAULT '',       -- cron；空=不定时（阶段 2 才调度）
    allow_destroy    bool NOT NULL DEFAULT false,
    owner_team       text NOT NULL DEFAULT '',
    enabled          bool NOT NULL DEFAULT true,
    -- 漂移基线：最后一次 apply 成功的 commit。漂移检测跑这个 sha，不跑 HEAD，
    -- 否则「已合并未部署」会被算成漂移（详见 docs/terraform.md §12.1）。
    last_applied_sha text NOT NULL DEFAULT '',
    drift_state      text NOT NULL DEFAULT 'unknown',-- clean | drifted | unknown | pending_change
    drift_checked_at timestamptz,
    created_by       text NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_iac_ws_team ON core_iac_workspaces (owner_team);

-- 一次运行 = 一条 run，也是 tfrun 的任务队列。
-- apply 必须引用一条 planned 的 plan run（plan_run_id）；不引用就等「重新 plan
-- 再 apply」，那正是要防的「批的和跑的不是一份」。
CREATE TABLE IF NOT EXISTS core_iac_runs (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id   uuid NOT NULL REFERENCES core_iac_workspaces(id) ON DELETE CASCADE,
    kind           text NOT NULL,                    -- plan | apply | destroy | import | drift
    trigger        text NOT NULL DEFAULT 'manual',   -- manual | mr | schedule | drift | retry
    ref            text NOT NULL DEFAULT '',
    commit_sha     text NOT NULL DEFAULT '',         -- 实际跑的提交
    plan_run_id    uuid REFERENCES core_iac_runs(id),
    state_serial   bigint,                           -- plan 时的 serial，apply 前比对
    add_count      int NOT NULL DEFAULT 0,
    change_count   int NOT NULL DEFAULT 0,
    destroy_count  int NOT NULL DEFAULT 0,
    summary        jsonb NOT NULL DEFAULT '{}',      -- 逐资源变更摘要（已脱敏，不含明文值）
    state          text NOT NULL DEFAULT 'queued',
    -- queued | running | planned | applying | succeeded | failed | canceled | stale
    exit_code      int,
    error          text NOT NULL DEFAULT '',
    log_key        text NOT NULL DEFAULT '',         -- 对象存储 key，日志不进 PG
    plan_key       text NOT NULL DEFAULT '',         -- plan 文件 key（加密，24h）
    cancel_requested bool NOT NULL DEFAULT false,
    reason         text NOT NULL DEFAULT '',
    requested_by   text NOT NULL DEFAULT '',
    requested_id   uuid,
    created_at     timestamptz NOT NULL DEFAULT now(),
    started_at     timestamptz,
    finished_at    timestamptz
);
CREATE INDEX IF NOT EXISTS idx_iac_runs_ws ON core_iac_runs (workspace_id, created_at DESC);
-- 抢任务的扫描面：只扫 queued。部分索引是必要的 —— 跑久了历史 run 会占绝大多数。
CREATE INDEX IF NOT EXISTS idx_iac_runs_ready ON core_iac_runs (created_at) WHERE state = 'queued';

-- 资源快照：apply 成功后从 state 抽取。只存白名单字段，不存整个资源对象 ——
-- state 原文里有密码和私钥，整份入库等于前面所有 state 保护白做。
CREATE TABLE IF NOT EXISTS core_iac_resources (
    workspace_id uuid NOT NULL REFERENCES core_iac_workspaces(id) ON DELETE CASCADE,
    run_id       uuid NOT NULL,
    provider     text NOT NULL DEFAULT '',
    rtype        text NOT NULL,                      -- alicloud_instance / aws_vpc
    rname        text NOT NULL,
    rid          text NOT NULL DEFAULT '',           -- 云侧 ID / arn
    region       text NOT NULL DEFAULT '',
    attrs        jsonb NOT NULL DEFAULT '{}',
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, rtype, rname)
);

-- 漂移明细：列表页要按 workspace 聚合「未处置项」，不该每次解析历史 run 的 plan JSON。
-- ignored 必须带 ignored_until：永久忽略等于关掉监控（docs/terraform.md §12.4）。
CREATE TABLE IF NOT EXISTS core_iac_drift_items (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id  uuid NOT NULL REFERENCES core_iac_workspaces(id) ON DELETE CASCADE,
    run_id        uuid NOT NULL,
    address       text NOT NULL,
    actions       text NOT NULL DEFAULT '',
    attr_path     text NOT NULL DEFAULT '',
    summary       text NOT NULL DEFAULT '',
    state         text NOT NULL DEFAULT 'open',      -- open | accepted | ignored | resolved
    ignored_until timestamptz,
    first_seen    timestamptz NOT NULL DEFAULT now(),
    last_seen     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, address, attr_path)
);
CREATE INDEX IF NOT EXISTS idx_iac_drift_open
    ON core_iac_drift_items (workspace_id) WHERE state = 'open';
