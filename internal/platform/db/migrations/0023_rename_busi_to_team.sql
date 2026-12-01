-- 把 busi_* 这套历史命名统一成 team_*。
--
-- 0016 已经把「业务组」这个概念合并掉了（团队是唯一身份），但标识符还留着
-- busi_group_*：读代码的人容易以为还有个叫业务组的独立东西，写文案时还会把
-- busi_group 直译成「业务组」，虚构出一个已不存在的概念。
--
-- 这里只改名字，不动数据语义。全部用 DO 块包起来：
--   - 幂等：重复跑不会报错（ArgoCD 重试 sync 时很常见）
--   - 容错：表/列不存在就跳过（alertengine_event_log 甚至没有建表语句）

DO $$
BEGIN
    -- 1) 表：core_busi_group_ns → core_team_ns
    --    列在 0016 里已经改成 team_name，只剩表名是旧的。
    IF to_regclass('public.core_busi_group_ns') IS NOT NULL
       AND to_regclass('public.core_team_ns') IS NULL THEN
        ALTER TABLE core_busi_group_ns RENAME TO core_team_ns;
    END IF;

    -- 2) 列：busi_group_id → team_name
    IF EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_schema = 'public' AND table_name = 'core_tickets'
                 AND column_name = 'busi_group_id') THEN
        ALTER TABLE core_tickets RENAME COLUMN busi_group_id TO team_name;
    END IF;

    IF EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_schema = 'public' AND table_name = 'core_alert_events'
                 AND column_name = 'busi_group_id') THEN
        ALTER TABLE core_alert_events RENAME COLUMN busi_group_id TO team_name;
    END IF;

    -- 这张表只在 alertengine/logsink.go 里 INSERT，没有建表语句（可能手工建过），
    -- 不存在就跳过。
    IF EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_schema = 'public' AND table_name = 'alertengine_event_log'
                 AND column_name = 'busi_group') THEN
        ALTER TABLE alertengine_event_log RENAME COLUMN busi_group TO team_name;
    END IF;
END $$;

-- 3) 权限作用域枚举：'busi_group' → 'team'
--    值本身表示「团队作用域」，名字却还叫 busi_group，是同一类误导。
--    CHECK 约束要先摘掉才能改值，改完再装回去。
ALTER TABLE core_role_bindings
    DROP CONSTRAINT IF EXISTS core_role_bindings_scope_type_check;

UPDATE core_role_bindings SET scope_type = 'team' WHERE scope_type = 'busi_group';

ALTER TABLE core_role_bindings
    ADD CONSTRAINT core_role_bindings_scope_type_check
    CHECK (scope_type IN ('global', 'team'));

-- 4) 旧索引名顺手改掉（不改也能跑，纯粹为了搜索结果干净）
DO $$
BEGIN
    IF to_regclass('public.idx_bgns_team') IS NOT NULL
       AND to_regclass('public.idx_team_ns_team') IS NULL THEN
        ALTER INDEX idx_bgns_team RENAME TO idx_team_ns_team;
    END IF;
    IF to_regclass('public.idx_core_tickets_group') IS NOT NULL
       AND to_regclass('public.idx_core_tickets_team') IS NULL THEN
        ALTER INDEX idx_core_tickets_group RENAME TO idx_core_tickets_team;
    END IF;
END $$;
