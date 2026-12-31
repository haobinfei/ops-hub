-- 四元组存储模型从「窗口流水」改为「当前边状态镜像」（ADR 0010 追记）。
--
-- 为什么改：窗口流水每天 3000 万行级（100 台 × 200 边/分钟），且 ~90% 的行与
-- 上一窗口相同 —— 拓扑变化慢，但每次全量重写。而需求（服务动态拓扑）要的是
-- **当前状态**，不是历史：「上一分钟连了谁」没用，「现在谁连着谁」才有用。
--
-- 新模型：边唯一，上报覆盖更新。
--   表大小 = 全网活跃边总数（万级、<20MB），与时间无关，不再按天增长
--   count     = 最近一个窗口内的连接次数（每次上报覆盖）
--   first_seen = 服务端首次见到这条边（新依赖发现：拓扑里今天是新出现的边）
--   last_seen  = 服务端最近一次见到（每窗口刷新；不再刷新 = 依赖消失，
--                查询按 last_seen 过滤「最近 N 分钟活跃」）
--   旧窗口概念（window_start/window_end/first_seen_ms/last_seen_ms）删除；
--   agent 上报体不变（window_start_ms 服务端忽略，老 agent 也兼容）。
--
-- 为什么 DROP+CREATE 而不是 ALTER：观测数据无回溯价值（0072 刚清过一次），
-- 结构差异太大（时间列语义全变），重建比逐步 ALTER 清晰。

DROP TABLE IF EXISTS core_agent_netflows;

CREATE TABLE core_agent_netflows (
    hostname  text  NOT NULL,
    proto     text  NOT NULL,              -- tcp | udp
    direction text  NOT NULL,              -- out | in
    src_ip    text  NOT NULL,
    dst_ip    text  NOT NULL,
    dst_port  int   NOT NULL DEFAULT 0,
    -- 边身份不含 src_port（重连换临时端口）；此列为首见样本，不入键。
    src_port  int   NOT NULL DEFAULT 0,
    -- 最近一个窗口内该边的连接次数（每次上报覆盖，不是累计）
    count     int   NOT NULL DEFAULT 0,
    first_seen timestamptz NOT NULL DEFAULT now(),
    last_seen  timestamptz NOT NULL DEFAULT now(),
    window_sec int  NOT NULL DEFAULT 60,   -- count 的观测窗口长度
    -- 归属证据：节点自报，随每次上报刷新为最新样本
    pid        int   NOT NULL DEFAULT 0,
    uid        int   NOT NULL DEFAULT 0,
    comm       text  NOT NULL DEFAULT '',
    cgroup_id  bigint NOT NULL DEFAULT 0,
    received_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT uq_agent_netflow
        UNIQUE (hostname, proto, direction, src_ip, dst_ip, dst_port)
);

-- 索引只建在「不变列」上（hostname/dst_ip 都在唯一键里、上报时不更新）：
-- 更新列（count/comm/last_seen/...）全部避开索引 → 行更新走 HOT，
-- 死元组页内回收，vacuum 压力最小。last_seen 不建索引：表只有万级，
-- 按 last_seen 过滤走顺序扫描也是毫秒级，不值得为它破坏 HOT。
CREATE INDEX IF NOT EXISTS idx_agent_netflows_host
    ON core_agent_netflows (hostname, last_seen DESC);
CREATE INDEX IF NOT EXISTS idx_agent_netflows_dst
    ON core_agent_netflows (dst_ip, last_seen DESC);

-- 保留期：last_seen 超过 7 天的行 = 依赖已消失 7 天，由 core 周期任务清理
-- （pruneNetflows）。表大小上界 = 活跃边 + 7 天内消失的边，仍是万级。
