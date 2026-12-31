-- 四元组去重粒度修正（ADR 0010 追记）：边身份去掉源端口。
--
-- 原唯一键含 src_port（五元组粒度），问题：出向连接每次重连换临时端口、
-- 入向的客户端端口同理 —— 同一条「边」（谁连了谁）被拆成 N 行，除了端口全一样，
-- 纯冗余，做拓扑时反正要折叠掉。修正后：
--   边身份 = (hostname, window_start, proto, direction, src_ip, dst_ip, dst_port)
--   count  = 本窗口内该边的连接次数（agent 侧聚合键同步修改，见 agent/src/netflow.rs）
--   src_port 列保留，降级为「首见样本」，不入唯一键。
--
-- 为什么是 0072 而不是改 0070：0070 已在 schema_migrations 里，改文件不会重跑，
-- 且迁移记录不可变。
--
-- 为什么清空旧数据：旧粒度写入的行与新键结构不兼容（同键多行），而今天是
-- 上线第一天、观测数据无回溯价值。清空让新粒度从零开始，避免新旧行混存。
-- DELETE（而非 TRUNCATE）是为了万一将来重放迁移时语义仍清晰。

ALTER TABLE core_agent_netflows DROP CONSTRAINT IF EXISTS uq_agent_netflow;

DELETE FROM core_agent_netflows;

ALTER TABLE core_agent_netflows
    ADD CONSTRAINT uq_agent_netflow
    UNIQUE (hostname, window_start, proto, direction, src_ip, dst_ip, dst_port);
