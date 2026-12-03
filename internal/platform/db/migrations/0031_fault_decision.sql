-- 故障树判定逻辑对齐 portal：规则分诊（notify）+ 抑制（suppresses）+ 按单求值。
--
-- 0017 只做了「规则名 → 类别」的静态分类，notify 只存不用。这里补上
-- portal 的判定三件套，但保留 ops-hub 的组织模型（团队，不引入业务组/多棵树）：
--
--   1. 每条规则分诊：page / ticket / evidence。evidence 不建单（挂宿主或孤儿单）。
--   2. 抑制边：上游类别成立时，下游类别按同一维度（equal）降级为证据、不建单。
--   3. 按单求值：拿到整单告警集合后按分支条件（规则 / 指标阈值）判定类别，
--      未通过指标验证的分支不算命中。

-- 1) 规则响应级别。默认 page：未配置的规则行为与改造前完全一致，漏配不丢告警。
ALTER TABLE fault_rule_map
    ADD COLUMN IF NOT EXISTS notify text NOT NULL DEFAULT 'page';

ALTER TABLE fault_rule_map DROP CONSTRAINT IF EXISTS fault_rule_map_notify_check;
ALTER TABLE fault_rule_map ADD CONSTRAINT fault_rule_map_notify_check
    CHECK (notify IN ('page', 'ticket', 'evidence'));

-- 2) 抑制边。portal 的 suppresses 必须带 equal 维度（同一台机器挂了才抑制
--    下游，否则一个节点告警会抑制全站）。空 equal = 不参与抑制（失败即不抑制）。
ALTER TABLE fault_edges
    ADD COLUMN IF NOT EXISTS equal text NOT NULL DEFAULT '';

ALTER TABLE fault_edges DROP CONSTRAINT IF EXISTS fault_edges_kind_check;
ALTER TABLE fault_edges ADD CONSTRAINT fault_edges_kind_check
    CHECK (kind IN ('causes', 'suppresses'));

-- 3) 类别分支（与门）。conditions:
--    {"all":[{"rule":"x"} | {"any":["x","y"]} | {"patterns":["Redis*"]} |
--            {"metric":"redis_cluster_state","lt":1}],
--     "unless":["不需要出现的规则"]}
-- position 即优先级，第一个命中且校验通过的分支就是类别。
CREATE TABLE IF NOT EXISTS fault_branches (
    id          text PRIMARY KEY,
    fault_class text NOT NULL REFERENCES fault_classes(id) ON DELETE CASCADE,
    conditions  jsonb NOT NULL DEFAULT '{}'::jsonb,
    runbook     text NOT NULL DEFAULT '',
    position    int  NOT NULL DEFAULT 0,
    enabled     boolean NOT NULL DEFAULT true,
    updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS fault_branches_order_idx ON fault_branches (position, id);

-- 4) 工单上的求值结果与待求值标记。
--    needs_eval 只由建单 / 新规则并入 / 证据挂载三处写，避免扫全表。
ALTER TABLE core_tickets
    ADD COLUMN IF NOT EXISTS fault_class   text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS fault_runbook text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS needs_eval    boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS needs_eval_at timestamptz;

CREATE INDEX IF NOT EXISTS core_tickets_needs_eval_idx
    ON core_tickets (needs_eval_at) WHERE needs_eval;

-- 5) 分支种子：先用现有规则映射生成「每类一个分支」，行为与改造前一致；
--    之后在库里加指标条件、调 position 即可生效，不用发版。
INSERT INTO fault_branches (id, fault_class, conditions, runbook, position)
SELECT c.id,
       c.id,
       jsonb_build_object('all', jsonb_build_array(jsonb_build_object(
           'patterns',
           (SELECT jsonb_agg(m.pattern ORDER BY m.pattern)
              FROM fault_rule_map m WHERE m.fault_class = c.id)))),
       c.action,
       c.position
FROM fault_classes c
WHERE EXISTS (SELECT 1 FROM fault_rule_map m WHERE m.fault_class = c.id)
ON CONFLICT (id) DO NOTHING;
