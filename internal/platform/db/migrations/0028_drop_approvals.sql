-- 移除审批功能。
--
-- 作业提交即入队执行，不再有「等审批」这个中间态。理由：平台上的审批只挂在作业
-- 执行这一处，而实际 10 个模板全是 approve.mode = none —— 机制在，从来没启用过。
-- 留着只会让人以为「发作业要签字」，实际上谁都能直接跑。
--
-- 以后如果真要审批，应该连「谁批准、批了几次、超时怎么办」一起重新设计，
-- 而不是把这张表捞回来。

-- 1) 还在等审批的作业直接放行（它们本来就没人在批，永远等不到）
UPDATE core_job_runs SET state = 'pending' WHERE state = 'pending_approval';

-- 2) 作业不再关联审批单
ALTER TABLE core_job_runs DROP COLUMN IF EXISTS approval_id;

-- 3) 先删投票明细，再删审批单。
--    0026 建的 core_approval_decisions 上有 FK 指向 core_approvals，
--    直接 DROP 审批表会因依赖失败（SQLSTATE 2BP01）。
--    2026-12-03 线上就卡在这里：authd 启动即崩，后面的迁移全部排不到，
--    而这些表所属的功能已经删掉了 —— 没有任何数据需要保留。
DROP TABLE IF EXISTS core_approval_decisions;

-- 4) 审批单表整张删除
DROP TABLE IF EXISTS core_approvals;
