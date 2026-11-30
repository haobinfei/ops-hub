-- 主键统一 uuid（约定 B：业务标识如 core_busi_groups.id 保留 text，
-- 但纯技术流水表/绑定表的自增 id 全部改 uuid）。
--
-- 这些 id 都没有外键引用，只用于排序/定位，改成 uuid 是安全的。
-- 数据是测试数据，直接清空重建，不做回填。

ALTER TABLE login_events      DROP CONSTRAINT IF EXISTS login_events_pkey;
ALTER TABLE core_audit        DROP CONSTRAINT IF EXISTS core_audit_pkey;
ALTER TABLE core_role_bindings DROP CONSTRAINT IF EXISTS core_role_bindings_pkey;
ALTER TABLE core_alert_events DROP CONSTRAINT IF EXISTS core_alert_events_pkey;
ALTER TABLE core_ticket_events DROP CONSTRAINT IF EXISTS core_ticket_events_pkey;

TRUNCATE login_events, core_audit, core_role_bindings, core_alert_events, core_ticket_events;

ALTER TABLE login_events      ALTER COLUMN id DROP DEFAULT;
ALTER TABLE core_audit        ALTER COLUMN id DROP DEFAULT;
ALTER TABLE core_role_bindings ALTER COLUMN id DROP DEFAULT;
ALTER TABLE core_alert_events ALTER COLUMN id DROP DEFAULT;
ALTER TABLE core_ticket_events ALTER COLUMN id DROP DEFAULT;

-- bigserial 的底层 sequence 删掉，换成 uuid 默认值
ALTER TABLE login_events      ALTER COLUMN id TYPE uuid USING gen_random_uuid();
ALTER TABLE core_audit        ALTER COLUMN id TYPE uuid USING gen_random_uuid();
ALTER TABLE core_role_bindings ALTER COLUMN id TYPE uuid USING gen_random_uuid();
ALTER TABLE core_alert_events ALTER COLUMN id TYPE uuid USING gen_random_uuid();
ALTER TABLE core_ticket_events ALTER COLUMN id TYPE uuid USING gen_random_uuid();

ALTER TABLE login_events      ALTER COLUMN id SET DEFAULT gen_random_uuid();
ALTER TABLE core_audit        ALTER COLUMN id SET DEFAULT gen_random_uuid();
ALTER TABLE core_role_bindings ALTER COLUMN id SET DEFAULT gen_random_uuid();
ALTER TABLE core_alert_events ALTER COLUMN id SET DEFAULT gen_random_uuid();
ALTER TABLE core_ticket_events ALTER COLUMN id SET DEFAULT gen_random_uuid();

ALTER TABLE login_events      ADD PRIMARY KEY (id);
ALTER TABLE core_audit        ADD PRIMARY KEY (id);
ALTER TABLE core_role_bindings ADD PRIMARY KEY (id);
ALTER TABLE core_alert_events ADD PRIMARY KEY (id);
ALTER TABLE core_ticket_events ADD PRIMARY KEY (id);
