-- 0044_oncall_shifts.sql —— 值班表（PRD 02 · E3 / US-305、#7）
--
-- 为什么需要它：现在的接收者是两行硬编码（notify_send.go 的 ops-oncall /
-- dev-group），地址只从 FEISHU_* 环境变量取。这足够"往一个群发消息"，
-- 但谈不上值班 —— 出了问题不知道"现在是谁在当班"，也就没有问责对象，
-- 升级通知也只是"又一个群消息"而不是"叫到具体的人"。
--
-- 设计取舍：
--   * 只存"谁在哪段时间值班"（shift），不存"轮换规则"（roster）。
--     轮换规则有无数种（大小周、节假日、跳班），先让人把班**排出来**，
--     排班本身可以是手填或脚本生成。规则引擎等真的痛了再做。
--   * 角色沿用 notify.Role：一线 oncall（所有告警进这里）+ 研发 dev（只收升级）。
--   * 联系方式按渠道拆列（im_webhook / email / phone）—— 不同人可能只有部分渠道，
--     不必人人配齐；缺哪个渠道就跳过哪个（发送侧已有此行为）。
--   * starts_at / ends_at 是"这一班"的时间窗，半开区间 [starts_at, ends_at)。
--     后一班在 ends_at 那一刻接手：不会出现"同一瞬间两人都算在班"或"都不在班"。
--   * 允许重叠时段存在（双人值班是合理需求）。同一角色同一时刻多人时**全部返回**，
--     由调用方决定怎么用（发送侧全部通知；升级点名取最早的一个）—— 见 oncall.go
--     的 OnDutyAt，绝不静默只取一个。新建班次与已有班次重叠时会回一个 warning，
--     因为重叠多数是复制粘贴手滑，静默接受会让人以为只排了一班。

CREATE TABLE IF NOT EXISTS core_oncall_shifts (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- 角色：oncall（一线运维）/ dev（研发）
    role       text NOT NULL DEFAULT 'oncall' CHECK (role IN ('oncall', 'dev')),
    -- 人名与邮箱：email 用于邮件渠道，也是"叫到具体的人"的标识
    person     text NOT NULL,
    email      text NOT NULL DEFAULT '',
    -- IM 渠道：可以是个人的机器人 ID，也可以留空用群 webhook（群值班）
    im_webhook text NOT NULL DEFAULT '',
    phone      text NOT NULL DEFAULT '',
    starts_at  timestamptz NOT NULL,
    ends_at    timestamptz NOT NULL,
    note       text NOT NULL DEFAULT '',
    created_by text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    -- 结束必须晚于开始：否则这一班永远不会被"现在"命中，
    -- 而它是**静默失效**的（没有任何报错，只是永远查不到人）。
    CONSTRAINT core_oncall_shift_range CHECK (ends_at > starts_at)
);

-- "现在谁值班"是这个表最主要的查询：按角色 + 时间窗过滤
CREATE INDEX IF NOT EXISTS core_oncall_shifts_window
    ON core_oncall_shifts (role, starts_at, ends_at);

COMMENT ON TABLE core_oncall_shifts IS
    '值班表：谁在哪段时间值班（US-305）。查询"现在谁在班"= 时间落在 [starts_at, ends_at)';
