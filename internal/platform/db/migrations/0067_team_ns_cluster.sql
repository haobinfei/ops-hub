-- 资源作用域按集群划分：core_team_ns 的主键从 namespace 改为 (cluster, namespace)。
--
-- 为什么：namespace 名字只在单个集群内唯一。多集群下两个集群都有 serving/monitoring
-- 时，原来「namespace 全局唯一」的模型无法表达「不同集群同名 namespace 归属不同团队」，
-- 也无法只给一个集群挂载/解除。系统其他地方（告警/实例维度、RCA 查询、规则 cluster）
-- 一直按 cluster 硬边界处理，这里补齐对齐。
--
-- 存量行回填 cluster='*'（通配所有集群）：升级后原有归属继续生效，不会因为迁移瞬间
-- 丢掉平台/业务团队的作用域；之后管理员可以在团队页按具体集群拆开。
-- 匹配规则：精确 (cluster, namespace) 优先于 cluster='*' 的通配行。

ALTER TABLE core_team_ns ADD COLUMN IF NOT EXISTS cluster text NOT NULL DEFAULT '*';

-- 旧主键名来自建表时的 core_busi_group_ns（重命名表不会改约束名），按实际约束动态删。
DO $$
DECLARE c record;
BEGIN
  FOR c IN
    SELECT conname FROM pg_constraint
    WHERE conrelid = 'core_team_ns'::regclass AND contype = 'p'
  LOOP
    EXECUTE format('ALTER TABLE core_team_ns DROP CONSTRAINT %I', c.conname);
  END LOOP;
END $$;

ALTER TABLE core_team_ns ADD CONSTRAINT core_team_ns_pkey PRIMARY KEY (cluster, namespace);
CREATE INDEX IF NOT EXISTS idx_core_team_ns_team ON core_team_ns (team_name);
