-- 四元组 src/dst 偏移修正后的数据清理（ADR 0010 追记）。
--
-- v1 的 BPF 把 skc_daddr（offset 0）与 skc_rcv_saddr（offset 4）读反了，
-- 流量数据里 src/dst 的 **IP 整体互换**（dport/sport 是对的），表现为：
-- 出向边的 dst_ip 是本机 IP、src_ip 是对端。修复后的数据与旧数据无法
-- 区分（没有标记位），且观测数据无回溯价值 —— 直接清空重新积累。

TRUNCATE core_agent_netflows;
