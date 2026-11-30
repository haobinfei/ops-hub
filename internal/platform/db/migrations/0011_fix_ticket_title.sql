-- 工单标题之前取自 annotations.summary，有些规则的 summary 是整段校准说明
-- （390~508 字、含换行），工单列表里成了文字墙。
--
-- 新口径：标题 = 规则名 · 对象。历史数据按规则名 + 标签里的 service 回填。
UPDATE core_tickets t
SET title = coalesce(nullif(t.rule_name, ''), nullif(t.rule_id, ''), '未命名告警')
    || coalesce(' · ' || nullif(t.alert_labels ->> 'service', ''), '')
WHERE t.source = 'alert'
  AND (length(t.title) > 80 OR t.title LIKE '%' || chr(10) || '%');
