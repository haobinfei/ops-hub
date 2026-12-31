-- 入向边方向修正后的数据清理（ADR 0010 追记）。
--
-- v1 对 SYN_SENT/SYN_RECV 共用同一套 sock 字段映射，但两个状态下字段角色是
-- 镜像的（SYN_RECV 时 rcv_saddr/num = 服务端、daddr/dport = 客户端），导致
-- 入向边 src/dst 语义反向（src=服务端、dst=客户端）。BPF 已改为按 probe 分支
-- 赋值（统一为 发起方 → 接收方）。旧的入向行无法事后区分，清空重新积累。

TRUNCATE core_agent_netflows;
