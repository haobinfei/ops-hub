-- cleanup_alert_history.sql —— 历史告警 / 工单清零（ADR 0003 §10）
--
-- 这是一次性运维脚本，**不是迁移**：迁移在进程启动时自动执行，把清库放进
-- 迁移意味着每次发版都可能误清。所以它只放在这里，由人手工执行。
--
-- 执行前提（缺一不可）：
--   1. 已经 pg_dump 过整个库（清零不可回滚，只剩这份备份）；
--   2. 与「切版到规则中心（含 fault_class 概念删除）」同一个运维窗口执行；
--   3. 已确认 alertd 已停写（或接受窗口内会多出几条新告警，反正一起清掉）。
--
-- 执行方式：
--   psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f deploy/sql/cleanup_alert_history.sql
--
-- 清掉什么、为什么清：
--   core_tickets / core_ticket_alerts / core_ticket_events   工单与其成员
--   core_alert_events                                        原始告警事件流
--   core_incidents / core_incident_links                     故障实例与父子链
--   rca_finding                                              调查结论挂在工单/实例上
--   core_merge_feedback                                      反馈外键指向工单/实例
--   core_model_eval_cases                                    评估集一行一张单
--   core_model_suggestions                                   目标（类别/分支/工单/边）已被删除或重建
--   core_notify_log                                          去重键含实例 id；实例没了键永久占位
--   core_quality_alert_state                                 运行态（policy 不动）
--
-- 刻意不动：
--   core_audit                 只追加；清零本身要留记录
--   core_alert_silences        人的指令，指向规则名，新规则导入后仍有效
--   core_app_dependencies      实时依赖，独立采集，不是历史
--   rca_playbook               排查手册是知识，不是历史
--   core_quality_alert_policy  人配的阈值（state 才清）
--   core_ticket_code_seq       不重置，避免 INC-YYYYMMDD-NNN 回到旧号

BEGIN;

-- ① 先快照行数写审计：清完只剩 0，事后想回答「当时清了多少」只能靠这行
INSERT INTO core_audit (actor, action, object, object_id, detail)
SELECT 'ops-script',
       'alert_history.cleanup',
       'core_tickets',
       '',
       jsonb_build_object(
           'tickets',          (SELECT count(*) FROM core_tickets),
           'ticket_alerts',    (SELECT count(*) FROM core_ticket_alerts),
           'ticket_events',    (SELECT count(*) FROM core_ticket_events),
           'alert_events',     (SELECT count(*) FROM core_alert_events),
           'incidents',        (SELECT count(*) FROM core_incidents),
           'incident_links',   (SELECT count(*) FROM core_incident_links),
           'rca_finding',      (SELECT count(*) FROM rca_finding),
           'merge_feedback',   (SELECT count(*) FROM core_merge_feedback),
           'model_eval_cases', (SELECT count(*) FROM core_model_eval_cases),
           'model_suggestions',(SELECT count(*) FROM core_model_suggestions),
           'notify_log',       (SELECT count(*) FROM core_notify_log),
           'quality_state',    (SELECT count(*) FROM core_quality_alert_state)
       );

-- ② TRUNCATE 必须把互相引用的表一次列全（不用 CASCADE：CASCADE 会连带清到
--    不在清单里的表，而每张表的去留都该是这里写明的一行）。
--    核对过：引用 core_tickets / core_incidents 的表全部在本清单内。
TRUNCATE
    core_ticket_events,
    core_ticket_alerts,
    rca_finding,
    core_merge_feedback,
    core_model_eval_cases,
    core_incidents,
    core_incident_links,
    core_tickets,
    core_alert_events,
    core_notify_log,
    core_model_suggestions,
    core_quality_alert_state;

-- ③ 核对：全部必须是 0（核心四张表），且 core_audit 里有一条 cleanup 记录
SELECT 'core_tickets'            AS table_name, count(*) AS rows FROM core_tickets
UNION ALL SELECT 'core_ticket_alerts',    count(*) FROM core_ticket_alerts
UNION ALL SELECT 'core_ticket_events',    count(*) FROM core_ticket_events
UNION ALL SELECT 'core_alert_events',     count(*) FROM core_alert_events
UNION ALL SELECT 'core_incidents',        count(*) FROM core_incidents
UNION ALL SELECT 'core_incident_links',   count(*) FROM core_incident_links
UNION ALL SELECT 'rca_finding',           count(*) FROM rca_finding
UNION ALL SELECT 'core_merge_feedback',   count(*) FROM core_merge_feedback
UNION ALL SELECT 'core_model_eval_cases', count(*) FROM core_model_eval_cases
UNION ALL SELECT 'core_notify_log',       count(*) FROM core_notify_log
UNION ALL SELECT 'core_model_suggestions',count(*) FROM core_model_suggestions
UNION ALL SELECT 'core_quality_alert_state', count(*) FROM core_quality_alert_state;

-- 核对不过（还有行）就手动 ROLLBACK；否则 COMMIT。
-- 提交后还可以顺手检查：
--   SELECT action, detail FROM core_audit WHERE action = 'alert_history.cleanup' ORDER BY at DESC LIMIT 1;
COMMIT;
