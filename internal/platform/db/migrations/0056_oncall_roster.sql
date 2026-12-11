-- 0056_oncall_roster.sql —— 值班轮换规则（PRD 02 · E3 / US-305，实施计划 #7 后半）
--
-- 0044 建了 core_oncall_shifts（"谁在哪段时间值班"），但**只存班次、不存规则**，
-- 所以现在只能一班班手排或脚本灌。本迁移补上"轮换规则"：写一条规则，平台按
-- 固定间隔把班次铺出来。
--
-- 为什么轮换规则要落库、而不是"排班时算一遍写进 shifts 就完事"：
--   ① 铺班是**增量**的。规则写完只铺一段（horizon），之后要能继续往下铺；
--      规则不落库的话，下一次铺班就没有"该按什么间隔、谁在谁后面"的依据。
--   ② 页面要回答"下一班是谁" —— 那是从规则现算的，不是从已铺的班次里查
--      （班次可能还没铺到那么远，查出来是空，而"没人排班"与"还没铺到"
--      是两件完全不同的事）。
--   ③ 成员换人（A 离职换 B）要能改**规则**，而不是去改几十条已生成的班次。
--
-- 设计取舍：
--   * **规则与班次分两张表**，班次是规则的产物。产物落库（shifts）是因为
--     通知侧要按"此刻在班"查；规则落库（rosters）是因为要能续铺与改成员。
--     合成一张的话，"改规则"会连带重写历史班次 —— 历史交接记录被改写，
--     事后复盘"当时是谁值班"就查不到了。
--   * 交接时刻**不单独存一列**：它必然等于 anchor_at 的时刻（间隔固定，
--     后续槽位都是 anchor + k×间隔）。多一列就多一处可能与 anchor 不一致的
--     东西，而两者不一致时谁对没人能回答。中国域名无夏令时，本地时刻不会漂。
--   * **跳过日期（skip_dates）只表达"这天不排班"，不改变轮次下标**。
--     另一种做法是"跳过时让下一个人顶上"（顺延），但那样"今天该谁"取决于
--     历史上跳过过哪几天 —— 一条隐藏状态，事后没人能重算出来。本实现的
--     判据只有 (anchor, 间隔, 下标) 三个数，随时可复现。
--   * roster_id 允许为空：**人工排的班次不受规则管辖**，铺班也绝不碰它们
--     （见下面的部分唯一索引）。

CREATE TABLE IF NOT EXISTS core_oncall_rosters (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),

    -- 角色沿用 0044 的值域：oncall（一线，可收电话）/ dev（研发，只收 IM）
    role          text NOT NULL DEFAULT 'oncall' CHECK (role IN ('oncall', 'dev')),

    -- 规则名（页面上用来辨认，如「一线运维值班」）。同一角色可以有多条规则
    -- （例如"工作日白班""周末班"各一条）—— 允许重叠，与 0044 的班次同一口径。
    name          text NOT NULL,

    -- 每人值班的时长（秒）。用秒而不是"周/天"枚举：真实排班里既有按周轮
    -- （604800），也有按天（86400）、按 12 小时（43200）的，枚举会把后两种
    -- 挡在门外，而它们只是同一个东西的不同刻度。
    unit_seconds  integer NOT NULL CHECK (unit_seconds > 0),

    -- 轮换起点：第 0 个槽位从这里开始，第 k 个槽位 = [anchor + k×间隔, anchor + (k+1)×间隔)。
    -- 它同时决定了**交接时刻**（见上面"设计取舍"）。
    -- 半开区间：与 0044 的班次口径一致，交接那一刻恰好由下一班接手。
    anchor_at     timestamptz NOT NULL,

    -- 跳过的日期（'YYYY-MM-DD' 字面量，按 anchor 的本地日历日比较）。空数组 = 不跳。
    -- 只在这些日期上**不生成班次**，不改轮次下标（见上面"设计取舍"）。
    --
    -- 用 text[] 而不是 date[]：pgx 对 `[]string` 是原生支持，`date[]` 要另行
    -- 处理；更关键的是**语义更准** —— 这是一组日历日字面量（"12 月 25 日不排班"），
    -- 不带时刻也不带时区，转成 date 再由 driver 转回 Go 的 time.Time，
    -- 反而多一层"哪个时区算这一天"的歧义。
    --
    -- 格式由 CHECK 兜住，不靠调用方自觉：格式写错的日期**匹配不上任何一天**，
    -- 于是那天照常排班 —— 而排班人以为已经跳过（静默失效）。正则与 Go 侧
    -- `parseSkipDates` 是同一口径的**近似**（DB 认 02-31 这种不存在的日期，
    -- Go 侧用 time.Parse 拒掉）；偏差方向是"DB 放行、应用层报错并有明确文案"，
    -- 而不是"DB 静默接受、运行时永远匹配不上"。
    skip_dates    text[] NOT NULL DEFAULT '{}'
                  CHECK (array_to_string(skip_dates, ',')
                         ~ '^([0-9]{4}-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])(,|$))*$'),

    -- 每次铺班往前铺多少天。写死了 30 天这种常量的话，想一次铺一个季度
    -- 就只能改代码；给成一列，页面上可调。
    horizon_days  integer NOT NULL DEFAULT 30 CHECK (horizon_days > 0),

    enabled       boolean NOT NULL DEFAULT true,
    note          text NOT NULL DEFAULT '',
    created_by    text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

-- 轮换成员：**idx 就是轮换顺序**（0 号值第 0 轮，1 号值第 1 轮…）。
-- 用一张表而不是把成员塞进 jsonb/数组：联系方式是四个字段一组，
-- 塞进 jsonb 后"某个人的 IM 填错了"要在页面里按字符串改，没有任何校验。
CREATE TABLE IF NOT EXISTS core_oncall_roster_members (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    roster_id  uuid NOT NULL REFERENCES core_oncall_rosters(id) ON DELETE CASCADE,

    -- 轮换序号。UNIQUE(roster_id, idx) 保证顺序不重复 —— 两条 idx=1 的话
    -- "第 1 轮是谁"有两个答案，而页面只会显示其中一个。
    idx        integer NOT NULL CHECK (idx >= 0),

    person     text NOT NULL,
    email      text NOT NULL DEFAULT '',
    im_webhook text NOT NULL DEFAULT '',
    phone      text NOT NULL DEFAULT '',

    CONSTRAINT core_oncall_roster_member_uniq UNIQUE (roster_id, idx)
);

CREATE INDEX IF NOT EXISTS core_oncall_roster_members_roster
    ON core_oncall_roster_members (roster_id, idx);

-- 班次表补上"这条班次是哪条规则生成的"。
--
-- 三件事同时靠它：
--   ① 区分人工班次（NULL）与生成班次 —— **铺班绝不覆盖人工班次**，
--      判据就是这一列，不是"note 里写了轮换"这种字符串约定。
--   ② 幂等：部分唯一索引 + ON CONFLICT DO NOTHING，重复铺班不产生重复行。
--   ③ 删规则时能定位到"要清掉哪些未开始的生成班次"。
--
-- ON DELETE SET NULL 而不是 CASCADE：删规则**不该连带删掉历史交接记录**
-- （"上个月 3 号谁值班"是审计事实）。未开始的那些由代码在删规则前清掉
-- （见 rosters.DeleteRoster），走的不是外键级联。
ALTER TABLE core_oncall_shifts
    ADD COLUMN IF NOT EXISTS roster_id uuid REFERENCES core_oncall_rosters(id) ON DELETE SET NULL;

-- 生成时的**规则名快照**。
--
-- 为什么快照而不靠 JOIN 现查：规则会改名，甚至会被删掉。上一行 roster_id 在
-- 删规则后变成 NULL，此时"这班是哪个规则铺的"就彻底没了 —— 而它正是复盘
-- "为什么那天排了这个人"的唯一线索。与 0054 的 inputs 冻结快照同一口径。
ALTER TABLE core_oncall_shifts
    ADD COLUMN IF NOT EXISTS roster_name text NOT NULL DEFAULT '';

-- 同一条规则在同一时刻只铺一班。
-- 部分索引（WHERE roster_id IS NOT NULL）是必须的：人工班次 roster_id 为 NULL，
-- 若把 NULL 也算进来，同一时刻的人工班次之间就会互相冲突 —— 而"双人值班"
-- 是 0044 明确允许的合理需求。
CREATE UNIQUE INDEX IF NOT EXISTS core_oncall_shifts_roster_slot_uniq
    ON core_oncall_shifts (roster_id, starts_at) WHERE roster_id IS NOT NULL;

COMMENT ON TABLE core_oncall_rosters IS
    '值班轮换规则（US-305）：按固定间隔把班次铺出来。判据只有 (anchor_at, unit_seconds, 下标) 三个数，随时可复现"今天该谁"';
COMMENT ON COLUMN core_oncall_rosters.anchor_at IS
    '轮换起点，同时决定交接时刻（不单独存交接时刻：多一列就多一处可能与 anchor 不一致的值）';
COMMENT ON COLUMN core_oncall_rosters.skip_dates IS
    '跳过日期：只在这些日期不生成班次，**不改变轮次下标**（改下标会让"今天该谁"依赖历史，事后无法重算）';
COMMENT ON TABLE core_oncall_roster_members IS
    '轮换成员，idx 即轮换顺序（UNIQUE(roster_id, idx) 保证"第 N 轮是谁"只有一个答案）';
COMMENT ON COLUMN core_oncall_shifts.roster_id IS
    '生成该班次的规则；NULL = 人工排班。铺班只写生成班次，绝不覆盖人工班次';
COMMENT ON COLUMN core_oncall_shifts.roster_name IS
    '生成时的规则名快照：规则改名或删除后，历史班次仍能看出它是哪个规则铺的';
