-- 0039_drop_page.sql —— 响应级别去掉 page
--
-- 为什么删：`page` 与 `ticket` 在建单层**行为完全一样**（代码只判断了
-- IsEvidence()），"page = 叫人"这一半从未实现。而"谁能被叫"现在由
-- incident 层 + 升级策略（core_escalation_policy）决定 —— 保留 page
-- 等于有两套"叫人"逻辑，迟早打架。
--
-- 方向（2026-12-09 拍板走 B）：
--   ticket    建单；叫不叫人由实例严重度 + 升级策略决定
--   evidence  不建单，做证据（挂宿主单或落孤儿单）
--   page      删除
--
-- 严重度类推给升级策略：重启类告警 >10 次时建 S1 单，
-- S1 的升级时长是 5 分钟，等价于"立刻叫人"——用一套机制表达，而不是两套。

-- 顺序不能反：先改数据再改约束，否则 CHECK 会拒绝存量 'page' 值。

-- 1) 规则映射：page → ticket（行为不变，本来 page 也不叫人）
UPDATE fault_rule_map SET notify = 'ticket' WHERE notify = 'page';

ALTER TABLE fault_rule_map ALTER COLUMN notify SET DEFAULT 'ticket';
ALTER TABLE fault_rule_map DROP CONSTRAINT IF EXISTS fault_rule_map_notify_check;
ALTER TABLE fault_rule_map ADD CONSTRAINT fault_rule_map_notify_check
    CHECK (notify IN ('ticket', 'evidence'));

-- 2) 类别上的 notify 列是**死配置**：被读写但不参与任何判定
--    （判定只用 fault_rule_map.notify，见 faulttree.Route）。
--    这里一并收口，避免页面上还能选到一个已经被删除的级别。
--    列本身保留：删列在滚动发布期间会有"新代码读旧表"的窗口期。
UPDATE fault_classes SET notify = 'ticket' WHERE notify = 'page';

ALTER TABLE fault_classes ALTER COLUMN notify SET DEFAULT 'ticket';
ALTER TABLE fault_classes DROP CONSTRAINT IF EXISTS fault_classes_notify_check;
ALTER TABLE fault_classes ADD CONSTRAINT fault_classes_notify_check
    CHECK (notify IN ('ticket', 'evidence'));

COMMENT ON COLUMN fault_classes.notify IS
    '保留但**不参与判定**（判定用 fault_rule_map.notify）；值的取值范围与后者保持一致，避免出现已被删除的级别';
