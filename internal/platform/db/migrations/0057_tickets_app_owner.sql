-- 0057_tickets_app_owner.sql —— 补 core_tickets.app_owner
--
-- 0008 加 catalog 维度时，注释写的是「告警事件与工单都带 app_id / app_service /
-- app_owner」，但**只给 core_alert_events 加了 app_owner**，core_tickets 只加了
-- app_id / app_service（0009 又补了 app_tier，同样漏了 owner）。
--
-- 后果不是"这一列空着"，而是三条读路径直接报错 / 静默降级
-- （2026-12-11 生产实测抓到）：
--   ① GET /api/v1/my-incidents → 500「查询失败」
--      （subscription_api.go 的 array_agg(tk.app_owner) 撞上不存在的列）
--   ② 升级通知 affectedApps（incident_escalate.go）→ Warn 后继续，
--      通知里"受影响应用"的负责人一栏永远是空
--   ③ 共享资源父实例的 firing 通知 affectedAppsOf（notify_send.go）→ 同样
--      Warn 后返回 nil，于是那条"共同根因"通知写着「受影响 0 个应用」，
--      而实际上可能有一个团队在疼 —— 这条最隐蔽，因为它不报错。
--
-- 为什么现在补而不是把代码里的 app_owner 删掉：app_owner 是订阅视图
-- 「是不是我团队的 app」三级判据里的一级（namespaces → app_ids → owners），
-- 删掉等于砍掉一层归属判定；而且 0008 的设计意图本来就是两边都存。
-- 补列是与设计对齐，删代码是降低能力。
--
-- 回填：core_alert_events 同一个 fingerprint 上已经有 app_owner，
-- 按 fingerprint 取最早一条非空值即可 —— 不用 now()、不用空串兜底，
-- 取不到就留空（"当时没采到"与"这个 app 没有负责人"是两件事）。
ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS app_owner text NOT NULL DEFAULT '';

UPDATE core_tickets t
SET app_owner = e.owner
FROM (
    SELECT DISTINCT ON (fingerprint) fingerprint, app_owner AS owner
    FROM core_alert_events
    WHERE fingerprint IS NOT NULL AND fingerprint <> '' AND app_owner <> ''
    ORDER BY fingerprint, at ASC
) e
WHERE t.alert_fingerprint = e.fingerprint
  AND t.app_owner = '';

-- 订阅视图按 owner 判"是不是我团队的"，与 app_id 同一用法，补一条同样的索引。
CREATE INDEX IF NOT EXISTS idx_tickets_owner ON core_tickets (app_owner) WHERE app_owner <> '';
