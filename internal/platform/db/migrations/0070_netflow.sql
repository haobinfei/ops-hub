-- 节点四元组（netflow）上报（ADR 0010）。
--
-- 需求：知道节点上的服务 / 节点内 Pod 的服务调用了哪些服务，再用四元组的 IP 与
-- metrics 里的服务映射（pod IP、Service ClusterIP）关联，最后在 ops-hub 汇总成
-- **服务动态拓扑**。目前平台只有 Istio/OTel 的 HTTP 边（internal/rca/topology.go），
-- 它看不到「直连 MySQL/Redis、不过 sidecar」这类 TCP 依赖 —— 本表补的就是这一层。
--
-- 采集点：agent 的 runner 角色（禁网、可写）挂 raw_tp/inet_sock_set_state，
-- 每 60s 一个窗口，去重后按四元组上报（见 agent/src/netflow.rs）。
-- 传输：agent 有网、只读，经本地 unix socket 从 runner 拿结果，再走
-- POST /api/v1/agent/netflows（每机 HMAC 签名）。
--
-- 字段取舍（按 grill 结论）：
--   - 只报去重边 + first/last + count，不报原始事件流（一条连接两次事件，原始流体积翻倍且无信息增量）
--   - 不报字节数：本版目标只是「有哪些边」，不是容量分析；tcp_set_state 时也拿不到字节
--   - 归属证据（pid/comm/cgroup/uid）随边一起带上来，翻译到 Service/Pod 在平台做
--     （节点只知道自己看到的 IP，跨集群的 Service 映射只有平台有数据）
--   - 源端口保留在边里：第一版按五元组粒度，后续做拓扑再折叠到「身份 → 身份」

CREATE TABLE IF NOT EXISTS core_agent_netflows (
    -- 同一个 (hostname, 窗口开始, 四元组+方向) 只有一行；重复上报（重试、重采）靠它幂等。
    id            bigserial PRIMARY KEY,
    hostname      text        NOT NULL,
    -- 采集窗口：[window_start, window_end)。窗口结束时间由服务端盖章时也一并存下，
    -- 因为 agent 时钟不可信（与 finish 同理：被管机器的时钟经常是错的）。
    window_start  timestamptz NOT NULL,
    window_end    timestamptz NOT NULL,
    proto         text        NOT NULL,              -- tcp | udp
    direction     text        NOT NULL,              -- out | in
    src_ip        text        NOT NULL,
    src_port      int         NOT NULL DEFAULT 0,
    dst_ip        text        NOT NULL,
    dst_port      int         NOT NULL DEFAULT 0,
    -- 本窗口内该边出现的次数（去重后累计），用来区分「一条连接」与「每 30s 一次重连」
    count         int         NOT NULL DEFAULT 1,
    -- 首次/最近出现时间（unix 毫秒，CLOCK_REALTIME 轴）。节点时钟可能不准，
    -- 但同一次上报里的相对顺序是可信的。
    first_seen_ms bigint      NOT NULL DEFAULT 0,
    last_seen_ms  bigint      NOT NULL DEFAULT 0,
    -- 归属证据：由节点自证（pid/comm/cgroup/uid）。cgroup_id 要翻译成 pod UID
    -- 才能确定 Pod —— 这张映射只有节点自己知道（/sys/fs/cgroup），所以节点带上来。
    pid           int         NOT NULL DEFAULT 0,
    uid           int         NOT NULL DEFAULT 0,
    comm          text        NOT NULL DEFAULT '',
    cgroup_id     bigint      NOT NULL DEFAULT 0,
    received_at   timestamptz NOT NULL DEFAULT now(),
    -- 同一台机器同一个窗口同一条边：唯一。source port 参与键，
    -- 因为本版保留五元组细节（第一版按五元组粒度，后续再折叠）。
    CONSTRAINT uq_agent_netflow UNIQUE (hostname, window_start, proto, direction, src_ip, src_port, dst_ip, dst_port)
);

-- 查询面：按时间倒序看某台机器 / 某个目的 IP 的边。
CREATE INDEX IF NOT EXISTS idx_agent_netflows_time
    ON core_agent_netflows (window_start DESC);
CREATE INDEX IF NOT EXISTS idx_agent_netflows_host
    ON core_agent_netflows (hostname, window_start DESC);
CREATE INDEX IF NOT EXISTS idx_agent_netflows_dst
    ON core_agent_netflows (dst_ip, window_start DESC);

-- 保留期：四元组是「有流量就有、没有就查不到」的观测数据，不是资产事实。
-- 保留 7 天够排查（一周前的连接分布对今天的拓扑没意义），避免表无限增长。
-- 清理在 core 的定时任务里按 window_start 删（迁移里不做数据删除 —— 反复重放
-- 迁移不应该有副作用）。
