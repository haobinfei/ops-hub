-- 四元组采集的全局开关（ADR 0010）。
--
-- 为什么不是环境变量：OPS_HUB_NETFLOW 写在每台机器的 env 文件里，全网开/关要
-- 逐台改 + restart，观测开关不该是这个运维成本。DB 为唯一真相源，页面经
-- /api/v1/config/netflow 修改，agent 在心跳响应里拿到下发（≤30s + 一个采集窗口生效）。
--
-- 与 rca_runtime_config（0065）同一个模式：单行表、CHECK 兜底、默认值与代码常量一致。
-- 默认关：eBPF 对 unit 有额外权限要求（CAP_BPF，见 install.sh），滚动升级时
-- 不改变线上行为；打开后未装能力的机器采集失败只打 agent 日志，不影响作业。

CREATE TABLE IF NOT EXISTS core_netflow_config (
    id         smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    enabled    bool NOT NULL DEFAULT false,
    updated_by text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO core_netflow_config (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

COMMENT ON TABLE core_netflow_config IS
    '节点四元组采集的全局开关（单行，配置页可改）。agent 心跳下发；'
    'OPS_HUB_NETFLOW=0 是本机紧急刹车，优先于这里的 enabled。';
