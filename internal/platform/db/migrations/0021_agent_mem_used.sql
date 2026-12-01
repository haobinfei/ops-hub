-- agent 补报内存用量。
--
-- 为什么不复用监控：node_exporter 在本集群是关掉的（65-monitoring.yaml 里
-- nodeExporter.enabled: false），node_memory_* 查不到，节点页的内存用量一直是 0。
-- agent 直接读 /proc/meminfo，不依赖有没有 exporter。
ALTER TABLE core_agents ADD COLUMN IF NOT EXISTS mem_used_bytes bigint NOT NULL DEFAULT 0;
