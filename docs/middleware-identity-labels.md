# 中间件身份标签规范（采集侧与规则侧要照做的四件事）

**结论先说**：中间件（PG、Redis 及其他）一律按集群外共享资源建模，身份**只认两个标签**
`middleware_kind` / `middleware_id`。采集侧（gitops 仓库）只负责把这两个标签打上去，
规则侧只负责按这两个标签选。两者缺一，配套代码（`depOf` / `scopeOf` / 依赖证据门）就只能走兜底。

本规范是 [ADR 0002](adr/0002-实例层职责与中间件身份.md) 决定二的落地清单，口径以该 ADR 为准。

## 一、身份标签（唯一来源）

| 标签 | 含义 | 取值例 |
|---|---|---|
| `middleware_kind` | 小写枚举，与 `core_app_dependencies.dep_kind` 同值 | `postgresql` / `redis` |
| `middleware_id` | **稳定逻辑实例 id**（云 RDS 实例 id / CNPG cluster 名 / Redis 簇名） | `pg` / `redis-cluster` |

不许拿来当身份的：`instance`（exporter 抓取地址 `<podIP>:9187`，pod 重建即变）、
`pod` / `pod_ip`、`cluster`（只代表谁在采集）、`served_app`（是依赖证据，不是身份）。
`middleware_role` / `provider` / `region` 等只做展示。

## 二、采集侧要做的四件事

### 1. exporter 抓取对象 relabel 出身份标签（最高优先）

写法与 Prometheus 完全同形（VM 原生 CRD 也认 `relabelings`）。静态值用 `targetLabel + replacement`：

```yaml
relabelings:
  - targetLabel: middleware_kind
    replacement: postgresql
  - targetLabel: middleware_id
    replacement: pg
```

动态值用 `sourceLabels` + `regex`。**不要**从 `pod` / `instance` 派生 `middleware_id`——那等于把身份
绑到会漂移的抓取地址上。

各落点（gitops 仓库）：

| 目标 | 文件 | 现状 | 要加 |
|---|---|---|---|
| PG 内置指标（CNPG `cnpg_*`） | `pg-ha/10-postgresql-cluster.yaml` 的 `pg-cnpg-metrics`（PodMonitor，端口 `metrics`） | Prometheus CRD，**2026-12-15 test 集群改 VM 原生 CRD 后已无消费者**，需迁为 `VMPodScrape` 放进 `templates/85-test-vm-stack.yaml` 的 `extraObjects`（与 redis 同处） | `middleware_kind: postgresql`、`middleware_id: pg` |
| PG 兼容探针（`pg_up`） | 同文件 `pg-exporter-metrics`（ServiceMonitor，端口 `metrics`） | 同上，需迁为 `VMServiceScrape` | 同上 |
| Redis Cluster（datastore） | `templates/85-test-vm-stack.yaml` 的 `redis-metrics`（VMServiceScrape，ns `datastore`，selector `app: redis-cluster`，边车在 `test-datastore/datastore.yaml`） | 已迁 VM CRD，无 relabel | `middleware_kind: redis`、`middleware_id: redis-cluster` |
| Redis（local 集群共享实例，bitnami chart） | `templates/69-redis.yaml` 的 `metrics.serviceMonitor`（ns `redis`） | local 已停采（`65-monitoring.yaml` `prometheus.enabled: false`），标签先补齐备将来恢复 | `middleware_kind: redis`、`middleware_id: redis` |

> 迁移那两条不是可选项：规则读 `pg_up{...}`，抓取对象不被任何 Agent 消费时指标就是空的，
> 规则会恒不触发（静默失效），补标签之前先把抓取对象搬到能生效的地方。

### 2. 规则 PromQL 按标签选，不再写 `cluster="k8s-test"`

`cluster` 是采集者身份不是资源身份；写死它，换集群/加实例规则就失效。
把中间件序列的选择器统一改成身份标签，**保留指标自带的业务维度**（`datname` / `db` / `state` 等）：

```diff
- pg_up{cluster="k8s-test"} == 0
+ pg_up{middleware_kind="postgresql", middleware_id="pg"} == 0

- sum(pg_stat_activity_count{cluster="k8s-test"}) / max(pg_settings_max_connections{cluster="k8s-test"}) > 0.95
+ sum(pg_stat_activity_count{middleware_kind="postgresql", middleware_id="pg"})
+   / max(pg_settings_max_connections{middleware_kind="postgresql", middleware_id="pg"}) > 0.95

- redis_up{cluster="k8s-test"} == 0
+ redis_up{middleware_kind="redis", middleware_id="redis-cluster"} == 0
```

待改的规则都在 `alerting/rules/serving.yaml` 与 `coverage-gaps.yaml`（`pg_*` / `redis_*` 指标的那些）。
注意区分：`pg_pool_*` 是**应用连接池**指标（带 `namespace` / `service`），不属于中间件实例，
不要加身份标签；`pg_stat_activity_*` / `pg_settings_*` / `pg_up` / `redis_*` 属于中间件实例。

### 3. 每条规则显式写 `recover`

现状：4 个规则文件 85 条规则，**0 条**写了 `recover`，全靠 `alertengine.DefaultRecover = 5m` 兜底。
缺省只是兜底不能当配置——防抖时长要看得见才改得对。规范：

- 所有规则显式写 `recover:`。S1 写 `"120s"`（或 60~120s）；S2 / S3 写 `"300s"`。
- `recover: "0"` 会被 `LoadRules` 直接判校验失败（恢复通知接线后 0 会催生抖动假「复发」），别写。
- 语法同 `for:`（`"300s"` / `"5m"` / 裸秒数都认）。

### 4. Redis `served_app` 标注依赖方（只在能诚实标注时）

`deps_collect.go` 用 `sum by (instance, middleware_id, served_app) (redis_connected_clients)`
找「谁在连这个 redis」。**`served_app` 不是 exporter 原生指标**，它只能来自抓取侧的静态标签。

- **专用实例**（一个 exporter 只服务一个 app）：在抓取对象上打 `served_app: <app_id>`
  （`<app_id>` 与 catalog 的 `app_id` 同名，如 `serving`）。
- **共享实例**（当前 `redis-cluster` 是 serving 各服务共用一个簇）：**不要打**。静态标签只能写一个值，
  写错会让证据门把别的 app 判成「没连过」直接挡掉合并，比缺证据更糟。
  共享实例的依赖关系走 `core_app_dependencies` 人工登记（`source='manual'`，该入口目前无代码，见待办）。
- PG 侧不靠标签：`application_name` 是客户端真实上报的连接名，应用方在建连接池时把
  `application_name` 设为 catalog 的 `app_id` 即可（pgx 是 `pool.Config.ConnConfig.RuntimeParams["application_name"]`）。

## 三、验收（做完上面四条在 VictoriaMetrics 上跑）

1. `count by (middleware_kind, middleware_id) (pg_up) == 1` —— 每个逻辑实例恰好一个值。
2. `count by (middleware_kind, middleware_id) (redis_up)` —— 与集群节点数对得上，且两个标签都非空。
3. `core_app_dependencies` 里 `dep_id` 等于对应 `middleware_id`，`last_seen` 在 10 分钟内。
4. 触发一次测试告警后，`core_alert_events.labels` 含 `middleware_kind` 与 `middleware_id` 两个键；
   `core_incidents` 出现 `scope='global'`、`merge_key='dep:postgresql:pg'`

## 四、本仓（ops-hub）侧的对应关系

| 代码 | 读的东西 | 标签缺了会怎样 |
|---|---|---|
| `internal/core/ticket/ingest.go` `depOf` | `middleware_kind` → `middleware_id` | kind 缺：按规则名子串兜底并打 debug 日志；id 缺：退到 `instance`（漂移） |
| `depOf` / `scopeOf` | 同上 | 判不出 dep 就落回 `cluster:<name>`，跨集群共享父实例路径不成立 |
| `internal/core/deps_collect.go` | `middleware_id`、`application_name` / `served_app` | `dep_id` 全空 → 依赖表空 → 证据门 `Known=false` 降级放行 |
| `internal/core/incident/engine.go`（`compatible`） | `scope=global` | 带了 `cluster` 会挡掉跨集群业务实例 |
