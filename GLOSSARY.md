# GLOSSARY

本仓库为 single-context（见 `docs/agents/domain.md`）。本文件只收录**在代码里有确切落点**的术语；每个条目给出定义与权威位置，避免同一概念在不同文件里被讲成两套。

术语按「对象」而非字母序排列，因为读这套代码的顺序是从告警到工单。

## 对象

### 规则（rule）

一条评估定义：检测语义（`expr` / `for` / `recover` / `severity` / `labels` …）+ 收敛语义（`notify` / `scope` / `signal`）。DB 为唯一真相源，web 直写，按版本发布（ADR 0003）。

- 权威位置：`internal/core/rules/`（规则中心，规划落点）；`internal/alertengine/rules.go`（评估引擎侧的 Rule）
- 身份字段：`id` 不可改（进 Redis for 状态键与工单 `rule_id`）；`labels` 可改但会改变告警指纹
- 必填的收敛语义只有 `notify`；`scope` / `signal` 可空，空 = 未声明进缺口看板
- 排查手册不是规则字段（原 `runbook` 列已删除），见「排查手册（playbook）」
- 与规则的关系（上游/下游/因果）**不是规则的字段**，是独立的**规则级边**（见下）
- 与 `fault_rule_map` 的关系：glob 匹配已废弃，分诊按规则 ID 读列

### 规则级边（rule edge）

规则与规则之间的有向关系，独立对象：`alert_rule_edges(from_rule, to_rule, kind, scope, note)`，随规则快照一起发布、一起回滚（ADR 0003 §3）。

- 边的 `kind`：`causes`（物理传导）、`suppresses`（上游压下游）、`implies`（同一事实的两个阈值）、`explains` / `masks`（本版只留术语、不开放编辑）
- 边的 `scope` 是**成立条件**（`global` / `same_cluster` / `same_node` / `same_service` / `depends_on`）；没有条件的边会过度归并
- 方向来自 `expr` 的指标语义，**不来自“谁先响”**（采样偏差会得到反向结论）
- 权威位置：`internal/core/incident/engine.go` 的 `related()` / `upstreamChain`、`internal/core/ticket/ingest.go` 的抑制检查
- 取代：类别级 `fault_edges`（已删除）与归并键里的类别位

### 排查手册（playbook）

RCA 调查时注入模型的领域排查知识（该看什么、常见误判）。独立于规则与实例，**不是规则字段**；按告警规则名正则匹配（最多直接带入 2 条），并在依赖组件被探测到异常时按 `depends_on` 补齐组件手册（最多 2 条）。

- 权威位置：`internal/rca/playbook.go`（加载与依赖补齐）、`internal/rca/playbook_admin.go`（校验与管理页读写）；表 `rca_playbook`
- 与规则的关系：只在匹配时引用告警规则名（规则改名会影响正则命中），不随规则版本发布；发布/回滚时会比对旧名命中、新名不再命中的手册并返回 `warnings`（只告警不阻断），不是强一致绑定

### 下一站（next stop）

规则声明的「它劣化下去会先打到哪条症状规则」。**不是列，是从规则级 `causes` 下游推导出来的**：候选是 `notify=ticket` 且边的条件成立的下游规则，运行时按余量/ETA 排序，最前面的一条就是下一站。

- 没有 `causes` 出边、或下游没有 ticket 候选 = 未声明，进缺口看板，不默认“不会变坏”
- 目标阈值运行时从目标规则读取，不在声明里抄副本

### 覆盖缺口（coverage gap）

规则声明的收敛语义缺失（`scope` / `signal` 为空）、或线索规则没有可用下一站时在缺口看板里的呈现口径。空不等于“不会变坏”；兜底猜测只带「低置信」标记进告警、**不进解释**。

### 根因（root cause）

对**一次故障**（不是一条告警）在调查之后的结论，经采纳或验证后才成立。

- 不在规则上定义：规则上标的是**因果位置**（上游 / 下游），是配置期先验，同一条规则在不同故障里位置会变
- 时间轴四段：配置期是「上游位置」→ 告警发生是「信号」→ 建实例是「当前最上游假设（锚点）」→ 调查完成是「候选根因」→ 采纳 / 验证后才是「根因」
- 所以根因只出现在实例/工单的调查结论里，不是规则字段

### 告警（alert）

一条规则在某组标签上的一次 firing。标识是 `fingerprint`，由 `alertengine.Fingerprint(labels)` 计算。

- 权威位置：`internal/alertengine/engine.go`
- 注意：`fingerprint` **不含规则 ID**，而工单指纹 `ticketFingerprint` **含**（`rule.ID + "/" + fp`）。两者不是同一个东西，混用会算错去重。

### 工单指纹（ticket fingerprint）

告警进入工单侧后的并单键，写入 `core_tickets.alert_fingerprint`。

- 权威位置：`internal/alertengine/apptags.go`（`ticketFingerprint`）
- 唯一索引：`core_tickets` 上 `WHERE alert_fingerprint IS NOT NULL AND status <> 'closed'`（`0006_alerts.sql`）
- 推论：同一实例可容纳多张不同 fingerprint 的工单 —— 实例是 1:N，工单是从属。

### 故障实例（incident）

对同一时刻、同一硬边界、语义相关的一组告警的**分组标注 + 派生摘要 + 通知单位**。不是现实实体，没有裁决权（不决定建单/并单、不拦通知、不做父子抑制、不做因果归因），可以重算——分错组只影响展示。

- 权威位置：`internal/core/incident/engine.go`（`MergeKey`、`Decide`）
- 权威决策：`docs/adr/0002-实例层职责与中间件身份.md`（Q1–Q8）
- `merge_key` 两种形态：
  - 集群内：`<维度名>:<值>|<规则 ID>`（ADR 0003 起；原为 `<维度名>:<值>|<故障类别>`，类别概念已删除），维度回退链写死为 `cluster → node → service → namespace`
  - 集群外共享资源：`dep:<kind>:<id>`（故意不带 class）
- 分组键**不是唯一约束**：`merge_key` 只是可重算的标注值（ADR 0002 Q5，去掉 `0036` 的 `core_incidents_live_key` 唯一索引）；「同键只能有一行」的假设不再成立。
- **不是**「一次故障的完整生命周期」——它与工单独立，正常时序是「实例 resolved + 工单 open」。

### 共享资源实例（resource incident / 父）

`merge_key` 形如 `dep:...`、`scope='global'` 的实例，代表一个**集群外**中间件（PG / Redis / MQ）。通常**一张工单都没有**，受影响清单全靠子实例的工单聚合。

- 权威位置：`internal/core/incident/engine.go`（`IsResourceKey`）
- 前提：中间件一律按集群外部处理（ADR 0002 决定二）；`scope=global` 的判定是 `depOf(ev) != ""`，不再要求「`cluster` 为空」。
- 通知语义：**不再抑制子实例**（ADR 0002 Q3 取消了 `ParentIDs > 0 && !IsResource` 的静默分支）。父与子各自按五类必发（首次/成员增加/全部恢复/复发/孤立）通知；父恢复而子仍在响时，父照发 `KindResolved` 且正文分两批。

### 症状实例（symptom incident / 子）

因依赖某个共享资源而受影响的业务实例。在 `core_incident_links` 里是被 `parent_id` 指向的那一端。

- 权威位置：`internal/core/incident/store.go`（`linkIncidents`）
- 通知语义：**照常单独通知**（ADR 0002 Q3）；照旧建单、照旧可见。降噪靠合并到一条通知，不靠不发。

### 锚点（anchor）

实例的判定层级（`anchor_level`）。「锚点只上移不回落」——更靠根因的规则到达时升级已有实例的锚点，不新建实例。

- 权威位置：`internal/core/incident/engine.go`（文件头三条硬规则）
- 锚点取实例内**最靠根因的那条规则**（规则级 `causes` 图的 `Depth`，越小越靠根因）；取代原来的“锚点类别”
- 累计计数：`core_incidents.anchor_up_count`
- `anchor_level` 仍是 `cluster` / `node` / `service` / `namespace`；`core_incidents.fault_class` 列随类别删除后由锚点规则 ID 承担

### 线索（lead）与证据（evidence）

两个不同层级的词，不可混用：

- **线索**：建单侧的档位（内部值 `notify: evidence`），指「单独响时不需要人动手」的告警。它还没有可解释的对象——挂到宿主单之前只是一条待解释的信号。权威位置：规则的 `notify` 字段（ADR 0003）。
- **证据**：线索挂到宿主单之后的角色，用来解释「这张单为什么响」。有宿主单就挂上去，没有就建孤儿单（孤儿单的成员 `role='evidence'`）。

- 权威位置：规则档位 `notify`（ADR 0003 收敛语义列）；`core_ticket_alerts.role` 的 `evidence` 是挂单后的角色，不是档位
- ADR 0002 Q7 删除了 `linkAlert` 里 `roleFor` 的运行时角色降级（「上游当前是否在响」不再影响 role）——「规则级档位」与「运行时角色」这两个一词两义的用法已收束为前者。
- 与「抑制边」同一口径：判据是「**它声明的上游**在响吗」，不是「同集群有没有 infra 在响」
- 类别概念（`fault_class`）已删除（ADR 0003 §7）：不再有「同类即相关」的兜底，规则间是否相关由规则级边显式声明

## 身份与权限

### 团队（team）

身份的归属单元：工单、告警、权限绑定、资源作用域都按团队归属。团队名就是团队标识（如 `serving` / `platform`），建好后不可改名。

- 权威位置：`groups` 表；`internal/auth/teams.go`（团队与成员的唯一写入口：建团队、加/移成员），`internal/core/authz/store.go`（资源作用域、启动期 seed 的 EnsureTeam）、`internal/core/teams_proxy.go`（core → authd 转发）
- 写入口统一：建团队经 core 转发 authd `POST /api/v1/groups`，core 不直写 groups 表；core 转发成功（201）后记 `team.create` 审计
- 成员多对多：一个人可属多个团队，负责人是成员的一种角色（owner），不是独立字段
- 来源（`source`）：`manual` 可手工创建并维护成员；`feishu` / `ldap` 由同步写入、界面只读（见 `docs/identity-source.md`）
- 资源作用域按集群划分：`(集群, namespace)` 归某个团队；同一集群的同名 namespace 只能属于一个团队，不同集群的同名 namespace 可归不同团队；`cluster='*'` 表示所有集群都生效（存量映射的默认值），精确集群优先于通配
- 创建是严格语义：同名团队已存在时报错，不覆盖已有团队

### 飞书绑定（feishu binding）

一个飞书身份（`open_id`）到一个平台账号的映射，落 `users.feishu_open_id`，一个飞书账号最多绑一个用户（部分唯一索引 `idx_users_feishu_open_id`）。

- 用途只有登录（ADR 0009）：扫码 → 按 open_id 找人；首次按邮箱匹配绑定，无匹配且 `FEISHU_JIT` 开启时自动建成员号
- 与团队通讯录同步（`docs/identity-source.md`）是两回事：那是 `groups.source=feishu` 的成员关系同步，将来可共用同一个飞书应用
- JIT 建出的号没有密码（`password_hash` 为非法 bcrypt 串），只能扫码登录；要密码走「重置密码」

## 调查（RCA）

### 调查（finding）

对一张工单或一个故障实例发起的一次根因分析尝试，落库为 `rca_finding` 一行。

- 状态：`pending`（排队）→ `running`（rcad 已领取）→ `done` / `failed`（终态）；`engine` 记 `holmes` | `multi_agent`（领取时即落库）
- 一次调查的正式结论包含 `analysis` / `verdict` / `evidence`，以及多 Agent 引擎下神农产出的自愈提案（`remediation`）
- 采纳（`accepted_at` 非空）是人工动作：采纳之后「候选根因」才成为工单/实例的根因
- 权威位置：`internal/rca/rca.go`（`Finding`）、`rca_finding` 表（`0030_rca.sql`）

### 影子结论（shadow finding）

与正式调查并行、由另一个引擎对**同一份事实包**再算一遍的只读对照结果，落库为 `rca_shadow_finding` 一行（`finding_id + engine` 唯一）。

- 只用于对照展示：不参与采纳、自愈提案、通知、重跑链、生命周期状态
- 引擎双向：过渡期为「正式 multi_agent + 影子 holmes」（旧方向「正式 holmes + 影子 multi_agent」保留可用）；影子引擎必须 ≠ 正式引擎
- 影子不做断点续跑；rcad 启动时把遗留 `running` 的影子记录标 `failed`
- 权威位置：`internal/rca/shadow.go`、迁移 `0064_rca_shadow.sql`

### 租约（lease）与孤儿调查（orphan finding）

- **租约**：rcad 领取调查时写入 `runner_id`（实例标识）并每 10 秒刷新 `heartbeat_at`；它们共同证明「这条 running 调查还有人跑」，也是条件写回（`WHERE runner_id=... AND status='running'`）的依据
- **孤儿调查**：`status='running'` 且心跳超过 `orphan_after_seconds`（默认 120s）的 multi_agent 调查。reaper 回收时：`attempt < max_attempts` → 重置 `pending`（保留同一 finding id）由下一个 rcad 重领；`attempt >= max_attempts` → 落 `failed` 并写 `rca_failed` 时间线
- 只对 multi_agent 引擎启用；Holmes 不续跑（旧清理逻辑保留）
- 权威位置：`internal/rca/resume.go`、迁移 `0065_rca_resume.sql`

### 断点续跑（resume）与 checkpoint

- **checkpoint**：rca-agent 用 LangGraph `AsyncPostgresSaver` 把图状态按 superstep 落到独立 schema `rca_agent`；序列化白名单显式声明 `app.schemas.contract` 下的 pydantic 模型
- **thread**：`thread_id = request_id`（即 finding id）；影子 multi_agent 用 `finding_id + ":shadow"`
- **续跑**：孤儿重领后同一 `request_id` 再次调 `/v1/investigate`：有 checkpoint 且 `next` 非空 → 从下一个未完成节点继续（已完成节点不重跑）；超过 `resume_window_minutes` 或 `graph_version` 不匹配 → 丢弃旧 thread 从头跑；已完成 → 幂等返回缓存结果
- **粒度**：节点内中断重跑该节点；并行三侦探（烛阴/谛听/后土）属同一 superstep，整组重跑
- **清理**：不提供 HTTP 删除接口；rca-agent 的 TTL 清理按 `checkpoint_ttl_hours`（默认 24h）删除整 thread
- 权威位置：`rca-agent/app/runtime.py`、`rca-agent/app/graph/workflow.py`（`GRAPH_VERSION`）、`rca-agent/app/main.py`、ADR 0004

### 运行期配置（rca_runtime_config）

断点续跑的 4 个可调参数（单行表，DB 为唯一真相源，页面「配置管理 → 根因调查」读写）：

| 参数 | 默认 | 区间 | 作用 |
|---|---|---|---|
| `orphan_after_seconds` | 120 | 30–3600 | 心跳超过它判定孤儿 |
| `max_attempts` | 3 | 1–10 | 领取次数上限；超过后中断不再重排，落 failed |
| `resume_window_minutes` | 30 | 1–1440 | checkpoint 超过它不续跑，从头重跑 |
| `checkpoint_ttl_hours` | 24 | 1–720 | thread 的 checkpoint 保留时长，到期清理 |

- 不走环境变量、不设独立功能开关：生效边界是 `RCA_ENGINE=multi_agent`
- 生效：rcad 每个 tick 读（30s 缓存）；rca-agent 续跑窗口/TTL 清理直接读表
- 权威位置：`internal/rca/runtime_config.go`、`internal/core/config_api.go`（`GET/PUT /api/v1/config/rca`）、`web/src/views/Config.vue`、ADR 0004

## 状态

### 三层状态机（互相独立）

| 层 | 表 | 取值 | 谁改变它 |
|---|---|---|---|
| 告警 | `core_ticket_alerts.status` | `firing` / `resolved` | 系统（告警事件驱动） |
| 工单 | `core_tickets.status` | `open` / `in_progress` / `resolved` / `closed` | **只有人**（`Close` 允许暴力关闭） |
| 实例 | `core_incidents.status` | `open` / `resolved` / `closed` | 系统：事实结束（sweep，ADR 0001/0002）+ 超时收尾（`ExpireStale`） |

关键不变量：**告警恢复不改工单状态**（`onResolved` 只加评论）。「状态由人决定，告警只记事实」。

### 事实结束（fact-end）

「该实例下所有告警都不再 firing」。由**独立 sweep**（约 30s 周期）按实例统计 `core_ticket_alerts.status='firing'` 数归零判定，命中即 `MarkResolved` + `notifyResolved`（`KindResolved`）。

- 见 `docs/adr/0001-收敛不丢通知.md` §1、`docs/adr/0002-实例层职责与中间件身份.md` 决定三
- 触发点选 sweep（不挂 `onResolved`）：一条实例的告警分散在多张工单上，`onResolved` 每次只处理一个指纹，容易漏也容易重。
- 与下面这个必须区分。

### 账本结束（ledger-end）

`ExpireStale` 的 4 小时无活动超时。作用是**把长期无活动的实例退场**，不是「故障真的结束了」——收尾**不发** `KindResolved`。

- 权威位置：`internal/core/incident_expire.go`（`incidentExpireAfter = 4 * time.Hour`）
- 不要用它做「已恢复」通知的依据。

### 抖动（flap）

人已把单标为 `resolved` 之后，同一 fingerprint 在 15 分钟内又 firing。

- 权威位置：`internal/core/ticket/flap.go`
- `FlapCooldown = 15 * time.Minute`，硬编码，页面只读（`alert_policy_api.go`）
- 判据比较的是**人的动作时刻**与告警相位，不是抖动周期 —— 这是 15 分钟这个数的论证与实际作用对象不一致之处。

### 复发（recur）

故障结束过、又回来了。与抖动不同，它是**真故障**（过了冷却期，`FlapActionFor` 返回 `FlapReopen`）。

- 通知：**必须说话**，且进入新代际 `Round+1`，通知文案注明「复发」（ADR 0001 §2、ADR 0002 Q3）
- 判据是**故障状态转换**（实例 `KindResolved` 发过之后再出现 firing），不是 `IncidentEvent.Created`
- 阈值：任一 firing 即算复发，不要求整轮子实例全部结束（ADR 0002 决定三）
- 累计计数：`core_incidents.recur_count`（新列）
- 自动重开仍**不累加** `reopen_count`（只有人工 `Reopen` 会）

## 通知

### 代际（round）

同一实例的「第几轮故障」。进入去重键，用来区分「同一轮内重试」与「跨轮必发」。

- 权威位置：`internal/core/notify/dispatcher.go`（`dedupKey`、`Event.Round`）
- 故障实例的通知也用：每一轮故障一个代际号，`KindResolved` 之后再 firing 即 `Round+1`（ADR 0001 障碍 1、ADR 0002 Q3）
- 现状：`core_notify_log` 无清理任务，键永久有效 —— 没有代际号时同实例第二次 firing 会被永久丢弃

### 通知粒度（notification granularity）

一次通知覆盖多少个工单。降噪靠**合并到实例粒度**，不靠「不发」。

- 权威位置：`internal/core/incident_escalate.go` 文件头注释
- `MIN(severity)` / `MAX(acknowledged_at)` 的聚合查询即为一对多的直接证据

## 时间窗清单

四个窗，档位、来源、可改性各不相同。

| 窗 | 值 | 作用对象 | 可改性 | 权威位置 |
|---|---|---|---|---|
| 状态型合并窗 | 2 小时 | 实例吸收新告警 | 代码常量 | `incident/engine.go` `DefaultWindow` |
| 事件型合并窗 | 20 分钟 | 重启/OOM 类聚合 | 代码常量（来自 `faulttree.EventWindow`） | `incident/engine.go` `DefaultEventWindow` |
| 抖动冷却 | 15 分钟 | 已解决单是否重开 | 代码常量，页面只读 | `ticket/flap.go` `FlapCooldown` |
| 实例超时收尾 | 4 小时 | 无活动实例退场 | 代码常量 | `incident_expire.go` `incidentExpireAfter` |
| 升级时长 | S1 5m / S2 15m / S3 0 | 未确认 → 升研发 | **页面可配** | `notify/dispatcher.go` `DefaultPolicies` |

## 发布域（release）

### 发布应用（release app）

发布域的一等对象：一套「自己的 gitops 仓库（repoURL + branch + 生效文件）+ 两侧生效 key 与 Argo CD 应用 + 一组组件」的登记。不是代码仓库，也不是 Argo CD Application，而是平台库 `release_apps` 表里一条记录；页面向导新建/编辑，不再手改 `releaseApps` 配置（配置只是初始种子）。

- 权威位置：`docs/prd/07-Kargo发布集成-PRD.md` §2A.3、`release_apps` 表（迁移待建）
- 两个版本模式：`locked`（一组版本锁在一张单里，单组件是其退化）/ `independent`（每组件独立 key、独立进度）
- 组件从仓库配置读：所选生效文件里的 `chartVersion` 结构 + Argo CD `platform.io/*` 注解

### 生效文件（effective file）

发布应用在 gitops 分支里改的那一个 yaml（`release_apps.repo.file`）。**不手填**：先连接仓库（连通探测）→ 从仓库返回的 yaml 文件列表里选 → 再读组件；改仓库/分支/凭据后连接作废、已选文件清空。候选列表只列「含 `chartVersion` 键、路径不含 secret/credential、不在 `.git/` `templates/` `charts/` 下」的 yaml（上限 200）；列表不对就重连刷新，没有手填逃生口。

### 发布仓库凭据（release repo credential）

应用级 gitops 仓库的访问凭据（PAT / 用户名+密码 / SSH deploy key），与「发布应用」一一对应（`app_id` 为键）。

- 不是 K8s Secret：凭据明文只在保存请求里传一次，**用主密钥加密（AES-256-GCM）后存平台库独立表 `release_app_credentials`**；`release_apps.repo.auth` 只存 `{mode, username, source}`，**永不回显**（只回 `hasCredential`）
- 默认传输 `ssh`（集群到 github 只通 22）；`token`/`basic` 留给内网 https 仓。编辑时明文框留空 = 不改，改凭据走 `PUT /api/v1/release-apps/{id}/credential`（不存在「留空 = 删除」）
- 权威决策：`docs/adr/0006-发布仓库凭据加密入库.md`（为什么不是 K8s Secret、不是纯引用；v0.10 补充 SSH 默认 / 留空语义 / 主密钥降级）

### 主密钥（master key / KEK）

加密「发布仓库凭据」的那把密钥（`RELEASE_SECRET_KEY`，32 字节）。走 out-of-band：helm values → `ops-hub-secret` → env，**不进数据库、不进页面**；丢失 = 所有密文解不开、需要重填凭据。`key_version` 记在凭据行里用于轮换。

### 一次提交、两次同步（one commit, two syncs）

发布单的一次发布只产生 **一个 git commit**（同时把 `next` 与 `main` 两侧生效 key 写成目标版本）+ **两次 Argo CD sync**：先 sync 小流量侧 Application，观察通过并人工放行后再 sync 主侧 Application。业务 Application 的 `syncPolicy.automated` 已关闭（ADR 0007），`succeeded` 后才「两次 commit + 自动同步」的老模型作废。

- git key 是**目标版本**，Argo CD `status.sync.revision` 是**已同步版本**；`observing` 期间主侧两者不同（目标 0.8.0 / 已同步 0.7.0）——页面与判据都按「已同步版本」。
- 单侧应用（无 next 侧，见「单侧发布」）退化为**一次提交、一次同步**：一次 commit 只写 `main` key + 一次 sync 主侧（ADR 0008）。
- 权威位置：`docs/prd/07-Kargo发布集成-PRD.md` §2 / §5.2、`docs/adr/0007-关闭业务应用自动同步由平台触发sync.md`

### 同步闸门（sync gate）

审批放行真正起作用的位置（v0.11）：平台持 `ARGOCD_SYNC_TOKEN` 调 `POST /api/v1/applications/{name}/sync` 的两次时机（start 后 sync 小流量侧；`release:approve` 后 sync 主侧）。gitops 的 commit 只写「目标状态」，不调 sync 不会生效；红线「平台只读 status」相应改为「只读 status + 仅调 sync」。

### 单侧发布（single-side release）

**没有小流量侧（next 侧）的发布应用**的发布方式：`values.yaml` 的 `chartVersion` 下没有 `next` 键 → 扫描器 `NextKey` 留空、发布应用 `sides.next` 两个字段都为空（`release.IsSingleSide`）；有 `next` 键即两侧应用（判定只看键在不在，不看值是否相等）。

- 流程退化为：`approved --start--> promoting_main --main_converged--> succeeded`，**不经过** `promoting_next` 与 `observing`，没有观察窗、L4 判据、人工放行；start 仍需人工触发，一次 commit 只写 `main` key + 一次 sync 主侧。
- 失败 / 重试 / 回滚只涉主侧（`current_leg=main`，`retry_main`，回滚只恢复 main 旧值 + 只 sync 主侧）；commit message 单侧用 `main`（`release(authsphere): main 0.3.2 (...)`）。
- 落地检查：`sides.next` 全空合法（只校验 main），半填判 bad；`independent` 暂不支持单侧。
- 权威决策：`docs/adr/0008-支持无next侧发布.md`；权威位置：`internal/core/release/scan.go`、`state.go`（`StartState`）、`types.go`（`IsSingleSide`）、`checks.go`、`internal/core/release_exec.go`

## 节点四元组（netflow）

节点上「哪个进程连了哪个 IP:端口」的去重观测记录，用来补 Istio/OTel HTTP 边看不到的
直连 TCP 依赖（MySQL/Redis 等），最终汇总成**服务动态拓扑**（ADR 0010）。

### 四元组（quadruple）

一条**边**的身份：`(proto, direction, src_ip, dst_ip, dst_port)` —— **源端口不参与
边身份**（重连换临时端口，含端口会把一条边拆成 N 行；`count` = 窗口内该边的连接
次数，`src_port` 只是首见样本），再加方向（`out` = TCP `SYN_SENT` 出向，
`in` = `SYN_RECV` 入向）。节点只报**去重边**（`count` + `first_seen_ms`/`last_seen_ms`），
不报原始事件流。

- 本版仅采 TCP（`SYN_SENT` / `SYN_RECV`）；UDP/DNS 与 LISTEN 暂不做
- 挂载点是 `raw_tp/inet_sock_set_state`，不是 `tcp_connect`（后者入口时 `skc_num`
  未分配，sport 恒 0，四元组缺一块）
- 权威位置：`agent/bpf/netflow.bpf.c`、`agent/src/netflow.rs`、
  `internal/core/netflow_api.go`、迁移 `0070_netflow.sql`

### 采集窗口（window）

agent 每 `window_sec`（默认 60s，单窗口上限 2000 条边）在内核里采一批事件，
聚合去重后一次上报。**平台只存当前边状态，不存窗口流水**（0073）：一条边一行、
上报覆盖更新——表大小 = 全网活跃边数（与时间无关），`count` = 最近窗口的连接
次数，`last_seen` 不再刷新 = 依赖消失，查询按「最近 N 分钟活跃」过滤。
边有三层生命周期（不物化 bool，行内只存 `last_seen` 事实、查询时算）：
**活跃**（≤15 分钟有流量）→ **空闲**（保留，低频依赖不消失）→ 7 天没动静由
prune 删除。

- 边唯一键：`(hostname, proto, direction, src_ip, dst_ip, dst_port)`（不含源端口，
  0072；覆盖更新幂等，0073）
- 两层开关（ADR 0010）：**平台开关** `core_netflow_config.enabled` 随心跳下发
  （配置页 / `PUT /api/v1/config/netflow`）；**本机刹车** `OPS_HUB_NETFLOW=0` 强制禁用
  单台机器、优先于平台开关。拿不到明确指令一律不采（fail-closed）
- 权威位置：`internal/core/netflow_api.go` 的 `handleAgentNetflows` / `handleSaveNetflowConfig`、
  `agent/src/netflow.rs` 的 `WINDOW_SEC` / `MAX_FLOWS`

### 归属证据（attribution evidence）

随边一起上报的「这条连接是谁发起的」线索：`pid` / `comm` / `cgroup_id` / `uid`。
节点只知道自己看到的 IP 与进程；把 `cgroup_id` → Pod、ClusterIP → Service 的翻译
**在平台做**（只有平台有跨集群的映射数据）。

- `comm[cgroup]` 是本版第一个可用来认服务的字段；`cgroup_id` 是后续翻译 Pod 的键
- 权威位置：`agent/bpf/netflow.bpf.c` 的 `flow_event`、`core_agent_netflows` 表的
  `pid/uid/comm/cgroup_id` 列
