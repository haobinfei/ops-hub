-- 0032_fault_branch_order.sql —— 分支默认顺序修正
--
-- 0031 种的是「每类一个分支」，顺序按 fault_classes.position，结果
-- service(4) 排在 traffic(5) 前面：'serving 副本零流量' 同时命中
-- serving*（service）和 *零流量*（traffic），被判成了 service。
--
-- 病因类应该先于泛化的症状类：节点/控制面/依赖 → 流量 → 服务。
-- 这里改成「每个规则模式一条分支」，position = 类别优先级*100 - 模式长度，
-- 同类里更长的模式优先，等价于原来 Classify 的匹配语义，但顺序可控。
--
-- 0031 的 5 条按类分支删掉；只删「id 等于类别 id 且条件是 patterns」的种子，
-- 不碰人工新建的分支。

DELETE FROM fault_branches b
USING fault_classes c
WHERE b.id = c.id
  AND b.conditions -> 'all' -> 0 ? 'patterns';

INSERT INTO fault_branches (id, fault_class, conditions, runbook, position)
SELECT 'rule:' || m.pattern,
       m.fault_class,
       jsonb_build_object('all', jsonb_build_array(
           jsonb_build_object('patterns', jsonb_build_array(m.pattern)))),
       c.action,
       CASE m.fault_class
           WHEN 'node'       THEN 100
           WHEN 'k8s'        THEN 200
           WHEN 'dependency' THEN 300
           WHEN 'traffic'    THEN 400
           WHEN 'service'    THEN 500
           ELSE 600
       END - length(m.pattern)
FROM fault_rule_map m
JOIN fault_classes c ON c.id = m.fault_class
ON CONFLICT (id) DO NOTHING;
