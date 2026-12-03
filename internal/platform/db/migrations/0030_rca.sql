-- 根因分析（RCA）：候选根因 + 证据链 + 按告警类型分层的排查手册。
--
-- 与 portal 的差异（刻意收敛，不是照抄）：
--   1. 工单外键指向 core_tickets；团队就是 core_tickets.team_name，
--      不再有 busi_group_id 这一层。
--   2. 不做 embedding 知识库（portal 的 rca_knowledge）：二期接向量服务时再加。
--      当前「历史根因」直接读 core_tickets.root_cause，按团队 + 时间取最近几条。
--   3. 不做追问 / 自由提问（portal 的 rca_thread）：核心闭环先不做会话，
--      要做时加表即可，rca_finding 的结构不受影响。
--   4. 人一律存 email，与 core_tickets 的 creator_email / assignee_email 一致。

-- ---------------------------------------------------------------- 告警侧证据
--
-- RCA 的输入是「告警 + 规则 + 标签」，缺一样都会让模型只能猜：
--   severity / target / labels —— 定位到哪个 pod、哪个节点
--   fired_at / recovered_at    —— 时间线（触发时间 ≠ 故障起点）
--   rule_for_seconds           —— 反推症状起点失败时，至少能按 for 估算
--   symptom_started_at/source  —— 由 rcad 反推后回填，模型看到就不会重复查
--
-- core_ticket_alerts 原本只存「这单牵扯哪几条告警」，这些列是给分析用的，
-- 页面不依赖它们，缺了也只是降级。
ALTER TABLE core_ticket_alerts
    ADD COLUMN IF NOT EXISTS severity            text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS target              text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS labels              jsonb NOT NULL DEFAULT '{}'::jsonb,
    ADD COLUMN IF NOT EXISTS fired_at            timestamptz,
    ADD COLUMN IF NOT EXISTS recovered_at        timestamptz,
    ADD COLUMN IF NOT EXISTS rule_for_seconds    int NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS rule_note           text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS symptom_started_at  timestamptz,
    ADD COLUMN IF NOT EXISTS symptom_source      text NOT NULL DEFAULT '';

-- 历史行：先用 first_seen 兜住触发时间，反推落地后会覆盖。
-- 不能拿 now() 兜：那会让所有老告警显示成同一时刻，模型彻底失去判断先后的依据。
UPDATE core_ticket_alerts SET fired_at = first_seen WHERE fired_at IS NULL;

-- ---------------------------------------------------------------- 调查记录
CREATE TABLE IF NOT EXISTS rca_finding (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ticket_id      uuid NOT NULL REFERENCES core_tickets(id) ON DELETE CASCADE,
    trigger        text NOT NULL DEFAULT 'auto' CHECK (trigger IN ('auto', 'manual')),
    -- pending：排队等并列告警；running：rcad 已领取；done/failed：终态。
    status         text NOT NULL DEFAULT 'pending'
                   CHECK (status IN ('pending', 'running', 'done', 'failed')),
    model          text NOT NULL DEFAULT '',
    analysis       text NOT NULL DEFAULT '',
    -- 只存「查了什么、成败、耗时」，不存工具返回原文（几十 KB，页面也读不下去）。
    evidence       jsonb NOT NULL DEFAULT '[]'::jsonb,
    error          text NOT NULL DEFAULT '',
    duration_ms    int NOT NULL DEFAULT 0,
    requested_by   text NOT NULL DEFAULT '',
    -- 调查开始那一刻看到的告警集合：结论基于哪几条告警必须可追溯，
    -- 重跑前后也能对比「信息变多之后模型改了什么口」。
    alert_snapshot jsonb NOT NULL DEFAULT '[]'::jsonb,
    -- real_incident / threshold / data_missing，空串 = 模型没给（不能当事真故障）。
    verdict        text NOT NULL DEFAULT '',
    not_before     timestamptz NOT NULL DEFAULT now(),
    -- 症状起点反推完成标记。反推很重（每条告警一次 range query），
    -- 放在排队期间做，避免 rcad 领取时把接口和 VM 一起拖住。
    prepared_at    timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    started_at     timestamptz NOT NULL DEFAULT now(),
    finished_at    timestamptz,
    accepted_by    text NOT NULL DEFAULT '',
    accepted_at    timestamptz
);
CREATE INDEX IF NOT EXISTS rca_finding_ticket_idx ON rca_finding (ticket_id, created_at DESC);
CREATE INDEX IF NOT EXISTS rca_pending_idx ON rca_finding (not_before) WHERE status = 'pending';

-- 同一张单同一时刻只允许一条在排队或在跑：自动触发靠它幂等，手动触发靠它防连点。
-- 终态（done/failed）可以有任意多条 —— 重跑要保留历史结论。
CREATE UNIQUE INDEX IF NOT EXISTS rca_active_uniq ON rca_finding (ticket_id)
    WHERE status IN ('pending', 'running');

-- ---------------------------------------------------------------- 排查手册
--
-- 手册是 RCA 质量的主要杠杆：全局 prompt 只能写与告警类型无关的纪律，
-- 而「OOM 看重启增量、延迟看分位数、网络看丢包」这些按类型区分，混在一起
-- 会让模型拿错尺子。
CREATE TABLE IF NOT EXISTS rca_playbook (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name          text NOT NULL UNIQUE,
    -- 对告警规则名做 PG 正则匹配（区分大小写）。空 = 不自动匹配。
    match_pattern text NOT NULL DEFAULT '',
    body          text NOT NULL,
    -- 数值大的优先；命中多条时按它排序，最多带 2 条进 prompt。
    priority      int NOT NULL DEFAULT 100,
    enabled       boolean NOT NULL DEFAULT true,
    -- 逗号分隔的组件 key（redis/postgres）：命中本手册时，若探测到该组件
    -- 存在异常，把对应组件手册一并加载。空 = 不带依赖。
    depends_on    text NOT NULL DEFAULT '',
    updated_by    text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS rca_playbook_enabled_idx ON rca_playbook (enabled) WHERE enabled;
CREATE INDEX IF NOT EXISTS rca_playbook_order_idx ON rca_playbook (priority DESC, updated_at DESC);

INSERT INTO rca_playbook (name, match_pattern, priority, body) VALUES (
  'OOM / 内存超限',
  'OOM|oom|内存',
  200,
  $pb$这类告警统计的是节点级 node_vmstat_oom_kill 计数：容器 cgroup 超 limit 与宿主机真 OOM 都会让它增加。

定位步骤：
1. 先确定发生了几次：delta(node_vmstat_oom_kill[15m])，与告警的触发值对照（规则多为 increase[5m]>0）。
2. 找受害者不要看谁的内存峰值高，做全集群扫描：delta(kube_pod_container_status_restarts_total[15m]) > 0。
3. 对候选逐个核对 kube_pod_container_status_terminated_reason（值为 OOMKilled），
   以及 kube_pod_container_resource_limits 与 container_memory_working_set_bytes 的关系。
4. 宿主机 MemAvailable 充足不代表没 OOM——cgroup OOM 不消耗宿主机可用内存，这恰恰说明是容器级。
5. 内存涨了但重启次数没变的容器不是受害者。

已知误判（都真实发生过）：
- 把内存峰值最高的容器当受害者；
- 把 last_terminated_timestamp 当成"本次事件时间"（它是最近一次，可能晚几十小时）；
- 看到宿主机内存充足就断言"不是内存问题"。$pb$
)
ON CONFLICT (name) DO NOTHING;

-- ---------------------------------------------------------------- 事件类型
--
-- 分析结果要进工单时间线：完成、失败、采纳各一条。kind 是 CHECK 约束，
-- 加值必须改约束（不能靠"反正前端不认识会 fallback"）。
ALTER TABLE core_ticket_events DROP CONSTRAINT IF EXISTS core_ticket_events_kind_check;
ALTER TABLE core_ticket_events ADD CONSTRAINT core_ticket_events_kind_check
  CHECK (kind IN ('create', 'claim', 'assign', 'transfer', 'acknowledge',
                  'resolve', 'close', 'reopen', 'comment',
                  'rca', 'rca_failed', 'rca_accepted'));
