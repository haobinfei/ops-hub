-- 服务器台账：自动发现（k8s 节点）+ 人工登记（归属/机房/负责人）。
--
-- 为什么需要人工登记这一半：catalog 靠 platform.io/* 标签，只覆盖 k8s 里的
-- Deployment。但服务器（尤其将来不在 k8s 里的物理机/VM）没有这些标签，
-- 只能靠人登记「这台机器归谁、放哪个机房、干什么用的」。
--
-- 关联方式：hostname 与 kube_node_info 的 node 标签对齐；对不上的行仍然保留
-- （那就是一台不在 k8s 里的机器），不会因为「集群里没有」而被吞掉。

CREATE TABLE IF NOT EXISTS core_servers (
    hostname   text PRIMARY KEY,
    ip         text NOT NULL DEFAULT '',
    role       text NOT NULL DEFAULT '',   -- master / worker / db / other
    team       text NOT NULL DEFAULT '',   -- 归属团队
    owner      text NOT NULL DEFAULT '',   -- 负责人（自由文本，外部机器可能没账号）
    idc        text NOT NULL DEFAULT '',   -- 机房 / 位置
    note       text NOT NULL DEFAULT '',
    created_by text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
