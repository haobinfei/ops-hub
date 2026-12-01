# 作业域：经 agent 下发的设计与实现

**结论先说**：作业下发**不走 SSH，全部走服务器 agent 的出站长轮询**。平台不主动连任何被管机器，
agent 主动来拿任务、执行、回传。执行留在目标机所在机房本地，跨机房的只有几百字节的控制消息。

本文回答三个问题：功能边界在哪、数据怎么落、agent 那边要改成什么样。

---

## 0. 一句话边界

作业域只做一件事：**把「一个模板 + 一组参数 + 一批目标」变成逐台机器可追溯的执行结果**。

它**不**做：监控采集（node_exporter）、配置管理（那是 Ansible/Salt 的活）、交互式终端
（要交互式 shell 请走堡垒机，不要塞进作业域）。

---

## 1. 为什么是 agent 而不是 SSH

| | SSH | agent |
|---|---|---|
| 连接方向 | 平台 → 机器（要入站） | 机器 → 平台（只出站） |
| 多机房 | 依赖平台所在机房到每个机房的链路 | 执行在本地机房，控制消息小且可重试 |
| 凭据 | 机房数 × 业务域数 套密钥，轮换要跨团队协调 | 每机一个 secret，跟着机器走 |
| 授权 | 靠"谁能拿哪把钥匙"隐式表达 | 平台侧显式判定（`authz` engine 已支持按 busi_group 过滤） |
| 长任务 | 连接断 = 不知道执行了没有 | 服务端持有状态，断线可续 |

**代价也要认**：

1. 装机是前置工程——不走 SSH，第一台 agent 怎么上机器必须有另一条路径（镜像预置 / 内网
   yum·apt 源 / 已有配置管理 / 堡垒机手工装一次）。这条流程不通，方案落不了地。
2. 传输层要自己写：租约、至少一次投递、幂等、日志分块、中止、版本兼容。SSH 这些是白送的。
3. agent 若以 root 运行，平台就等于握着一条通往所有机器的 RCE 通道，安全责任 100% 在自己
   这边（见 §8）。

---

## 2. 总体结构

```
              ┌──────────────── 平台 (cored) ────────────────┐
 发起/审批 ──▶ │ core_job_runs ──▶ core_job_tasks（每目标一条） │
              │        ▲                    │                 │
              │        │             任务队列（PG）           │
              └────────┼────────────────────┼────────────────┘
                       │ 回传日志/退出码      │ ① 出站 long-poll 取任务
                       │                    ▼
              ┌────────┴───────── 服务器 (ops-hub-agent) ─────┐
              │  心跳线程（30s，独立于执行）                   │
              │  poll 线程 ──▶ 执行器（内置模块 / shell）      │
              └───────────────────────────────────────────────┘
```

三条硬约束：

1. **平台永远不发起对被管机器的连接**。没有 SSH、没有反向端口、没有跳板机。
2. **心跳线程与执行线程必须分开**。长作业跑 10 分钟期间心跳不能停，否则 3 分钟判离线 →
   任务被重派 → 同一台机器重复执行（这是这套设计最容易踩的雷）。
3. **一个目标一条 task**。不把"批量成功/失败"压成一个状态，否则失败后无法单机重跑。

---

## 3. 执行器模型：模块优先，shell 受限

模板的 `executor` 只有两种（k8s 执行器以后再加，复用同一套 run/task 模型）：

| executor | 形态 | 风险 | 谁能用 |
|---|---|---|---|
| `module` | 编译进 agent 的固定动作，`: 参数` | 可评估，可 dry-run | 按角色授权 |
| `shell` | 模板里写死的脚本（不接受自由文本） | 高 | 仅 sre + 双人审批 |

**为什么优先模块**：`module` 的输入是结构化参数，能校验、能 dry-run、能预估影响面；
`shell` 是"平台下发任意 root 命令"，风险等级和 SSH 一样，只是换了条通道。

先做模块形态不是洁癖，是因为**模块化之后审批单才能写出"影响什么"**——审批人看到
"清理 redis-0 上 prefix=session: 的 key，预计 8204 个"，才敢批；看到一段 shell 只能闭眼批。

`module` 的注册方式（编译期，不可运行时注入）：

```rust
// agent/src/modules/mod.rs
trait Module {
    fn name(&self) -> &'static str;              // "redis.flush_prefix"
    fn params(&self) -> &'static [ParamSpec];    // 参数 schema，服务端据此渲表单
    fn needs_root(&self) -> bool;
    fn dry_run(&self, p: &Params) -> Result<String>;   // 必填：不落盘，只报影响面
    fn run(&self, p: &Params, out: &LogSink) -> Result<i32>;
}
```

`dry_run` 是**强制实现**的。没有 dry-run 的模块不允许进作业库——"先看看会发生什么"
是运维敢用这套系统的前提。

---

## 4. 数据模型

五张表 + `core_agents` 扩三列。命名跟现有 `core_*` 一致。

### 4.1 模板

```sql
CREATE TABLE core_job_templates (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name         text NOT NULL,
    executor     text NOT NULL,                    -- module | shell
    spec         jsonb NOT NULL,                   -- {"module":"redis.flush_prefix"} / {"script":"..."}
    params       jsonb NOT NULL DEFAULT '[]',      -- 参数 schema（前端渲表单、服务端校验）
    risk         text NOT NULL DEFAULT 'mid',      -- low | mid | high
    approve      jsonb NOT NULL DEFAULT '{}',      -- {"mode":"none|single|dual","roles":["sre"]}
    version      int  NOT NULL DEFAULT 1,
    enabled      bool NOT NULL DEFAULT true,
    created_by   text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);
```

改模板时 `version+1`。**run 存 spec 快照**，不靠 join 回模板——否则半年后改一次模板，
所有历史记录的解释都变了。

### 4.2 一次发起（run）

```sql
CREATE TABLE core_job_runs (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    title        text NOT NULL,
    template_id  uuid REFERENCES core_job_templates(id),
    executor     text NOT NULL,
    spec         jsonb NOT NULL,                   -- 提交时的快照
    params       jsonb NOT NULL,
    targets      jsonb NOT NULL,                   -- ["host-a","host-b"] 快照
    requester    text NOT NULL,
    requester_id uuid,
    reason       text NOT NULL DEFAULT '',
    risk         text NOT NULL DEFAULT 'mid',
    state        text NOT NULL DEFAULT 'pending',  -- 见 §7
    approval_id  text NOT NULL DEFAULT '',
    idem_key     text NOT NULL DEFAULT '',         -- 防重复提交
    batch_size   int  NOT NULL DEFAULT 1,          -- 同时跑几台
    fail_fast    bool NOT NULL DEFAULT false,      -- 一台失败就停
    timeout_sec  int  NOT NULL DEFAULT 600,
    cancel_requested bool NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now(),
    started_at   timestamptz,
    finished_at  timestamptz
);
CREATE UNIQUE INDEX uniq_runs_idem ON core_job_runs (idem_key) WHERE idem_key <> '';
```

### 4.3 每个目标一条（task）

```sql
CREATE TABLE core_job_tasks (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id       uuid NOT NULL REFERENCES core_job_runs(id) ON DELETE CASCADE,
    target_host  text NOT NULL,
    state        text NOT NULL DEFAULT 'queued',   -- 见 §7
    attempt      int  NOT NULL DEFAULT 0,
    lease_until  timestamptz,
    agent_id     text NOT NULL DEFAULT '',
    exit_code    int,
    error        text NOT NULL DEFAULT '',
    cancel_requested bool NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now(),
    started_at   timestamptz,
    finished_at  timestamptz
);

-- agent 取任务的扫描面：只扫 queued
CREATE INDEX idx_tasks_ready ON core_job_tasks (target_host, created_at) WHERE state = 'queued';
CREATE INDEX idx_tasks_run ON core_job_tasks (run_id);
```

**不要**在 `target_host` 上建"活跃任务唯一索引"。互斥如果用唯一约束表达，插入时会报冲突，
而正确的语义是"排队等着，别报错"。互斥条件写在取任务的 SQL 里（见 §5.2）。

### 4.4 日志

```sql
CREATE TABLE core_job_logs (
    task_id  uuid NOT NULL REFERENCES core_job_tasks(id) ON DELETE CASCADE,
    seq      int  NOT NULL,
    stream   text NOT NULL DEFAULT 'out',          -- out | err | info
    line     text NOT NULL,
    ts       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, seq)
);
```

保留期 30 天（定时清理）。要更久就落对象存储，别把 PG 当日志库使。

### 4.5 agent 身份（替换全局 token）

```sql
ALTER TABLE core_agents
    ADD COLUMN agent_id     text NOT NULL DEFAULT '',   -- 稳定标识，注册时分配
    ADD COLUMN secret_hash  text NOT NULL DEFAULT '',   -- sha256(secret)，不存明文
    ADD COLUMN capabilities jsonb NOT NULL DEFAULT '[]',-- ["module:redis.flush_prefix","shell"]
    ADD COLUMN max_parallel int NOT NULL DEFAULT 1,
    ADD COLUMN enrolled_at  timestamptz;
CREATE UNIQUE INDEX uniq_agents_agent_id ON core_agents (agent_id) WHERE agent_id <> '';
```

**为什么必须换掉全局 `AGENT_TOKEN`**：现在 `agents_api.go` 用一个全局 token 认证注册。做心跳
够用，做下发不行——拿到任意一台机器的 token，就能冒充所有机器，还能把别人的任务领走。
下发通道的认证必须是**每机独立凭据**。

---

## 5. 任务通道

### 5.1 接口清单

agent 侧只有五个接口，全部出站：

| 接口 | 说明 |
|---|---|
| `POST /api/v1/agent/enroll` | 用加入令牌（旧 `AGENT_TOKEN`）换 `agent_id + secret`，只做一次 |
| `POST /api/v1/agent/heartbeat` | 30s 一次：主机信息 + 正在跑的任务 id（顺带续租） |
| `POST /api/v1/agent/poll?wait=25` | 长轮询取任务；返回 `tasks[]` + `cancel[]` |
| `POST /api/v1/agent/tasks/{id}/log` | 批量上报日志块 `{seq, stream, data}` |
| `POST /api/v1/agent/tasks/{id}/finish` | `{exit_code, signal, started_at, finished_at, error}` |

认证用 HMAC 签名，**secret 本身不上线**：

```
Authorization: Agent id=<agent_id>, ts=<unix>, nonce=<8B hex>, sig=<hex>
sig = HMAC-SHA256(secret, method + "\n" + path + "\n" + ts + "\n" + nonce + "\n" + sha256(body))
```

服务端校验 `|now - ts| < 300s`，并在 5 分钟窗口内对 `nonce` 去重（防重放）。

### 5.2 取任务（最关键的一段）

一条 SQL 完成"挑一个 + 上租约"，不需要额外队列中间件：

```sql
WITH picked AS (
  SELECT t.id
  FROM core_job_tasks t
  JOIN core_job_runs r ON r.id = t.run_id
  WHERE t.target_host = $1
    AND t.state = 'queued'
    AND r.state = 'running'
    AND r.cancel_requested = false
    -- 同一台机器上不允许并发执行（互斥）
    AND NOT EXISTS (
      SELECT 1 FROM core_job_tasks busy
      WHERE busy.target_host = t.target_host
        AND busy.state IN ('leased','running'))
    -- run 级并发上限（batch_size 控制滚动节奏）
    AND (SELECT count(*) FROM core_job_tasks c
         WHERE c.run_id = t.run_id AND c.state IN ('leased','running')) < r.batch_size
  ORDER BY r.created_at, t.created_at
  LIMIT 1
  FOR UPDATE OF t SKIP LOCKED
)
UPDATE core_job_tasks
SET state = 'leased', lease_until = now() + interval '90 seconds',
    attempt = attempt + 1, agent_id = $2
FROM picked WHERE core_job_tasks.id = picked.id
RETURNING core_job_tasks.*;
```

`SKIP LOCKED` 让多个同机 agent（理论上不该有，但重装时会有短暂重叠）不会互相等锁。

**长轮询怎么实现**：不要每台 agent 每 300ms 去查一次 PG。用 `LISTEN/NOTIFY`——任务入队时
`NOTIFY job_task_ready, '<hostname>'`，cored 一个 listener goroutine 收到后广播到内存里的
`map[hostname]*sync.Cond`，挂起的 poll 请求被唤醒。没有通知时最长挂 25 秒后返回空，
顺便把断掉的连接、死掉副本的 cond 清掉。

### 5.3 租约与重派

cored 每 15 秒跑一次 reaper：

```sql
UPDATE core_job_tasks
SET state = CASE WHEN attempt >= 3 THEN 'lost' ELSE 'queued' END,
    agent_id = '', lease_until = NULL,
    error = '租约超时（agent 未续期）'
WHERE state IN ('leased','running') AND lease_until < now();
```

**这里有个必须想清楚的语义**：租约超时时任务到底跑没跑完，平台不知道。所以：

- 第二次投递时必须带**同一个 task_id**，agent 侧靠幂等记录判断（见 §6.2）
- 超过 3 次仍未完成 → `lost`，不无限重派。`lost` 在 UI 上必须显眼，它是"需要人上去看一眼"
  的信号，不是"再等等"

### 5.4 中止

`cancel_requested=true` 后：

1. 还在 `queued` 的 task 直接置 `canceled`
2. 在跑的 task 等 agent 下一次 poll（≤25s）或心跳返回时拿到 `cancel[]` 列表
3. agent 收到后 `kill(-pgid, SIGTERM)`，等 10 秒，还在就 `SIGKILL`

不追求"立即停"。25 秒的收敛延迟对作业场景可接受，为它加一条推送通道不值得。

---

## 6. agent 改造

现在的 `agent/src/main.rs` 是单线程 `loop { collect; report; sleep }`。要改成三线程，
依赖仍然只有 `ureq + serde`（不引入 async runtime，静态二进制体积是卖点）。

### 6.1 线程模型

```
main
 ├── heartbeat 线程   每 30s：主机信息 + 运行中 task_id（续租）
 ├── poll 线程        循环：POST /poll?wait=25 → 拿到任务就丢给执行池
 └── reporter 线程     从有界队列取日志块，批量 flush（200ms 或 4KB 触发）
```

**为什么心跳必须独立**：执行线程阻塞在作业上时，心跳若同线程就停了。3 分钟判离线 →
任务被 reaper 重派 → 同一台机器可能同时跑两遍同一个作业。这不是理论风险，是所有
"agent 改造成执行器"的项目都会踩的坑。

执行池大小 = `max_parallel`（默认 1，写进注册信息）。同一台机器默认一次只跑一个作业，
这是作业域的约束，不是性能问题——两个作业同时改同一台机器，出问题是必然的。

### 6.2 幂等（最关键的安全网）

agent 本地维护 `/var/lib/ops-hub-agent/state.json`：

```json
{
  "agent_id": "...",
  "recent_done": { "<task_id>": {"exit_code": 0, "finished_at": "..."} }
}
```

`recent_done` 保留最近 200 条（或 24 小时）。收到任务时：

- `task_id` 在 `recent_done` 里 → **不执行**，直接把结果重放给 `/finish`
- 否则正常执行，完成时先写 `state.json`（fsync），再上报 `/finish`

顺序不能反：**先落盘再上报**。反了的话"上报成功但本地没记"→ 平台重派 → 重复执行。

### 6.3 日志上报

`stdout/stderr` 各起一个 reader 线程，按行写入有界队列（满了就丢并记一条
`[日志丢弃 N 行]`，绝不阻塞作业本身）。reporter 批量 POST，`seq` 单调递增，
服务端按 `(task_id, seq)` 主键去重，重复上报自动忽略。

---

## 7. 状态机

**run**

```
pending ──批──▶ running ──┬─▶ succeeded   (全部 task 成功)
   │                      ├─▶ partial     (部分失败)
   │                      └─▶ failed      (全部失败 / fail_fast 触发)
   ├──拒绝──▶ rejected
   └──取消──▶ canceled
```

**task**

```
queued ──取走──▶ leased ──agent 开始──▶ running ──┬─▶ succeeded
  │                                               └─▶ failed
  ├──取消──▶ canceled
  └──租约超时×3──▶ lost
```

`pending` 是"等审批"。审批通过后 `pending → running` 并把所有 task 一次性插入 `queued`。

**run 的终态由 task 汇总得出**，不要单独维护——单独维护就会出现"run 显示成功但有 task 失败"
这种没法解释的状态。

---

## 8. 授权与安全

### 8.1 谁能做什么

复用现有能力（`authz/caps.go` 已有，`roles.yaml` 已配）：

| 动作 | 能力 | 说明 |
|---|---|---|
| 看作业/日志 | `job:read` | 按 busi_group 过滤目标（`authz` engine 已支持） |
| 发起 | `job:execute` | |
| 审批 | `job:approve` | |
| 管理模板 | `job:execute` + `iam:manage` | 模板等同于"能执行什么"，不能让人自己加 |

**授权在平台侧判定，不看 agent 上报的标签**。`core_servers.team` 和 labels 是可以被机器
自己改的，只能当"事实参考"，不能当"权限依据"。

### 8.2 执行身份

现在 agent 由 systemd 以 root 运行。分三档：

- `module` 且 `needs_root=false` → fork 后 `setuid` 到 `opshub`（专用用户）
- `module` 且 `needs_root=true` → root（模块是编译进来的，风险可评估）
- `shell` → **一律降权到 `opshub`**，需要 root 的走 sudoers 白名单

不给 `shell` 留 root，是因为那是"平台下发任意 root 命令"，跟 SSH 的风险一模一样，
只是换了条通道，还少了 sshd 的审计日志。

### 8.3 dry-run 是默认值

发起表单里 dry-run **默认勾选**；模板可以声明 `dry_run_required=true`（高风险模板强制先
跑一次 dry-run 才能发起真实执行）。

---

## 9. 可观测性与审计

- 每个 task 落 `started_at / finished_at / exit_code / attempt`，`attempt > 1` 在 UI 上标黄
- `lost` 单独一个颜色，并且要有"这台机器上到底跑没跑"的排查指引（看 agent 本地 state.json）
- 审计走现有 `audit` 域：`job.create` / `job.approve` / `job.cancel` / `job.retry`
- 关键指标：`job_task_duration`、`job_task_failed_total{reason}`、`agent_online`、
  `job_queue_depth{host}`（后者长期 > 0 说明批量太小或机器卡住）

---

## 10. 与现有代码的接缝

| 要做的事 | 落在哪 | 说明 |
|---|---|---|
| 路由 | `internal/core/server.go` | 加 `/api/v1/jobs*`、`/api/v1/agent/*` |
| 审批 | `internal/core/approval` | 直接 `Create(domain="job")`，批准后回调作业域入队 |
| 目标选择 | `internal/core/assets_infra.go` | 复用 `core_agents + core_servers` 合并（含 `normHost`） |
| 资产侧 agent 管理 | `internal/core/agents_api.go` | 只保留列表/删除/安装命令，注册逻辑挪到 enroll |
| agent 执行能力 | `agent/src/` | 新增 `poll.rs` / `exec.rs` / `modules/`，`main.rs` 只做装配 |
| 前端 | `web/src/views/Job.vue` | 状态机、日志框已按接口形态铺好，把 `ds.jobs()` 换成 API |
| 前端数据层 | `web/src/lib/datasource.js` | 加 `jobs()` / `job(id)` / `jobLogs(id)`，视图不直接 fetch |

---

## 11. 分阶段落地

| 阶段 | 内容 | 验收 |
|---|---|---|
| **0** | enroll 换 secret、poll/chunk/finish、reaper、agent 三线程、`echo` 模块 | 页面点一下，机器上打印出来，日志回到页面 |
| **1** | 模板表、run/task 表、单机 `shell` 作业、日志、执行记录页接真实接口 | 一个真实作业全程可追溯 |
| **2** | 审批接入、多目标 fan-out、batch_size 滚动、中止、单机重跑 | 10 台批跑，中途取消能收敛 |
| **3** | 内置模块（清缓存/vacuum/重启服务）、告警页一键跳转、定时任务 | 高风险作业可以走模块形态 |
| **4** | k8s 执行器并入同一 run 模型（模板换 executor 即可） | 同一张执行记录页看两种执行器 |

阶段 0 必须先做完并压测过，再动阶段 1。**通道没打通就建业务表，等于在假设上盖楼。**

---

## 12. 待定项（需要拍板）

1. **执行身份降到什么程度**：`opshub` 专用用户的 uid 固定为多少、要不要预置 sudoers 模板
2. **装机路径**：镜像预置 / 内网源 / 配置管理，哪条是主路径（决定 `install.sh` 之外还要做什么）
3. **多机房接入点**：单 ingress 还是每机房一个（控制面单点是否可以接受）
4. **日志保留期**：30 天够不够，超期是删还是转对象存储
