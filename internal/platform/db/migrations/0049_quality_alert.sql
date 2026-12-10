-- 0049_quality_alert.sql —— 数据质量阈值告警（PRD 02 · E2 / US-205）
--
-- 背景：missing_dim_rate（窗口内 cluster 标签为空的触发事件占比）已经能在告警页
-- 看到，但只是「可见」—— 没有人会天天盯着那个百分比。而 cluster 是合并的**硬边界**，
-- 它大面积缺失意味着引擎正在静默回退（退到 namespace，或者干脆不合并），
-- 合并质量在降级，但这件事在通知里是零。这正是原则 4 说的「静默失效」。
--
-- 为什么进库而不是写配置：
--   ① 阈值因环境而异 —— 标签规范好的集群 10% 就该查，老集群 30% 是常态。
--      只有运维知道该定多少，改一次不该走发版。
--   ② **状态必须落库**：当前是否在告警中、上一次通知是什么时候。进程重启后
--      内存状态清零，那一轮告警就会重发一次 —— 而去重表（core_notify_log）
--      是按「这一轮」的键去重的，没有持久状态就构造不出稳定的键。
--
-- 为什么拆两张表：
--   policy = 人改的（走 PUT 接口，带 updated_by 审计）
--   state  = 机器改的（只由 sweep 写）
-- 合成一张的话，sweep 每 30 秒 UPDATE 一次就会把运维刚填的 updated_by 覆盖掉，
-- 审计记录等于没有 —— 「谁把这个阈值改成 50% 的」会永远查不到。

CREATE TABLE IF NOT EXISTS core_quality_alert_policy (
    metric           text PRIMARY KEY,
    enabled          boolean NOT NULL DEFAULT true,
    -- threshold 是**比例**（0~1），与接口返回的 missing_dim_rate 同量纲。
    -- 存 20 表示「20%」会让前后端各乘一次 100，迟早有人漏乘一次，
    -- 然后页面显示「0.2%」或者告警在 20% 的时候不响。
    threshold        numeric(5,4) NOT NULL,
    -- min_events 是样本门：窗口内触发事件少于这个数就**不判定**。
    -- 没有它的话，窗口里只有 3 条事件、缺 1 条就是 33%，直接报红 ——
    -- 一个必然误报的告警，三天内就会被所有人静音，然后它就真的没用了。
    min_events       integer NOT NULL DEFAULT 20,
    window_days      integer NOT NULL DEFAULT 7,
    -- cooldown_seconds = 0：只在「正常 → 超阈值」这一刻告警一次，之后不再重复，
    -- 直到恢复。> 0：持续超阈值时每隔这么久再提醒一次。
    -- 默认 6 小时 —— 一直没修的问题不该永远只响过一声（那是另一种静默失效），
    -- 但也不必每轮扫描都叫一遍。
    cooldown_seconds integer NOT NULL DEFAULT 21600,
    note             text NOT NULL DEFAULT '',
    updated_at       timestamptz NOT NULL DEFAULT now(),
    updated_by       text NOT NULL DEFAULT '',
    CONSTRAINT core_quality_alert_policy_threshold_range
        CHECK (threshold >= 0 AND threshold <= 1),
    CONSTRAINT core_quality_alert_policy_min_events
        CHECK (min_events >= 0),
    CONSTRAINT core_quality_alert_policy_window
        CHECK (window_days >= 1 AND window_days <= 90),
    CONSTRAINT core_quality_alert_policy_cooldown
        CHECK (cooldown_seconds >= 0)
);

-- 运行时状态。没有它，sweep 就只能「每次扫到超阈值就发」，那是告警轰炸。
CREATE TABLE IF NOT EXISTS core_quality_alert_state (
    metric      text PRIMARY KEY,
    -- state 只有两态，**刻意不含 'insufficient'**：样本不足时按「不改变状态」
    -- 处理（见 quality_alert.go 的 Decide）。把它存成第三种状态的话，
    -- 样本不足期间的每一轮都要决定"从 insufficient 转到 alerting 算不算翻转"，
    -- 而正确答案是"不知道，等样本回来再说"。
    state       text NOT NULL DEFAULT 'ok',
    state_since timestamptz NOT NULL DEFAULT now(),
    -- 上一轮的真实判定值，用于恢复通知里说「从 43% 降到 8%」。
    last_value  numeric(5,4) NOT NULL DEFAULT 0,
    last_events integer NOT NULL DEFAULT 0,
    -- round 是通知轮次（每发一次 +1），**进通知去重键**。
    -- 没有它：冷却到点后的再提醒因为键不变会被 core_notify_log 永久挡掉
    -- （发过一次 = 永远不再发）；不带键又变成每 30 秒扫一次发一次。
    round       integer NOT NULL DEFAULT 0,
    notified_at timestamptz,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT core_quality_alert_state_state
        CHECK (state IN ('ok', 'alerting'))
);

-- 种子：阈值 20%，与前端此前硬编码的 `missing_dim_rate > 0.2` 一致。
-- 那条硬编码本次删掉了 —— 「阈值」从此只有这一个来源，
-- 页面显示的是后端算出来的判定结论，不是自己再比一次。
-- ON CONFLICT DO NOTHING：部署脚本重复执行不覆盖运维调过的值。
INSERT INTO core_quality_alert_policy
    (metric, enabled, threshold, min_events, window_days, cooldown_seconds, note) VALUES
    ('missing_dim_rate', true, 0.2000, 20, 7, 21600,
     'cluster 是合并硬边界：大面积缺失 = 引擎在静默回退，合并质量在降级')
ON CONFLICT (metric) DO NOTHING;
