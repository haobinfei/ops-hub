-- 故障树（简化版）：故障类别 + 因果边。
--
-- 不搬 portal 的完整树引擎（2600 行），只做「分类 + 归因」：
--   分类（fault_class）：规则名 → 故障类别（节点/控制面/依赖/服务/流量）
--   归因（role）：因果边 from → to，from 成立时 to 的告警降为 evidence
--
-- 配置存 DB（页面可改，不发版），进程内存缓存 + 轮询失效，对齐 portal 的取舍。

-- 1) 故障类别（树节点）。层级分两类：根因层（infra）与症状层（app）。
CREATE TABLE IF NOT EXISTS fault_classes (
    id          text PRIMARY KEY,           -- node / k8s / dependency / service / traffic
    name        text NOT NULL,              -- 中文名：节点 / 控制面 / 依赖 ...
    layer       text NOT NULL DEFAULT 'app' CHECK (layer IN ('infra', 'app')),
    action      text NOT NULL DEFAULT '',   -- 处置动作（谁处置、做什么）
    notify      text NOT NULL DEFAULT 'page' CHECK (notify IN ('page', 'ticket', 'evidence')),
    description text NOT NULL DEFAULT '',
    position    int  NOT NULL DEFAULT 0     -- 画布/列表排序
);

-- 2) 因果边：from 类别成立时，to 类别的告警降级为证据。
CREATE TABLE IF NOT EXISTS fault_edges (
    id    text PRIMARY KEY,
    "from"  text NOT NULL REFERENCES fault_classes(id) ON DELETE CASCADE,
    "to"    text NOT NULL REFERENCES fault_classes(id) ON DELETE CASCADE,
    kind  text NOT NULL DEFAULT 'causes' CHECK (kind IN ('causes')),
    note  text NOT NULL DEFAULT '',
    UNIQUE ("from", "to")
);

-- 3) 规则名 → 故障类别。用 glob 模式匹配（* 通配），页面可覆盖。
CREATE TABLE IF NOT EXISTS fault_rule_map (
    pattern    text PRIMARY KEY,            -- glob 模式，如 "serving*" / "主机*"
    fault_class text NOT NULL REFERENCES fault_classes(id) ON DELETE CASCADE
);

-- 内置默认分类：覆盖现有 85 条规则。只 seed 一次（表为空时），之后页面可改。
INSERT INTO fault_classes (id, name, layer, action, notify, description, position) VALUES
    ('node',       '节点',       'infra', '运维：重启 kubelet、扩盘、摘除节点', 'page', '服务器硬件/系统层故障', 1),
    ('k8s',        '控制面',     'infra', '运维：查 etcd/apiserver/scheduler',   'page', 'K8s 控制面（etcd/apiserver/调度）', 2),
    ('dependency', '依赖',       'infra', '基础设施：查 PG/Redis 状态',          'page', '数据库/中间件（PostgreSQL/Redis）', 3),
    ('service',    '服务',       'app',   '业务：查应用代码/配置',               'page', '业务应用（5xx/P95/OOMKilled）', 4),
    ('traffic',    '流量与容量', 'app',   '业务：查流量/副本/容量',              'page', '流量倾斜、副本、容量耗尽', 5)
ON CONFLICT (id) DO NOTHING;

INSERT INTO fault_edges (id, "from", "to", kind, note) VALUES
    ('node-service',       'node',       'service', 'causes', '节点故障 → 上面的 Pod 报 5xx/OOMKilled'),
    ('node-traffic',       'node',       'traffic', 'causes', '节点故障 → 流量中断/倾斜'),
    ('k8s-service',        'k8s',        'service', 'causes', '控制面故障 → 调度/网络异常'),
    ('dependency-service', 'dependency', 'service', 'causes', 'PG/Redis 慢 → 服务 5xx/P95 升高'),
    ('dependency-traffic', 'dependency', 'traffic', 'causes', 'PG/Redis 挂 → 入口流量中断')
ON CONFLICT ("from", "to") DO NOTHING;

INSERT INTO fault_rule_map (pattern, fault_class) VALUES
    ('主机*', 'node'),
    ('节点*', 'node'),
    ('磁盘*', 'node'),
    ('etcd*', 'k8s'),
    ('apiserver*', 'k8s'),
    ('scheduler*', 'k8s'),
    ('controller-manager*', 'k8s'),
    ('CoreDNS*', 'k8s'),
    ('证书*', 'k8s'),
    ('*证书*', 'k8s'),
    ('PostgreSQL*', 'dependency'),
    ('Redis*', 'dependency'),
    ('*数据库*', 'dependency'),
    ('*PG *', 'dependency'),
    ('serving*', 'service'),
    ('*panic*', 'service'),
    ('*5xx*', 'service'),
    ('*流量*', 'traffic'),
    ('*零流量*', 'traffic'),
    ('*倾斜*', 'traffic'),
    ('*入口*', 'traffic')
ON CONFLICT (pattern) DO NOTHING;
