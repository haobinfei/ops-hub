-- 0062_rca_incident_scope.sql —— RCA 支持「按实例整组一次」（ADR 0002 Q6）
--
-- 背景：Q6 第三条要求 RCA 入口挂在实例上 —— 一次分析覆盖该实例全部成员告警，
-- 结果写回实例时间线，不按工单重复跑。
--
-- 为什么不新建一张实例级 finding 表：调查的其余机制（重跑/待复核/自愈/症状反推/
-- 模型请求）全都按「一条 finding 挂一张工单」写的。新开表意味着这些机制各写两套，
-- 而它们绝大多数与「覆盖面」无关，只关心「这次调查的结论是谁的」。
--
-- 做法：一个实例级调查仍然落在**一张宿主工单**上（ticket_id 保持 NOT NULL，
-- 取该实例下最早那张未关闭的单），另加 incident_id 标记它的覆盖面是整组。
-- 这样：
--   - 逐工单的列（ticket_id / 症状 / 自愈）一个字不用改；
--   - 「不按工单重复跑」由 incident_id 上的唯一索引保证；
--   - 工单级唯一索引 rca_active_uniq 照旧（NULL 在唯一索引里互不相等，
--     incident_id 为空的行不受影响，不需要重建）。

ALTER TABLE rca_finding
    ADD COLUMN IF NOT EXISTS incident_id uuid REFERENCES core_incidents(id) ON DELETE SET NULL;

-- 同一实例同一时刻只允许一条在排队或在跑（与工单级索引 rca_active_uniq 同形）。
CREATE UNIQUE INDEX IF NOT EXISTS rca_incident_active_uniq ON rca_finding (incident_id)
    WHERE incident_id IS NOT NULL AND status IN ('pending', 'running');

-- 按实例查历史调查（页面「这个实例做过几次分析」）。
CREATE INDEX IF NOT EXISTS rca_finding_incident_idx ON rca_finding (incident_id, started_at DESC)
    WHERE incident_id IS NOT NULL;

COMMENT ON COLUMN rca_finding.incident_id IS
    '非空 = 这条调查覆盖整个故障实例（一次覆盖全部成员工单的告警），ticket_id 只是宿主单';
