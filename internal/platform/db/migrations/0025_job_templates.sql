-- 作业模板：作业库里「能执行什么」的唯一定义。
--
-- 阶段 1 把阶段 0 的编译期白名单（stage0Modules）换成表：加一个作业不再需要改 Go 代码，
-- 但仍然不能凭空出现 —— 模板由 sre 创建，且 spec 是结构化的（module 名或一段写死的脚本）。
--
-- params 是表单 schema，服务端按它校验、前端按它渲染：
--   [{"k":"prefix","label":"前缀","type":"string","required":true,"default":"session:","help":"..."}]

CREATE TABLE IF NOT EXISTS core_job_templates (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name       text NOT NULL UNIQUE,              -- 稳定标识，seed 与前端引用都用它
    title      text NOT NULL,                     -- 展示名
    executor   text NOT NULL,                     -- module | shell
    spec       jsonb NOT NULL DEFAULT '{}',       -- {"module":"echo"} / {"script":"df -h"}
    params     jsonb NOT NULL DEFAULT '[]',       -- 表单 schema
    risk       text NOT NULL DEFAULT 'mid',       -- low | mid | high
    -- 重复执行是否安全。false 时失联只能标 unknown 等人确认，不能自动重派。
    idempotent bool NOT NULL DEFAULT true,
    approve    jsonb NOT NULL DEFAULT '{"mode":"none"}',
    description text NOT NULL DEFAULT '',
    version    int  NOT NULL DEFAULT 1,
    enabled    bool NOT NULL DEFAULT true,
    created_by text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- run 记住发起时用的是哪个模板；spec/risk/idempotent 仍然各自存快照，
-- 因为模板改了不能改写历史记录的解释。
ALTER TABLE core_job_runs
    ADD COLUMN IF NOT EXISTS template_id uuid REFERENCES core_job_templates(id);

-- 内置模板：都是只读动作，用来验证链路和日常看现场。
-- echo  —— 验证下发通道（模块）
-- disk.df —— 验证 shell 执行器（只读，不会改任何东西）
INSERT INTO core_job_templates (name, title, executor, spec, params, risk, idempotent, approve, description, created_by)
VALUES
 ('echo', '链路自检（echo）', 'module',
  '{"module":"echo"}',
  '[{"k":"message","label":"回显内容","type":"string","required":false,"default":"hello","help":"原样打印回来，不做任何事"}]',
  'low', true, '{"mode":"none"}',
  '把参数原样打印，用来确认这台机器的下发通道是通的。', 'seed'),
 ('disk.df', '查看磁盘使用（df -h）', 'shell',
  '{"script":"df -hT"}',
  '[]',
  'low', true, '{"mode":"none"}',
  '只读：看这台机器的挂载点与使用率。', 'seed')
ON CONFLICT (name) DO NOTHING;
