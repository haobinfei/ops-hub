-- 0053_fault_bidirectional.sql —— 双向节点（PRD 02 · US-504）
--
-- 问题：fault_classes.layer 只有 infra / app 两档，而建单侧的判据是
-- 「!IsRoot(class) → 这条告警是症状，看看同集群有没有 infra 在响 → 降为 evidence」。
-- 也就是把「不在根因层」直接当成了「是症状」的代理。
--
-- 这个代理对 dependency（PG/Redis 等中间件）是错的：
--   PG 慢      ← 可能本身就是根因（连接数打满）
--   PG 慢      ← 也可能是后果（宿主磁盘满 → WAL 写不动）
-- 也就是说它**既可当根因也可当症状**。而 layer 只能二选一：
--   标 infra → 它在建单侧永远不降级；别人（node）真出问题时它照样自己当根因
--   标 app   → 它自己被 node 降级了，但它作为根因时下游没人认（上游链断了）
-- 两头都不对，所以列表上会出现「同一个 PG 挂了、却和磁盘满分成两个实例/两张单」。
--
-- 本迁移做的三件事：
--   1. 加 bidirectional 布尔列：明确「这个类别既可当根因也可当症状」。
--      **用独立布尔列而不是把 layer 改成三值**（用户 2026-12-10 拍板）：
--      layer 是二值语义被大量配置与页面文案依赖（"根因层 / 症状层"），
--      改成三值会让所有现存的地方要么漏改、要么被迫处理第三种取值 ——
--      而它们中的多数根本不关心"双向"，只关心"是不是根因层"。
--      加一列则是纯增量：不标双向的类别行为完全不变。
--   2. 把 dependency 标为双向：它是这个缺陷最典型的受害者。
--   3. 补一条 node → dependency 的因果边。**没有它，标记是空转**：
--      建单侧要判断"上游在响吗"，而判断依据就是因果边；边不存在时
--      无论标记成什么都问不出上游，双向标记等于没写。这条边现在也不存在
--      （0017 只种了 node→service / node→traffic / k8s→service /
--      dependency→service / dependency→traffic），所以 diskfull 导致的
--      PG 慢在树上**根本没有位置**。

ALTER TABLE fault_classes
    ADD COLUMN IF NOT EXISTS bidirectional boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN fault_classes.bidirectional IS
    '既可当根因也可当症状（US-504）。true 时该类别的告警在"上游在响"时降为 evidence，'
    '否则仍按 root 处理 —— 与层级的二值 layer 正交：layer 说它"在树的哪一侧"，'
    'bidirectional 说它"能不能两头都站"';

-- dependency 双向：PG/Redis 慢既可能是根因，也可能是宿主资源的后果。
UPDATE fault_classes SET bidirectional = true
WHERE id = 'dependency' AND bidirectional = false;

-- node → dependency：磁盘满/CPU 打满 → 上面的 PG 写不动。
-- 这是 0017 漏掉的一条最典型的边，也是双向标记能生效的前提。
INSERT INTO fault_edges (id, "from", "to", kind, note) VALUES
    ('node-dependency', 'node', 'dependency', 'causes', '节点磁盘满/CPU 打满 → 上面的 PG/Redis 变慢')
ON CONFLICT ("from", "to") DO NOTHING;
