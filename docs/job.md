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
              ┌────────┴──── 服务器 (ops-hub-agent, 强沙箱) ──┐
              │  心跳线程（30s，独立于执行）                   │
              │  poll 线程 ──unix socket──▶ ops-hub-runner    │
              └───────────────────────────────────────────────┘
                                     │
                                     ▼
                          执行器（module / shell）
                          每个作业一个 transient unit
```

四条硬约束：

1. **平台永远不发起对被管机器的连接**。没有 SSH、没有反向端口、没有跳板机。
2. **心跳线程与执行线程必须分开**。长作业跑 10 分钟期间心跳不能停，否则 3 分钟判离线 →
   任务被重派 → 同一台机器重复执行（这是这套设计最容易踩的雷）。
3. **一个目标一条 task**。不把"批量成功/失败"压成一个状态，否则失败后无法单机重跑。
4. **执行进程与上报进程分开**。agent 在只读沙箱里只负责网络和调度，执行交给无网的
   runner（见 §8.3）。这不是洁癖：现在的 unit 是 `ProtectSystem=strict`，作业在上面
   连 `/etc` 都写不进去。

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
    name         text NOT NULL UNIQUE,             -- 稳定标识，seed 与前端都用它
    title        text NOT NULL,                    -- 展示名
    description    text NOT NULL DEFAULT '',
    executor     text NOT NULL,                    -- module | shell
    spec         jsonb NOT NULL,                   -- {"module":"redis.flush_prefix"} / {"script":"..."}
    params       jsonb NOT NULL DEFAULT '[]',      -- 参数 schema（前端渲表单、服务端校验）
    risk         text NOT NULL DEFAULT 'mid',      -- low | mid | high
    idempotent   bool NOT NULL DEFAULT true,       -- 重复执行是否安全，决定失联后能不能重派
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
    idempotent   bool NOT NULL DEFAULT true,       -- 快照自模板，派发时不再回查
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

### 4.5 任务事件（给容错留痕）

```sql
CREATE TABLE core_job_task_events (
    id      bigserial PRIMARY KEY,
    task_id uuid NOT NULL REFERENCES core_job_tasks(id) ON DELETE CASCADE,
    kind    text NOT NULL,      -- lease_renewed | duplicate_blocked | replay | lost | unknown | confirmed
    detail  text NOT NULL DEFAULT '',
    ts      timestamptz NOT NULL DEFAULT now()
);
```

不是审计（审计记的是"人做了什么"），是**诊断**：`duplicate_blocked` 和 `lease_renewed`
频繁出现，说明心跳/租约参数不对，而不是"系统很健壮"。这两个计数应该进看板。

### 4.7 审批（复用 core_approvals，不新建域）

作业不自己实现审批流，只往现有收件箱里插单：

```sql
ALTER TABLE core_approvals
    ADD COLUMN required_approvals int  NOT NULL DEFAULT 1,  -- 要几个人批
    ADD COLUMN ref                text NOT NULL DEFAULT ''; -- 关联对象（作业就是 run id）

CREATE TABLE core_approval_decisions (            -- 一人一票，可追溯
    approval_id uuid, decided_by text, decision text, comment text, at timestamptz,
    UNIQUE (approval_id, decided_by)              -- 同一个人不能占两个名额
);
```

三条规则，缺一条审批就形同虚设：

1. **强度由模板声明**（`approve.mode`），不接受调用方覆盖 —— 能自己降级的审批等于没有审批。
   拼错的 mode 往**严**的方向回落（`singel` → single），不回落成 `none`。
2. **同一个人只能投一票**（唯一索引）。双人审批允许自批，就等于一个人点两次。
3. **驳回即终结**，不需要凑够 N 个反对。

**不能批自己发的单**：`handleDecide` 里比对 `requester_id`。这条在双人场景下是硬要求。

批准之后由 `handleDecide` 调 `enqueueRun` 把 run 放出去 —— 这一步写在审批域**之外**，
让 `approval` 包不依赖作业域（以后拆进程是搬代码，不是重写）。

**批准时不重新校验目标在线**：审批可能等半小时，机器临时下线不该让「已批准」变成
「无法执行」。task 会排队等 agent 回来；离线超过 30 分钟的排队任务由 reaper 收尾成
`failed`（否则就是一条永远「运行中」的记录）。

### 4.6 agent 身份（替换全局 token）

```sql
ALTER TABLE core_agents
    ADD COLUMN agent_id     text NOT NULL DEFAULT '',   -- 稳定标识，注册时分配
    ADD COLUMN secret_hash  text NOT NULL DEFAULT '',   -- sha256(secret)，不存明文
    ADD COLUMN capabilities jsonb NOT NULL DEFAULT '[]',-- ["module:redis.flush_prefix","shell"]
    ADD COLUMN running_tasks jsonb NOT NULL DEFAULT '[]',-- 心跳上报的在跑 task_id，reaper 判断依据
    ADD COLUMN max_parallel int NOT NULL DEFAULT 1,
    ADD COLUMN enrolled_at  timestamptz;
CREATE UNIQUE INDEX uniq_agents_agent_id ON core_agents (agent_id) WHERE agent_id <> '';
```

`running_tasks` 是这份设计里唯一一个"为了容错而冗余"的字段。它跟 `core_job_tasks.state`
有重叠，但**不能省**：reaper 必须知道"agent 自己认为它在跑什么"，才能区分"心跳丢了"和
"任务丢了"。只靠 `last_seen` 判断，就是 §5.3 里那个把作业跑两遍的写法。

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

### 5.3 租约与重派：先看心跳，再看租约

**不要**写一条 `WHERE lease_until < now()` 就重派的 SQL。那是"网络抖一下就把作业跑两遍"的写法。

租约超时只说明"没收到回音"，不说明"没在跑"。真正的判断依据是**心跳里报的 `running_tasks`**：

```
对每个 state IN ('leased','running') AND lease_until < now() 的 task：

  1. agent.last_seen < 90s 且 running_tasks 含此 task_id
     → 续租 90s，状态不动。它在跑，只是 finish/log 的回包丢了。

  2. agent.last_seen < 90s 但 running_tasks 不含此 task_id
     → 置回 queued（attempt 不加）。agent 说自己没跑它；
       若其实已经跑完，L3 幂等记录会让它直接回放结果（见 §6.2）。

  3. agent.last_seen ≥ 90s（心跳断了）
     → 按模板的 idempotent 声明分叉，这步不能省：
        idempotent = true  → 置 queued，attempt+1；attempt > 3 标 lost
        idempotent = false → 标 unknown，永不自动重派
```

`lost` 和 `unknown` 必须分开：

| 状态 | 含义 | 允许的动作 |
|---|---|---|
| `lost` | 确定没跑成（幂等作业重派耗尽） | 直接重跑 |
| `unknown` | **不知道跑没跑**（非幂等作业失联） | 只能人工确认「已执行」或「重跑」 |

合并成一个状态，等于把"要不要重跑"这个判断权交给了机器。对 `给余额加 10 元` 这种作业，
机器判断错的代价是钱。

实现上 `running_tasks` 放 `core_agents.running_tasks jsonb`（心跳覆盖写），reaper 一句 join 就够：

```sql
-- 情况 1：在跑，只续租
UPDATE core_job_tasks t
SET lease_until = now() + interval '90 seconds'
FROM core_agents a
WHERE a.agent_id = t.agent_id
  AND a.last_seen > now() - interval '90 seconds'
  AND a.running_tasks ? t.id::text
  AND t.state IN ('leased','running')
  AND t.lease_until < now();
```

**参数取值**：心跳 30s、租约 90s（容忍连续丢 2 次心跳）、reaper 15s。三个数要满足
`租约 > 3 × 心跳`，否则网络抖动就会触发重派。

### 5.4 中止

`cancel_requested=true` 后：

1. 还在 `queued` 的 task 直接置 `canceled`
2. 在跑的 task 等 agent 下一次 poll（≤25s）或心跳返回时拿到 `cancel[]` 列表
3. agent 收到后 `kill(-pgid, SIGTERM)`，等 10 秒，还在就 `SIGKILL`

不追求"立即停"。25 秒的收敛延迟对作业场景可接受，为它加一条推送通道不值得。

---

## 6. agent 改造

现在的 `agent/src/main.rs` 是单线程 `loop { collect; report; sleep }`。要做成**两个进程**：
agent 只留网络和调度，执行在 runner 里（理由见 §8.3）。依赖仍然只有 `ureq + serde`
（不引入 async runtime，静态二进制体积是卖点）。

### 6.1 线程模型

```
ops-hub-agent（有网、只读沙箱）
 ├── heartbeat 线程   每 30s：主机信息 + 运行中 task_id（续租）
 ├── poll 线程        循环：POST /poll?wait=25 → 拿到任务交给 runner
 └── reporter 线程     从有界队列取日志块，批量 flush（200ms 或 4KB 触发）

ops-hub-runner（无网、可写、可 setuid）
 └── 每作业一个 systemd-run transient unit，stdout/stderr 由 agent 从
     journal 或 pipe 读走
```

两个进程之间只有一个 unix socket，消息就是 `{task_id, executor, params}`。**agent 不传
shell 字符串**——传的是结构化的执行器调用，runner 侧按名字查已编译的模块，查不到就拒绝。
这样即使 agent 被完全控制，能下发的也只是"作业库里存在的那几个模块"。

**为什么心跳必须独立**：执行阻塞在作业上时，心跳若同线程就停了。3 分钟判离线 →
任务被 reaper 重派 → 同一台机器可能同时跑两遍同一个作业。这不是理论风险，是所有
"agent 改造成执行器"的项目都会踩的坑。

并发上限 = `max_parallel`（默认 1，写进注册信息）。同一台机器默认一次只跑一个作业，
这是作业域的约束，不是性能问题——两个作业同时改同一台机器，出问题是必然的。

### 6.2 防重复执行的三层

重复执行只能"减小概率到接近零"，不能靠单点保证。三层各挡一类失效，缺一层就有洞：

| 层 | 机制 | 挡住的场景 | 失效于 |
|---|---|---|---|
| L1 | 心跳带 `running_tasks`，reaper 先看心跳 | 心跳丢包导致的误判重派 | 网络分区超过租约 |
| L2 | 按 `task_id` 的 `flock` | 任务还在跑、又收到同一 task 的投递 | 进程被重启 |
| L3 | `state.json` 的 `recent_done` | 进程重启后，已完成的任务被重放 | 记录丢失 / 作业本身不幂等 |

**L2 是最容易被漏掉的一层，但它挡的是最危险的情况**：`kill -9` / systemd restart 之后
agent 重新 poll，此时租约还没到期或恰好被续上，平台可能把同一个 task 再投一次。L3 这时
是空的（上一次的结果还没落盘），只有文件锁能挡——所以执行前必须先拿锁：

```rust
// /run/ops-hub-agent/task-<id>.lock
let f = File::create(format!("/run/ops-hub-agent/task-{id}.lock"))?;
match f.try_lock_exclusive() {          // LOCK_EX | LOCK_NB
    Ok(())  => { /* 继续执行，锁随进程退出自动释放 */ }
    Err(_)  => { /* 已有实例在跑这个 task → 直接忽略本次投递 */ }
}
```

用 `flock` 而不是 pid 文件：pid 文件会过时（PID 复用），`flock` 随进程消亡自动释放，
不需要清理逻辑。

**L3 的记录格式**：

```json
{
  "agent_id": "...",
  "recent_done": { "<task_id>": {"exit_code": 0, "finished_at": "..."} }
}
```

保留最近 200 条（或 24 小时）。收到任务时：

- `task_id` 在 `recent_done` 里 → **不执行**，直接把结果重放给 `/finish`
- 否则拿锁、执行，完成时**先写 `state.json`（fsync），再上报 `/finish`**

顺序不能反。反了的话"上报成功但本地没记"→ 平台重派 → 重复执行。

**`/finish` 必须自己幂等**：`UPDATE ... WHERE id = $1 AND state IN ('leased','running','unknown')`，
已完成的 task 再收到 finish 直接返回 200 不报错——agent 会重试上报，不能因为重试就 409。

**每层被触发都要留痕**：重复投递被锁挡住、幂等回放、租约续期，都落一条
`core_job_task_events`，并计数。这些计数突然升高说明心跳/租约参数不对，而不是"系统很健壮"。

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
  │                                               ├─▶ failed
  │                                               └─▶ unknown   (失联且非幂等)
  ├──取消──▶ canceled
  ├──幂等作业租约超时×3──▶ lost
  └──非幂等作业失联───────▶ unknown
```

`pending` 是"等审批"。审批通过后 `pending → running` 并把所有 task 一次性插入 `queued`。

**`unknown` 是终态，且不可自动离开**：只能由人「确认已执行」（→ succeeded/failed，填实际结果）
或「重跑」（新建一个 task，不复用原 task_id——复用会把两次执行的日志混在一起）。

**run 的终态由 task 汇总得出**，不要单独维护——单独维护就会出现"run 显示成功但有 task 失败"
这种没法解释的状态。汇总规则：

| task 集合 | run |
|---|---|
| 全部 succeeded | succeeded |
| 全部 failed / lost / canceled | failed（canceled 单独记） |
| 混合 | partial |
| 含 unknown | **partial + 标记"需人工确认"**，不自动进 succeeded |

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

**不能用 `sudo`。** 现在的 unit 带 `NoNewPrivileges=true`，它会禁用一切 setuid 提权路径，
sudo / su 都会直接失效。降权必须靠 fork 前调 `setuid()`（Rust 里 `Command::uid()`）：
runner 本身以 root 起，执行时按模块声明切到 `opshub`，不需要 sudoers 文件——少一个
可被滥用的 suid 面。

分三档：

- `module` 且 `needs_root=false` → `setuid(opshub)`
- `module` 且 `needs_root=true` → root（模块是编译进来的，风险可评估）
- `shell` → **一律 `setuid(opshub)`**，没有例外

不给 `shell` 留 root，是因为那是"平台下发任意 root 命令"，跟 SSH 的风险一模一样，
只是换了条通道，还少了 sshd 的审计日志。

### 8.3 沙箱：执行必须与上报分进程

**现有 unit 的沙箱是按"只上报"设计的，执行作业在上面跑不通。** 而且限制会**全部继承**——
systemd 沙箱作用于整个 service cgroup，agent fork 的子进程在同一个 mount namespace 里，
开子进程绕不过去。

| 限制项 | 影响 |
|---|---|
| `ProtectSystem=strict` | 根 fs 只读（只额外放行 `/usr/local/bin`）：改 `/etc`、写 `/var/log`、写数据库目录 → `EROFS` |
| `ProtectHome=true` | `/home`、`/root` 空目录：读不到 `/root/.my.cnf` 之类 |
| `PrivateTmp=true` | `/tmp` 私有且退出即销毁：产物别人看不到，检查 `/tmp` 的作业会误判 |
| `NoNewPrivileges=true` | `sudo` / `su` 失效（见 §8.2） |

**注意这是"部分能跑"，比直接拒绝更危险**：`systemctl restart nginx` 能成功（只跟 PID 1
通信，不碰文件系统），紧接着 `echo > /etc/nginx/nginx.conf` 就 EROFS。看起来通了，跑到
一半断。

**解法不是放宽 unit**（agent 是整机唯一有对外网络面的进程，必须最小权限），而是拆进程：

```
ops-hub-agent.service   强沙箱：有网、只读、不执行
   │ unix socket /run/ops-hub-agent/exec.sock（0660  root:opshub，SO_PEERCRED 校验）
   ▼
ops-hub-runner.service  无网（IPAddressDeny=any）、可写、可 setuid
   └─ systemd-run --unit=opshub-job-<task_id>
        --property=RuntimeMaxSec=...  --property=MemoryMax=...
```

四个收益都不是"顺手"级别的：

1. agent 被攻破拿不到执行权——它才是被打的那个
2. runner 禁网——即使执行的脚本被注入，也传不出去、拉不到二阶段 payload
3. 每个作业一个 transient unit，白拿四样：独立 cgroup（限 CPU/内存）、`RuntimeMaxSec`
   自动超时、`KillMode=control-group` 让中止能收干净整个进程组、`journalctl -u
   opshub-job-<id>` 的结构化日志
4. 作业崩了带不崩 agent（不同 cgroup）

第 3 条意味着 §5.4 的"kill 进程组"和 §6.3 的自主日志上报**可以简化**——这些 systemd
已经做了，而且做得比手写可靠（自建日志在 agent 崩的时候会丢，journal 不会）。

**节点上的进程形态**：平时 2 个常驻（agent + runner），跑作业时多 1 个 transient unit
（`systemd-run` 起的，作业结束自动消失）。不是 2 个服务在跑作业，是 3 个。

**拆开额外带来一个很实用的收益**：执行在独立 cgroup 里，跟 agent / runner 都不共享
cgroup，所以**升级 agent 不会杀掉正在跑的作业**。合在一个进程里，`systemctl restart
ops-hub-agent` 会把作业一起收掉——现场就是"升级一下 agent，跑到一半的 VACUUM 被中断"。
客户现场升级是最常见操作，这个差别很实在。

**unit 关系**（不要写成 `Requires=` 硬绑）：

```ini
# ops-hub-agent.service
[Unit]
Wants=ops-hub-runner.service
After=ops-hub-runner.service
```

用 `Wants=` 不用 `Requires=`：runner 挂了不该把 agent 一起拉下去（agent 还要继续心跳，
否则所有机器同时判离线）。反过来 runner 也不需要 `PartOf=agent`——正在跑的作业在
transient unit 里，跟两者都不在同一个 cgroup。

**分发形态：一个二进制、两个 `--mode`**（`--mode=agent` / `--mode=runner`），install 一次
装两个 unit。分两个包会出"agent 说支持某模块、runner 不认识"的版本错配，而且这种错配
只在执行时才暴露。

**轻量替代**：作业频率很低的机器可以用 socket activation，runner 不常驻，agent 连
`exec.sock` 时由 systemd 按需拉起（每次冷启动 +10ms，可忽略）。但如果第一批作业全是
只读动作（查磁盘、看进程、跑 dry-run），**其实一个 agent 就够**——拆分是"要写系统"
才需要的。按现在的作业库（清缓存、vacuum、重启服务），迟早要写，所以建议一开始就拆。

**如果暂时不拆**（阶段 0 只跑 `echo` 这类无害模块），至少要给 unit 加
`ProtectSystem=full` + 针对已知路径的 `ReadWritePaths`，并且**在模板上标明"仅限只读作业"**。
不要出现"unit 还是 strict，但模板里允许改文件"这种组合——那只会让失败发生在运行到一半的时候。

### 8.4 dry-run 是默认值

发起表单里 dry-run **默认勾选**；模板可以声明 `dry_run_required=true`（高风险模板强制先
跑一次 dry-run 才能发起真实执行）。

---

## 9. 可观测性与审计

- 每个 task 落 `started_at / finished_at / exit_code / attempt`，`attempt > 1` 在 UI 上标黄
- `lost` 和 `unknown` 各自一个颜色，语义不同不能混：
  - `lost` → "确认没跑成"，给一个「重跑」按钮
  - `unknown` → **"不知道跑没跑"**，给两个按钮：「确认已执行」（填实际结果）/「重跑」，
    并要求填一句判断依据（写进审计）。页面上要直接给排查指引：`systemctl status ops-hub-agent`、
    `/var/lib/ops-hub-agent/state.json`、目标机上的业务日志
- 审计走现有 `audit` 域：`job.create` / `job.approve` / `job.cancel` / `job.retry` / `job.confirm_unknown`
- 关键指标：`job_task_duration`、`job_task_failed_total{reason}`、`agent_online`、
  `job_queue_depth{host}`（长期 > 0 说明批量太小或机器卡住）
- **诊断指标**（这两个升高是报警信号，不是好事）：`job_lease_renewed_total`、
  `job_duplicate_blocked_total`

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
| **0** | enroll 换 secret、poll/chunk/finish、reaper、agent 双进程（agent + runner）、`echo` 模块 | 页面点一下，机器上打印出来，日志回到页面 |
| **1** | 模板表、run/task 表、单机 `shell` 作业、日志、执行记录页接真实接口 | 一个真实作业全程可追溯 |
| **2** | 审批接入、多目标 fan-out、batch_size 滚动、中止、单机重跑 | 10 台批跑，中途取消能收敛 |
| **3** | 内置模块（清缓存/vacuum/重启服务）、告警页一键跳转、定时任务 | 高风险作业可以走模块形态 |
| **4** | k8s 执行器并入同一 run 模型（模板换 executor 即可） | 同一张执行记录页看两种执行器 |

阶段 0 必须先做完并压测过，再动阶段 1。**通道没打通就建业务表，等于在假设上盖楼。**

阶段 0 里"双进程"不能后置到阶段 2 再拆：`echo` 模块本身无害，但一旦用 strict 沙箱跑通
了链路，后面接第一个真作业时才发现写不了文件，等于把架构返工藏在业务开发里。

---

## 12. 实现状态

### 阶段 0（通道）

| 内容 | 位置 | 说明 |
|---|---|---|
| 表 | `0024_job_channel.sql` | `core_agents` 扩 6 列；`core_job_runs / tasks / logs / task_events` |
| 每机凭据 | `agent_channel.go` `agentAuth` | HMAC-SHA256 + ts 窗口 + nonce 去重；secret 存库（见下方注意） |
| enroll / heartbeat / poll / log / finish | `agent_channel.go` | poll 长轮询 25s、租约 90s、`SKIP LOCKED` 派发 |
| reaper | `agent_channel.go` `reapOnce` | 心跳在跑→续租 / 在线没跑→回队 / 失联→按 idempotent 分叉 |
| agent 双进程 | `agent/src/agent.rs` `runner.rs` | 三线程 + unix socket + `flock` + 幂等回放 |
| 装机 | `agent/install.sh` | 两个 unit：agent 只读有网 / runner 可写禁网 |

### 内置模板（免审批的只读作业）

`0027_readonly_templates.sql` 一次给了 8 个只读巡检模板，全部 `approve.mode = none`：

| 模板 | 作用 |
|---|---|
| `disk.df` | 挂载点与使用率 |
| `mem.top` | 内存 / 缓存 / swap |
| `load.uptime` | 负载 + 核数（负载高不高必须看核数） |
| `proc.top` | CPU 前 10 进程 |
| `net.listen` | 监听端口与绑定地址 |
| `svc.status` | 某个 systemd 服务的 active/enabled |
| `log.tail` | 某个服务的最近 N 行日志 |
| `net.ping` | 从目标机器往外测连通性 |
| `time.sync` | 时区与 NTP 状态（时间漂了会表现成「签名不正确」） |

**免审批的判据只有一条：它不改任何东西。** 不是「操作很轻」，是「没有副作用」。
只要写盘、重启服务、删数据，就必须走 single/dual。

顺带修了一个体验问题：新增 `core_job_templates.dry_run_default`。原来发起表单里
dry-run 默认勾上，对只读作业来说第一次执行只会打印一遍脚本 —— 用户会以为作业没生效。
只读模板现在默认不勾。

### 模板管理（前端创建）

`POST /api/v1/jobs/templates` + `PATCH /{id}`（只改 enabled），权限 `iam:manage` ——
**能发起作业 ≠ 能定义作业**。模板定义的是「平台能执行什么」，和改角色绑定是同一量级。

前端在「作业 → 作业库」右上角，表单直接对应模板字段（执行器、脚本/模块、风险、
审批、幂等、dry-run 默认、参数行）。停用的模板仍显示（半透明 + 启用按钮），
否则一停用就再也找不回来。

`validateTemplate` 是这个入口的唯一闸门，规则都是「让声明与实际一致」：

| 规则 | 为什么 |
|---|---|
| 风险 high ⇒ 必须 dual；mid ⇒ 至少 single | 风险等级和审批强度不能各说各话 |
| 免审批（none）时脚本里不许出现改系统的动作 | 「加个小脚本顺手标 low」是这类系统最常见的事故起点 |
| 参数名必须 `^[a-z][a-z0-9_]*$` | 它会变成环境变量 `OPSHUB_<大写>`，非法字符会静默变成下划线 |
| 模块名必须在服务端白名单里 | 否则任务派下去要到执行阶段才报「未知模块」 |

`looksMutating` 是**保守启发式，不是安全边界**：真正的边界是审批。它只负责拦住
「rm -rf 标成低风险免审批」这种自相矛盾。会先归一化 `2>&1` / `>/dev/null` 这类
只读命令的常规写法，再判断有没有 `>`、`rm`、`systemctl restart` 之类。

**已知耦合**：`knownModules`（服务端）必须与 `agent/src/modules.rs` 的 `list()` 一致。
加一个模块要改两处，忘了改的后果是「模板能建、作业跑不了」。

### 阶段 2 第一部分（审批）

| 内容 | 位置 | 说明 |
|---|---|---|
| 决策表 | `0026_approval_decisions.sql` | `required_approvals` + `ref` + 一人一票唯一索引 |
| 多票制 | `approval.Decide` | 驳回即终结；凑够 N 票才 approved；重复投票返回 409 |
| 不能自批 | `server.go handleDecide` | 比对 `requester_id` |
| 批准后启动 | `jobs.go enqueueRun` | 由 `handleDecide` 在**审批域之外**调用 |
| 撤销关单 | `handleCancelJob` | 取消作业时把挂着的审批单一并关闭 |
| 僵死排队收尾 | `agent_channel.go reapOnce` | 目标离线 >30 分钟且任务 >30 分钟未派 → failed |
| 前端 | `ApprovalDrawer` / `store.js` / `Job.vue` | 显示 1/2 进度、ref→作业详情跳转、待审批态可撤销 |

### 阶段 1（模板 + shell + 前端）

| 内容 | 位置 | 说明 |
|---|---|---|
| 模板表 + 内置模板 | `0025_job_templates.sql` | `echo`（module）、`disk.df`（shell）；`runs.template_id` |
| 按模板发起 | `jobs.go` `handleCreateJob` | 参数按 schema 校验/填默认、拒未知参数、**risk 与 idempotent 取模板快照不接受覆盖** |
| 能力预检 | `jobs.go` `unsupportedTargets` | agent 没声明 `shell` 就在提交时拒掉，不留到执行失败 |
| shell 执行器 | `agent/src/modules.rs` | `sh -c` 跑模板脚本，**参数走环境变量不拼接**；自成会话，超时 `kill(-pid)` 收整组 |
| 日志读取 | `jobs.go` `handleJobLogs` | `GET /api/v1/jobs/{id}/logs`，前端轮询刷新 |
| 前端 | `Job.vue` + `api.js` + `datasource.js` | 执行记录/详情/日志/逐目标结果接真实接口，发起表单按 params schema 渲染 |

**与设计稿的差异（有意为之）**：

1. **`secret` 明文入库**。HMAC 验签必须能取回密钥，所以不能只存哈希。生产应改成
   KMS 信封加密，阶段 0/1 先接受这个风险（等价于"平台能冒充任意 agent"）。
2. **执行仍是 runner 内起线程 + `sh -c`**，还不是 `systemd-run` 的 transient unit。
   换了之后资源限制/超时/中止都交给 systemd，现在是自己实现的简化版（已做进程组收尾）。
3. **审批还没接**。`approve` 字段已经在模板里，但 `handleCreateJob` 目前直接入队 ——
   **这意味着有 `job:execute` 的人现在能直接跑模板里的脚本**。阶段 2 接审批前，
   不要把带写操作的模板放进 `enabled`。

**已验证**（本地，无需 PG）：

- 签名跨语言一致：Go `/internal/core/agent_sign_test.go`、Rust `http.rs`、独立 Python 实现
  三方算出同一签名（固定向量）
- 端到端：mock 服务端 → agent 长轮询 → runner 执行 echo → 日志分块上报 → finish 回传
- 幂等回放：同一 task 第二次投递时**不再执行**，只回放结果
- shell 执行器三态：真实执行、dry-run 不执行、超时 2s 内收掉整个进程组（无残留）
- 参数注入面：`prefix="a b; rm -rf /tmp/nope"` 原样打印成字面量，没有被 shell 解析

**联调中发现并修掉的两个坑**（都是只有真跑才会暴露的）：

1. **poll 忙等**。服务端本该把请求按住 25 秒，但代理提前返回 / 参数被忽略时，agent 会
   以每秒上千次的速度空转 —— 一台机器就能把平台打满。现在加了下限：秒回空就 sleep 1s。
   这类"对方没按约定行为"的兜底不能省，否则故障时是雪崩而不是降级。
2. **`state.json` 被两个模块同时写**。自更新模块（`update.rs`）原本也写这个文件，
   和下发通道的「凭据 + 幂等记录」会互相覆盖 —— 自更新一写，凭据就没了，agent 再也取不到
   任务。已拆成 `state.json`（通道）与 `update.json`（自更新）。
   顺带把自更新的**回滚安全网**接回来了（新版本换上后连续心跳失败就退回旧版），
   「下载安装」那一半要等平台在心跳里下发版本信息，暂时留着未接。

### 迁移编号与部署顺序

版本号必须全局唯一（`schema_migrations.version` 是主键）。作业域的四个迁移最终落在
`0024`–`0027`，因为 `0022_idcs` / `0023_rename_busi_to_team` 已经占号。

> 加迁移前先 `ls migrations/ | tail`。同号有两种失败方式：已应用过则**被静默跳过**
> （表不建，错误留在运行期），都没应用则**中途撞主键让进程起不来**。
> `db.loadMigrations` 现在会在启动前直接报出重复的文件名。

**这次上线有一件事自更新做不到**：agent 自更新只替换 `/usr/local/bin/ops-hub-agent`，
**不会新增 systemd unit**。本版本多了 `ops-hub-runner.service`，所以每条机器仍需要
**重跑一次 install.sh**（一条命令，幂等）。

为了让这件事不出事故，agent 会**探测 runner 是否可达再上报能力**：探不到就上报
`capabilities: []`，于是平台在提交作业时就拦住（提示「缺少 shell 执行能力，重跑
install.sh」），而不是把任务派下去、执行时连不上 socket、满屏「执行失败」。

已实测：

```
没有 runner → enroll/heartbeat 都上报 caps=[]
有 runner   → caps=["module","shell","module:echo"]
```

**部署顺序：core → web → agent**。顺序反了的后果：

| 先升什么 | 会怎样 |
|---|---|
| agent 先于 core | `/agent/enroll` 在旧 core 上 404 → agent 退出 → systemd 反复拉起（崩溃循环，不损数据） |
| web 先于 core | 作业库调 `/jobs/templates` 拿到 404 → 页面空，不报错 |
| 老 agent（未升级） | 仍能在资产里看到、仍心跳，但**不能跑作业**：提交时按能力拦下，提示「agent 需要升级」 |

**agent 自更新**：心跳响应里带 `update`（`AGENT_AUTOUPDATE=true` + `AGENT_SHA256_AMD64/ARM64`），
agent 自己比对 sha 决定换不换。三条不升级的情况：

1. 已是最新（sha 相同）
2. 这个版本之前被判坏过（`update.json` 的 `blocked`，防「更新→失败→回滚→再更新」死循环）
3. **有作业正在跑** —— 升级要重启 agent，正在执行的任务会变成「结果未知」，那不是升级该做的事

下载地址由 **agent 自己配置的 server** 拼（服务端只给 `file` 名）：内网机器装的时候用的是
内网地址，拿服务端给的绝对 URL 会走到公网域名上下不来。下载失败后 10 分钟内不重试
（十几 MB × 上百台 × 每 30 秒 = 自己把带宽打满）。

老 agent 也能自更新：旧版的 `update.rs` 会读 `/agents/register` 响应里的 `update`
（那条路径还在），换完二进制后新版本自动走 `/agent/enroll` 拿凭据。

> **但总开关是全局的，没有 per-host 灰度。** 一开就是全平台在 0~50 秒内（`stagger_delay`）
> 陆续升级。第一次上线建议：先 sha 留空、手动装一台确认新 agent 在这批机器上能跑通
> （尤其 shell 执行和 StateDirectory 权限），再填 sha 开总开关。

**回滚安全性**：四个迁移全是「只加不删」，旧代码的查询都指名取列（无 `SELECT *`），
所以镜像回滚到上一版不会因为 schema 多列而坏。审批表新列默认 1，旧逻辑行为不变。

**未验证**：迁移和全部 SQL 没有在真实 PG 上跑过（本地无 PG / Docker）。首次 `docker compose up`
时要重点看这几处：`jsonb_exists` 的能力匹配、`make_interval(secs => $n::double precision)`、
数据修改型 CTE 的 `RETURNING`、模板 seed 的 `ON CONFLICT (name)`。

---

## 13. 待定项（需要拍板）

1. **执行身份降到什么程度**：`opshub` 专用用户的 uid 固定为多少（**不用 sudoers**，见 §8.2）
2. **装机路径**：镜像预置 / 内网源 / 配置管理，哪条是主路径（决定 `install.sh` 之外还要做什么）
3. **多机房接入点**：单 ingress 还是每机房一个（控制面单点是否可以接受）
4. **日志保留期**：30 天够不够，超期是删还是转对象存储
5. **runner 的装机形态**：跟 agent 同包分发（一个二进制两个 `--mode`）还是独立包。
   建议同包：一次 install 装好两个 unit，避免"agent 升级了但 runner 还是老版本"这种版本错配
