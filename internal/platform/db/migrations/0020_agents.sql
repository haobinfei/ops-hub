-- 服务器 agent 上报（push 模式）。
--
-- 与 catalog 的区别：catalog 靠 k8s 标签（pull，只覆盖集群内的 Deployment）；
-- agent 是机器上跑的程序主动上报（push），物理机 / VM / 集群外机器都能覆盖。
--
-- 与 core_servers 的分工：
--   core_agents  = 机器自报的事实（IP/OS/CPU/内存/机房标签）
--   core_servers = 人补的归属（team/owner/idc/note）
-- 两者按 hostname 关联，列表里合并展示。

CREATE TABLE IF NOT EXISTS core_agents (
    hostname      text PRIMARY KEY,
    ip            text NOT NULL DEFAULT '',
    os            text NOT NULL DEFAULT '',
    kernel        text NOT NULL DEFAULT '',
    arch          text NOT NULL DEFAULT '',
    cpu_cores     int  NOT NULL DEFAULT 0,
    mem_bytes     bigint NOT NULL DEFAULT 0,
    -- agent 自报的标签（idc / env / role ...），不强约束 schema
    labels        jsonb NOT NULL DEFAULT '{}',
    agent_version text NOT NULL DEFAULT '',
    first_seen    timestamptz NOT NULL DEFAULT now(),
    last_seen     timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_agents_last_seen ON core_agents (last_seen DESC);
