-- 0060_incident_groups.sql —— 实例分组去唯一键 + 代际计数
--
-- 采纳 ADR 0002 决定一 Q5：merge_key 不再是数据库唯一约束，只是可重算的分组标注。
--
-- 为什么去掉唯一索引（0036 的 core_incidents_live_key）：
--
--   ① 索引谓词是 `status <> 'closed'`，而合并引擎（live()）只查 `status = 'open'`。
--      resolved 的实例占着键却不在候选里 —— 新告警判 create 撞键，ON CONFLICT
--      只把 alert_count +1、不改 status，于是「重开」其实没发生（状态仍是 resolved）。
--   ② 唯一键让「同一时间窗内、同一 merge_key 的多条分组」在物理上不可能存在，
--      而分组本来就是可重算的标注（分错组只影响展示），不该被主键锁死。
--
-- 并发安全改由建实例事务内的 advisory lock（按 merge_key 取锁）+ 事务内重查保证。
--
-- recur_count / round：ADR 0001 障碍 1（去重键无代际）+ ADR 0002 决定三
-- （recur_count 与 split_count / merge_back_count / anchor_up_count 同口径）。
-- round 从 1 起，每复发一次 +1；它进 dedupKey，保证「同一轮重试幂等、跨轮必发」。

ALTER TABLE core_incidents ADD COLUMN IF NOT EXISTS recur_count integer NOT NULL DEFAULT 0;
ALTER TABLE core_incidents ADD COLUMN IF NOT EXISTS round integer NOT NULL DEFAULT 1;

DROP INDEX IF EXISTS core_incidents_live_key;
