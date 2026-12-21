# 告警触发清单 · 参考淘宝电商微服务实践

> **定位**：参考淘系电商核心交易链路的服务域划分与中间件体系（Sentinel / DRDS / Tair / RocketMQ / Tengine / 鹰眼全链路），整理一份可直接配置到监控系统的告警触发清单。承接上一轮「核心库连接打满」的话题，§1 是完整触发链。
>
> **与 ops-hub 对齐**：规则 ID 复用 `docs/proposals/0001-规则级因果图草案.md` 中已存在的规则；淘系特色组件（Sentinel / DRDS / Tair / RocketMQ / Tengine / 业务指标）标注为「新增」，需先分配 ID 并写入规则库。
>
> **口径**：指标名以实际 exporter 为准；阈值是起步值，必须按线上基线校准；`for` / 窗口沿用草案与 `docs/prd/05-告警收敛实施计划.md` 的既定值。
>
> **⚠️ 2026-12-21 注（状态与边界）**：本文是**规划稿**，不是现状描述。
> - §1 的 18 条规则 ID 与真实规则库（gitops `alerting/rules/*.yaml`）**全部对得上**（已核 49/49）；
> - §2–§5 的淘系组件（Sentinel / DRDS / Tair / RocketMQ / Tengine / 业务指标）在仓库与规则库里**均不存在**，全部是「待分配 ID、待入库」。
> - 「掩码(masks)」「`implies`」是草案里提出的关系类型，**代码里未落库**（`fault_edges.kind` 只允许 `causes` / `suppresses`）。
> - `page` 已删除（0039），文中「才 page」的措辞一律理解为「以 `ticket` 建单 + 高严重度升级叫人」。

---

## 0. 怎么读这张清单

### 0.1 分层（沿用规则级因果图草案）

| 层 | 含义 | 典型故障类别 |
|---|---|---|
| L0 | 硬件 / 内核 | node |
| L1 | 容器 / 进程 | k8s |
| L2 | 控制面 | k8s |
| L3 | 中间件 | dependency |
| L4 | 应用运行时 | service |
| L5 | 服务 SLO / 入口流量 | service / traffic |

### 0.2 严重度与角色（沿用 ops-hub 现状）

- **严重度**：S1 立刻叫人（5 分钟未确认升研发 + IM/电话）、S2 建单并 15 分钟升级、S3 只发 IM 不升级。
- **角色**：`ticket` 建单；`evidence` 只解释「为什么响」、不单独建单（有宿主单就挂上去，没有就建证据暂存孤儿单）。
  - `page` 已在迁移 0039 删除，叫不叫人由**实例严重度**决定，不是规则上的开关。
- **因果定位**：`根因` / `传导` / `症状` / `掩码(masks)`。掩码最危险——A 让 B 的指标失真，B 看起来正常不等于没问题。
- **收敛原则**：症状告警（L5）才建单叫人（`ticket` + 高严重度升级），根因告警（L0–L3）做 ticket / evidence；**父子不互相抑制**（ADR 0002 Q3 已取消「只发父、抑制子」）：父与子各自按「首次/成员增加/全部恢复/复发/孤立」五类必发，降噪靠把同一实例内的成员合并成一条通知。

---

## 1. 核心库连接打满：完整触发链（本次重点）

一次连接打满通常同时响 15+ 条规则。下表按物理传导顺序排列，不按 observed 时刻——`for` 长的规则（PG 连接数 300s）一定比 `for` 短的（5xx 2m）晚到，按到达时间定向会得出「5xx 导致 PG 慢」的反向结论。

| 规则 ID | 规则名 | 触发条件 | 层 | 类别 | 严重度 | 角色 | 定位 |
|---|---|---|---|---|---|---|---|
| `9a7b1d3f5e28` | 事务悬挂占连接 | `pg_stat_activity` 中 `state='idle in transaction'` 占比 > 20%，持续 5m | L3 | dependency | S2 | ticket | 根因 |
| `5e2f8a6c4b03` | PG 长事务 | `pg_stat_activity_max_tx_duration > 600s` | L3 | dependency | S2 | ticket | 根因 |
| `9a2af6af9b0b` | PG 死锁 | `rate(pg_stat_database_deadlocks[5m]) > 0` | L3 | dependency | S2 | ticket | 根因 |
| `e9b3328f3a7b` | PG 写入耗时过高 | `pg_stat_database_blk_write_time` P99 > 200ms，`for 180s` | L3 | dependency | S2 | evidence | 根因 |
| `ae2b20585288` | PG 读取耗时过高 | `pg_stat_database_blk_read_time` P99 > 200ms，`for 180s` | L3 | dependency | S2 | evidence | 根因 |
| `6101e5452ea7` | PG 提交能力见顶 | `rate(pg_stat_database_xact_commit[5m])` 相对基线降 > 50% | L3 | dependency | S1 | ticket | 根因 |
| `29d7d21eac82` | PG 连接数 >0.8 | `pg_stat_database_numbackends / max_connections > 0.8`，`for 300s` | L3 | dependency | S2 | ticket | 传导 |
| `7b49d16c0ccc` | PG 连接数 >0.95 | 同上 > 0.95 | L3 | dependency | S1 | ticket | 传导（`implies` 上一条，别双建单） |
| `bb98de32244e` | PG 不可用 | 探针失败 / `pg_up == 0`，持续 1m | L3 | dependency | S1 | ticket | 根因 |
| `5d89051c7ccd` | PG 复制延迟 | `pg_replication_lag > 30s` | L3 | dependency | S2 | evidence | 传导 |
| `420256e7b075` | 连接池排队过久 | HikariCP `threadsAwaitingConnection > 0` 持续 2m | L4 | service | S2 | evidence | 传导 |
| `8bb98f27d13c` | 连接池等待超时 | `rate(hikaricp_connection_timeout_total[5m]) > 0` | L4 | service | S1 | ticket | 症状 |
| `a198f00bff0d` | P95 延迟过高 | `histogram_quantile(0.95, ...http_server_requests_seconds_bucket) > 1s` | L4 | service | S2 | evidence | 症状 |
| `10eeaa96c7e6` | 错误日志突增 | `rate(log_error_total[5m])` 超基线 3σ | L4 | service | S3 | evidence | 症状 |
| `8e993debf33d` | 单服务 5xx 突增 | `sum by(service)(rate(http_requests_total{status=~"5.."}[2m])) > 0.05` | L5 | service | S1 | ticket | 症状 |
| `1b5684f143e5` | serving 5xx | 入口 `service="gateway"` 5xx 率 > 0.05，`for 5m` | L5 | service | S1 | ticket | 症状 |
| `2d6c9e4a8f17` | 网关 5xx | Tengine/Nginx `upstream` 5xx 率 > 0.05 | L5 | traffic | S1 | ticket | 症状 |
| `65754b61e321` | 入口流量中断 | `sum(rate(http_requests_total[1m]))` 降 > 90%（分母塌缩，比例失真） | L5 | traffic | S1 | ticket | 症状 |

### 1.1 收敛后的实际通知行为

按 `docs/adr/0001-收敛不丢通知.md` 与草案的因果边，这 18 条不会发 18 次：

1. `9a7b1d3f5e28` / `5e2f8a6c4b03` / `9a2af6af9b0b` / `e9b3328f3a7b` 命中 → 升级为故障实例锚点（根因类别）。
2. `29d7d21eac82` → `420256e7b075` → `8bb98f27d13c` → `8e993debf33d` → `1b5684f143e5` → `2d6c9e4a8f17` 是 `causes` 链，下游全部降为 evidence/症状实例。
3. `7b49d16c0ccc` 与 `29d7d21eac82` 是 `implies`，进 `related()` 但不重复建单。
4. 若同集群多个业务服务同时 5xx，且证据门（`core_app_dependencies`）确认它们都依赖该 PG → 归到同一个**共享资源父实例**（`dep:postgresql:<id>`，中间件一律按集群外部处理，见 ADR 0002 决定二）；子实例仍各自保留，不再被父抑制。
5. 最终值班面收到的通知：**父实例聚合通知（受影响应用清单 = 子实例工单）+ 子实例实际变化（新增成员/恢复）时按需单发 + 根因类别升级留痕**——不是「1 条也没有子」，也不是「每个 app 一条重复」。

### 1.2 两条必须写进规则的「禁止边」

- `91d0026436d6 库存耗尽 409` × `1b5684f143e5 serving 5xx`：409 是业务规则拒绝，HTTP 状态码与 5xx 不相交，共现只是同一波流量。
- `59bf2f39f53b Redis 内存 >0.85` × `e9b3328f3a7b PG 写入耗时过高`：两个独立资源，共现说明同一应用同时压了两处，不互为因果。

---

## 2. 淘宝服务域的业务 SLO 告警（新增，需分配规则 ID）

淘系核心交易链路的服务划分。业务指标告警是**唯一该建单叫人（`ticket` + 升级）的信号**——技术告警再准，也要落到「用户能不能下单」。

| 服务域 | 规则名 | 触发条件 | 严重度 | 角色 | 备注 |
|---|---|---|---|---|---|
| 网关入口 | 入口支付成功率跌破 SLO | `sum(rate(pay_success[5m])) / sum(rate(pay_total[5m])) < 0.995`，`for 2m` | S1 | ticket | 错误预算燃烧，最高优先级 |
| 交易域 | 下单成功率突降 | 成功率 < 基线 - 3σ 或绝对值 < 0.99，`for 2m` | S1 | ticket | 承接 §1 的 serving 5xx |
| 交易域 | 下单 RT P99 超标 | `histogram_quantile(0.99, order_create_seconds) > 3s` | S2 | ticket | 超时即等效失败 |
| 订单域 | 订单创建失败率 | `rate(order_create_total{status="fail"}[5m]) > 0.01` | S1 | ticket | 库写入失败的直接业务体现 |
| 支付域 | 支付回调积压 | RocketMQ `consumer_lag > 10000` 持续 3m | S1 | ticket | 见 §3.3 |
| 库存域 | 库存扣减失败率 | `rate(stock_deduct_total{status="fail"}[5m]) > 0.005` | S1 | ticket | 注意与 409 业务拒绝区分 |
| 商品域 | 商品详情可用性 | `rate(item_detail_total{status=~"5.."}[2m]) > 0.01` | S2 | ticket | 大促期间升 S1 |
| 营销域 | 优惠计算超时 | `rate(promo_calc_timeout[5m]) > 0.01` | S2 | evidence | 非核心链路，降级即可 |
| 会员域 | 登录成功率 | `rate(login_total{status="success"}[5m]) / rate(login_total[5m]) < 0.99` | S2 | ticket | 独立服务域 |
| 全链路 | 交易额同比骤降 | 同比同时段 > -30%，`for 5m` | S1 | ticket | 大促期间必须配基线 |

---

## 3. 中间件层（L3 / dependency）

### 3.1 DRDS / TDDL / 数据库（复用草案 ID）

§1 已覆盖核心库连接打满的主链。补充淘宝分库分表场景特有的规则：

| 规则 ID | 规则名 | 触发条件 | 严重度 | 角色 |
|---|---|---|---|---|
| `692da6897506` | 数据库体积过大 | `pg_database_size` 同比增速外推 30d 超阈值 | S3 | ticket |
| `6d4074d123da` | 数据库 4 小时内写满 | `predict_linear(pg_tablespace_size[1h], 4*3600) >= 可用空间` | S1 | ticket |
| `042c03dddd4c` | 数据库 WAL 写满 | `predict_linear(pg_wal_size[30m], 3600) >= max_wal_size` | S1 | ticket |
| 新增 | DRDS 逻辑库连接池打满 | `drds_pool_active / drds_pool_max > 0.9`，`for 2m` | S1 | ticket |
| 新增 | 分库连接倾斜 | 单个物理分库连接数 > 其他分库均值 3 倍 | S2 | evidence |
| 新增 | 慢 SQL 突增 | `rate(pg_slow_query_total[5m]) > 基线 5 倍` | S2 | ticket |

### 3.2 Tair / Redis（复用草案 ID）

| 规则 ID | 规则名 | 触发条件 | 严重度 | 角色 | 定位 |
|---|---|---|---|---|---|
| `cde5b106bee9` | Redis 集群异常 | `redis_cluster_state != ok` | S1 | ticket | 根因（CLUSTERDOWN 时 `redis_up` 仍为 1） |
| `f4613c047575` | Redis 槽位丢失 | `redis_cluster_slots_ok < 16384` | S1 | ticket | 根因 |
| `9b0974ec8263` | Redis 不可用 | `redis_up == 0` | S1 | ticket | 根因 |
| `cf4006829084` | Redis 拒绝连接 | `rate(redis_rejected_connections_total[5m]) > 0` | S1 | ticket | 症状 |
| `59bf2f39f53b` | Redis 内存 >0.85 | `redis_memory_used_bytes / maxmemory > 0.85` | S2 | ticket | 根因 |
| `6b2d3f749735` | Redis 连接数 >0.85 | `redis_connected_clients / maxclients > 0.85` | S2 | evidence | 传导 |
| `f832aa3c2557` | 键驱逐速率过高 | `rate(redis_evicted_keys_total[5m]) > 0` | S2 | evidence | 传导（同步操作阻塞命令） |
| `155f35d6757b` | Redis 命令延迟过高 | `redis_latency_p99 > 50ms` | S2 | evidence | 症状 |
| `4d3cbe9ece45` | Redis 刚刚重启 | `redis_uptime_in_seconds < 600` | S3 | evidence | 掩码：时钟异常会误报此条 |
| 新增 | Tair 缓存命中率骤降 | `hit_rate < 0.9` 且降幅 > 20% | S2 | ticket | 击穿/雪崩信号 |

### 3.3 RocketMQ（新增）

| 规则名 | 触发条件 | 严重度 | 角色 |
|---|---|---|---|
| 消息堆积 | `rocketmq_consumer_lag > 10000` 持续 3m | S1 | ticket |
| 消费失败率 | `rate(consume_failed_total[5m]) > 0.01` | S2 | ticket |
| 死信队列增长 | `increase(rocketmq_dlq_total[10m]) > 0` | S2 | ticket |
| 发送失败率 | `rate(produce_failed_total[5m]) > 0.001` | S1 | ticket |

### 3.4 Nacos / 服务发现（新增）

| 规则名 | 触发条件 | 严重度 | 角色 |
|---|---|---|---|
| 服务实例批量下线 | 5m 内健康实例数降 > 30% | S1 | ticket |
| 配置变更失败 | `rate(config_publish_failed[5m]) > 0` | S2 | ticket |

---

## 4. 应用运行时（L4 / service）

| 规则 ID | 规则名 | 触发条件 | 严重度 | 角色 |
|---|---|---|---|---|
| `15aef7f99224` | panic / fatal | `rate(go_panic_total[5m]) > 0` 或 Java fatal 日志 | S1 | ticket |
| `de4dab492447` | 副本零流量 | `rate(http_requests_total[5m]) == 0` 且副本 Ready | S2 | evidence |
| `5f6a95f59e15` | 单副本流量倾斜 | 单副本 QPS > 均值 2 倍 | S2 | ticket |
| 新增 | Sentinel 限流触发 | `rate(sentinel_block_total[1m]) > 0` | S2 | evidence | 
| 新增 | Sentinel 降级触发 | `sentinel_degrade_state == 1` | S1 | ticket |
| 新增 | Sentinel 熔断打开 | `sentinel_circuit_breaker_open == 1` | S1 | ticket |
| 新增 | 业务线程池耗尽 | `thread_pool_active / thread_pool_max > 0.95`，`for 2m` | S1 | ticket |
| 新增 | Full GC 频繁 | `rate(jvm_gc_pause_seconds_count{action="endOfMajorGC"}[5m]) > 0.1` | S2 | evidence |
| 新增 | 重试风暴 | `rate(retry_total[5m]) / rate(request_total[5m]) > 0.2` | S1 | ticket |

> **重试风暴**必须单独监控：客户端重试会把半死的库彻底打死，且它同时放大 §1 的每一条规则。

---

## 5. 容器 / 控制面 / 基础设施（L0–L2）

复用草案规则 ID，完整清单见 `docs/proposals/0001-规则级因果图草案.md` §4.1/§4.2。关键条目：

| 规则 ID | 规则名 | 触发条件 | 严重度 | 角色 | 定位 |
|---|---|---|---|---|---|
| `6a42b34fc571` | 主机 CPU 饱和 | `node_pressure_cpu_waiting > 0` | S2 | evidence | 根因 |
| `ff6bfa35ac0c` | 主机内存饱和 | 可用内存 < 10% | S2 | evidence | 根因 |
| `e4c7daf3e158` | 节点磁盘 IO 饱和 | `rate(node_disk_io_time_seconds_total[5m]) > 0.9` | S2 | evidence | 根因 |
| `f8b785ca2ed6` | 主机磁盘将满 | `predict_linear(node_filesystem_avail_bytes[1h], 4*3600) < 0` | S2 | ticket | `implies` 下一条 |
| `454e071ed109` | 主机磁盘空间不足 | `node_filesystem_avail / size < 0.15` | S1 | ticket | 与 pgdata/WAL 挂载点联动 |
| `e3b6c9e2d047` | conntrack 将满 | `nf_conntrack_entries / limit > 0.8` | S2 | ticket | **掩码**：网卡仍 up，只表现为连接超时 |
| `a5b2a3f6570e` | 主机发生 OOM | `increase(node_vmstat_oom_kill[5m]) > 0` | S2 | ticket | 根因 |
| `3c90159c4cca` | 容器 CPU 被节流 | `rate(container_cpu_cfs_throttled_seconds_total[5m]) > 0.1` | S2 | evidence | 传导 |
| `118fc03357af` | 容器内存逼近 limit | `working_set / limit > 0.9` | S2 | evidence | 传导 |
| `3de25176a922` | 容器被 OOMKilled | `increase(kube_pod_container_status_restarts_total{reason="OOMKilled"}[20m]) > 0` | S1 | ticket | 连续 3 次 → S1 |
| `01e7a4334070` | Pod 反复重启 | 窗口内重启次数分档：1~3 evidence / 4~10 ticket / >10 S1 | 分档 | 分档 | 事件型，窗口 20m |
| `7a094b6feb16` | 副本不足 | `available_replicas / desired_replicas < 0.5` | S1 | ticket | 传导 |
| `ca225cc54c26` | 服务无可用实例 | `available_replicas == 0` | S1 | ticket | 传导 |
| `7c1e0a5b3d21` | CoreDNS 解析失败 | `rate(coredns_dns_responses_total{rcode="SERVFAIL"}[5m]) > 0` | S2 | ticket | 会导致下游拿不到地址 |
| `e2a5b8d1c936` | 节点时钟异常 | `abs(node_timex_offset_seconds) > 1` | S2 | ticket | **掩码**：让 Redis uptime 误报「刚重启」 |

---

## 6. 告警收敛配置建议

| 场景 | 配置 | 依据 |
|---|---|---|
| PG 连接数 0.8 / 0.95 | 标 `implies`，进 `related()` 不重复建单 | 同一指标两个阈值 |
| 磁盘将满 / 磁盘不足 | 标 `implies`，二选一保留 | 同一事实的不同时间点 |
| conntrack 将满 → 网卡 down | 标 `masks`，RCA 先查 conntrack 再查网卡 | 网卡指标看不见 |
| 时钟异常 → Redis 刚重启 | 标 `masks`，别真去重启 Redis | uptime 被时钟污染 |
| 多个业务服务同时 5xx | 证据门确认共同依赖 → 共享资源父实例（父子各自通知，不抑制） | `dep:` 键不依赖「影响了谁」 |
| 库存 409 × serving 5xx | 禁止边，不建 `causes` | 业务拒绝不产生 5xx |
| Redis 内存 × PG 写慢 | 禁止边，不建 `causes` | 独立资源共现 |
| Pod 重启 / OOM / 探针失败 | 事件型窗口 20m，按次数分档 | `faulttree.EventWindow` |
| 数据质量告警（缺失维度率） | 只发一线，绝不给电话 | 是「该安排人修」不是「系统在烧」 |

---

## 7. 落地检查清单

- [ ] 新增规则先分配 12 位规则 ID，写入 `fault_rule_map`（`notify` 只放行 `ticket` / `evidence`，`page` 已删除）。
- [ ] 每条规则配全维度：cluster / node / service / namespace；维度取不到时宁可多建单，不要吞别人的告警。
- [ ] 在 `fault_edges` 中声明上游类别，证据门才能判断「它声明的上游在响吗」，而不是「同集群有没有 infra 在响」。
- [ ] `masks` / `implies` / 禁止边三类关系同时登记，否则模型会把共现凑成因果边。
- [ ] 用 `docs/prd/05-告警收敛实施计划.md` §三的既定参数：升级 S1 5m / S2 15m / S3 不升级；抖动冷却 15m；事件窗口 20m。
- [ ] 回放历史故障验证：根因先到 / 症状先到两种顺序都应收敛到同一个父实例（见草案 §1 的采样偏差论证）。
- [ ] 阈值上线前跑两周影子模式，统计与人工处置的一致率；一致率 < 80% 不开放一键采纳。
