-- 作业下发通道（阶段 0）：agent 出站长轮询取任务，平台不主动连机器。
--
-- 与 0020 的关系：core_agents 从「只上报」升级为「可下发」，因此需要每机凭据。
-- 全局 AGENT_TOKEN 降级为「加入令牌」（enroll 用一次），日常请求改用
-- agent_id + secret 的 HMAC 签名 —— 否则拿到任意一台的 token 就能冒充全部机器、
-- 还能把别人的任务领走。
--
-- 本迁移**不建** core_job_templates：通道没打通之前不建业务表。模板表在阶段 1
-- 随作业库一起加，run 上先存 executor/spec 快照。

ALTER TABLE core_agents
    ADD COLUMN IF NOT EXISTS agent_id      text  NOT NULL DEFAULT '',
    -- HMAC 密钥（hex 32 字节）。等价于该机器的执行凭据 —— 拿到它就能冒充这台机器
    -- 领任务。这里必须存「可用来验签的形式」，所以不能只存哈希。
    -- 生产上应该用 KMS 信封加密；阶段 0 先明文，加 TODO。
    ADD COLUMN IF NOT EXISTS secret        text  NOT NULL DEFAULT '',
    -- agent 声明支持哪些执行器，服务端只派它认识的任务（滚动升级时防止派错）
    ADD COLUMN IF NOT EXISTS capabilities  jsonb NOT NULL DEFAULT '[]',
    -- 心跳上报的「我认为我在跑什么」。reaper 靠它区分「心跳丢了」和「任务丢了」，
    -- 这是防重复执行的关键，不能省。
    ADD COLUMN IF NOT EXISTS running_tasks jsonb NOT NULL DEFAULT '[]',
    ADD COLUMN IF NOT EXISTS max_parallel  int   NOT NULL DEFAULT 1,
    ADD COLUMN IF NOT EXISTS enrolled_at   timestamptz;

CREATE UNIQUE INDEX IF NOT EXISTS uniq_agents_agent_id
    ON core_agents (agent_id) WHERE agent_id <> '';

-- 一次发起 = 一条 run。
CREATE TABLE IF NOT EXISTS core_job_runs (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    title        text  NOT NULL,
    executor     text  NOT NULL,                  -- module | shell
    spec         jsonb NOT NULL DEFAULT '{}',     -- 提交时快照，不 join 模板
    params       jsonb NOT NULL DEFAULT '{}',
    targets      jsonb NOT NULL DEFAULT '[]',
    requester    text  NOT NULL DEFAULT '',
    requester_id uuid,
    reason       text  NOT NULL DEFAULT '',
    risk         text  NOT NULL DEFAULT 'mid',
    -- 重复执行是否安全。false 时失联只能标 unknown 等人判，不能自动重派。
    idempotent   bool  NOT NULL DEFAULT true,
    state        text  NOT NULL DEFAULT 'pending',
    approval_id  text  NOT NULL DEFAULT '',
    idem_key     text  NOT NULL DEFAULT '',
    batch_size   int   NOT NULL DEFAULT 1,        -- 同时跑几台，控制滚动节奏
    fail_fast    bool  NOT NULL DEFAULT false,    -- 一台失败就停
    timeout_sec  int   NOT NULL DEFAULT 600,
    cancel_requested bool NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now(),
    started_at   timestamptz,
    finished_at  timestamptz
);

CREATE UNIQUE INDEX IF NOT EXISTS uniq_job_runs_idem
    ON core_job_runs (idem_key) WHERE idem_key <> '';
CREATE INDEX IF NOT EXISTS idx_job_runs_created ON core_job_runs (created_at DESC);

-- 一个目标 = 一条 task。不把「批量成功/失败」压成一个状态，否则失败后无法单机重跑。
CREATE TABLE IF NOT EXISTS core_job_tasks (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id       uuid NOT NULL REFERENCES core_job_runs(id) ON DELETE CASCADE,
    target_host  text NOT NULL,
    state        text NOT NULL DEFAULT 'queued',
    attempt      int  NOT NULL DEFAULT 0,
    lease_until  timestamptz,
    agent_id     text NOT NULL DEFAULT '',
    exit_code    int,
    error        text NOT NULL DEFAULT '',
    cancel_requested bool NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now(),
    started_at   timestamptz,
    finished_at  timestamptz
);

-- agent 取任务的扫描面：只扫 queued。
-- 注意：**不要**在 target_host 上建「活跃任务唯一索引」—— 互斥的正确语义是
-- 「排队等着」，不是「插入报错」。互斥条件写在取任务的 SQL 里。
CREATE INDEX IF NOT EXISTS idx_job_tasks_ready
    ON core_job_tasks (target_host, created_at) WHERE state = 'queued';
CREATE INDEX IF NOT EXISTS idx_job_tasks_run ON core_job_tasks (run_id);
CREATE INDEX IF NOT EXISTS idx_job_tasks_active
    ON core_job_tasks (target_host) WHERE state IN ('leased','running');

CREATE TABLE IF NOT EXISTS core_job_logs (
    task_id  uuid NOT NULL REFERENCES core_job_tasks(id) ON DELETE CASCADE,
    seq      int  NOT NULL,
    stream   text NOT NULL DEFAULT 'out',     -- out | err | info
    line     text NOT NULL,
    ts       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, seq)
);

-- 不是审计（审计记「人做了什么」），是诊断：重复投递被挡、租约被续、幂等回放
-- 频繁出现说明心跳/租约参数不对，而不是「系统很健壮」。
CREATE TABLE IF NOT EXISTS core_job_task_events (
    id      bigserial PRIMARY KEY,
    task_id uuid NOT NULL REFERENCES core_job_tasks(id) ON DELETE CASCADE,
    kind    text NOT NULL,
    detail  text NOT NULL DEFAULT '',
    ts      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_job_task_events_task ON core_job_task_events (task_id, ts DESC);

-- 取任务的队列通知：cored 监听它唤醒挂起的长轮询，避免每台 agent 每 300ms 查一次库。
-- 只用 NOTIFY 做唤醒，任务内容仍从表里读（通知丢了有超时兜底）。
