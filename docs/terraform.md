# 基础设施域：Terraform 多云管理

**结论先说**：平台管 Terraform，但不托管 Terraform 代码。Git 是唯一真相，平台负责
「按工作区执行、把 plan 变成可评审的产物、把 apply 锁死在那份产物上、把结果和资源存量留下来」。
执行放在集群内一个**无 k8s 权限、只有出口**的独立 runner（`ops-hub-tfrun`），
凭据一律走工作负载身份联邦，平台上不落任何云厂商的长期密钥。

本文回答四个问题：边界在哪、跑在哪、状态和凭据怎么管、第一期做到什么程度。

---

## 0. 一句话边界

基础设施域只做一件事：**把一个 Git 里的 Terraform 目录，变成一个可复现、可追溯、可回滚的变更**。

它**不**做：

| 不做 | 为什么 | 该去哪 |
|---|---|---|
| 托管 HCL 主副本 | 平台存一份、Git 存一份，必然分叉；分叉后没人知道哪份是真的 | GitLab，平台只读 + 提交 MR（骨架只在新建时生成一次，见 §8.1） |
| 管 k8s 集群内的对象 | 会和 ArgoCD 抢同一个字段，最后是「谁后写谁赢」 | GitOps 仓 |
| 替代资产台账 | state 是**期望态**，台账是**实际态 + 归属**，两者要交叉校验，不能合并 | 资产域（`core_servers`） |
| 配置管理 / 命令下发 | Terraform 的模型是声明式收敛，不是"跑个脚本" | 作业域 |
| 云资源成本分析 | 需要账单 API 与摊销模型，是另一个域 | 效能域（二期） |

一条容易走偏的界线：**不要给平台加"执行任意 terraform 命令"的入口**。一旦允许自由命令，
apply 计划就不能被固化，前面所有约束都失效。所有执行只有四种：`plan` / `apply <planfile>` /
`destroy` / `import`。

---

## 1. 为什么不是"点一下 apply"

市面上多数"Terraform 平台"最后变成了一个危险按钮：选目录、点 apply、看日志。问题不在按钮，
在于**批的东西和跑的东西可以不是同一个**：

```
T0  plan  → 3 to add, 0 to change          （人看了一眼，觉得没问题）
T1  同事合并了另一个 MR，改了同一个模块
T2  apply → 实际变成 3 add + 2 destroy      （没人看过这两条 destroy）
```

所以本方案的三条硬性规则：

1. **apply 只接受 plan 文件**，不接受"重新 plan 再 apply"。`plan -out=tfplan` 落盘，
   apply 读同一个文件，中间态不重新计算。
2. **plan 与 apply 之间校验 state serial + commit sha**。任一变化，该 plan 作废，要求重跑。
3. **一个 workspace 同一时刻只有一把锁**，plan 排队、apply 排队，不并发。

这三条不实现，后面做再多界面都是装饰。

---

## 2. 总体结构

```
                     ┌──────────── GitLab（唯一真相） ────────────┐
                     │  infra/aliyun/network   infra/aws/eks ...  │
                     └───────▲───────────────────────┬────────────┘
                    MR 提交/评审                     │ 拉代码（按 commit sha）
                     ┌───────┴───────────────────────▼────────────┐
  浏览器 ──▶ cored   │  core_iac_workspaces / core_iac_runs       │
                     │  （只存元数据 + 结果，不存 HCL）           │
                     └───────┬───────────────────────▲────────────┘
                   抢任务(SKIP LOCKED)               │ 结果/日志/摘要
                             ▼                       │
                     ┌───────────────────────────────┴────────────┐
                     │  ops-hub-tfrun（Deployment，N 副本）       │
                     │  · 无 k8s RBAC、出口白名单                 │
                     │  · 出口只放行：云 API / 对象存储 / GitLab  │
                     │  · 每 run 独立 HOME + TMPDIR + 只读 rootfs │
                     └───────┬───────────────────────┬────────────┘
                             │                       │
                    短期凭证(OIDC)           state / plan artifact
                             ▼                       ▼
                  阿里云 RRSA / 腾讯云 TKE-CAM / AWS IRSA      S3 兼容桶
```

为什么是常驻 worker 而不是「每次 run 起一个 Job」：起 Job 需要 cored 或 worker 持有
`create pods` 权限，等于把集群的一个写入口挂在一个"执行任意云操作"的组件上。
常驻 worker 抢任务的模式与现有 agent 通道一致（`FOR UPDATE SKIP LOCKED`），
隔离靠 pod 级 securityContext + 每次 run 独立工作目录，够用。
真需要强隔离（不可信代码、多租户）时，把 worker 内部从"起子进程"改成"起 Job"即可，
**run 的状态机不变**，这是刻意留的替换点。

---

## 3. 多云凭据：只认工作负载身份

平台上**不存**任何云的 AccessKey。三条云都用各自的 SA → 云角色联邦：

| 云 | 机制 | 凭据在 runner 里以什么形式出现 | 仓库里的 provider 声明 |
|---|---|---|---|
| AWS | EKS OIDC Provider + IAM Role 信任 `system:serviceaccount:ops-hub:tfrun` | `AWS_ROLE_ARN` + `AWS_WEB_IDENTITY_TOKEN_FILE` | `provider "aws" {}` |
| 阿里云 | ACK：RRSA；非 ACK：自建 OIDC 联邦（§3.1） | `ALIBABA_CLOUD_ROLE_ARN` / `..._OIDC_PROVIDER_ARN` / `..._OIDC_TOKEN(_FILE)` | `provider "alicloud" {}` |
| 腾讯云 | TKE ServiceAccount 绑定 CAM 角色 | TKE 注入的临时密钥环境变量（含 token） | `provider "tencentcloud" {}` |

合起来只需**一个 ServiceAccount、三个角色 ARN**。这里有一条容易被"方便"带偏的界线：

> **平台只注入身份（环境变量），不生成任何 `.tf`。**

区域、账号、副本数这类**决策**留在 Git 的变量与 tfvars 里。理由不是洁癖：

- 仓库里通常已经有 `provider "alicloud" {}`，平台再写一个进去会直接报
  `Duplicate provider configuration`，plan 起不来；
- 生成出来的 `.tf` 不在 Git 里，同一个 commit 在平台和本地会跑出不同结果，"可复现"当场作废；
- 生成文件没有 owner：改它的人不看 diff，看 diff 的人不知道它会被覆盖。

代价是仓库要接受"身份由运行环境提供"这一约定。准入检查只需要拦两类目录：写死 AK 的、
在 `provider` 里按环境写死 region/account 的——plan 前跑一条 `grep -E "access_key|secret_key"`
就够，不必上策略引擎。

### 3.1 集群不是 ACK 时：把 authd 当 OIDC 提供方

ACK 之外（k3s、自建 k8s）**没有 RRSA 可用**：集群自己的 issuer 是
`https://kubernetes.default.svc.cluster.local` 这类内部地址，云厂商拉不到
`/.well-known/openid-configuration` 和 JWKS，验签无从谈起。本集群实测就是这个值，
所以早期按 ACK 写的方案在这里不成立 —— 这一条是踩过才补的。

替代方案是让**平台自己的 authd 当 OIDC 提供方**：issuer 公网可达、JWKS 公开，
只缺一种「机器来换 token」的授权类型，我们补了 `client_credentials`。

| 环节 | 取值 |
|---|---|
| issuer | `https://hub.ss-vip.cn` |
| token 端点 | `POST /oauth/token`，`grant_type=client_credentials` |
| 客户端 | 机密客户端，注册时带 `machine` scope（没有它就没有机器身份） |
| token 声明 | `sub` = `aud` = client_id，不含 email/name/groups，15 分钟过期，不发 refresh token |
| 云侧 | RAM 的 OIDC 提供商（issuer 同上，客户端 ID = client_id）；角色信任 `oidc:sub` = client_id |
| runner 侧 | 自己调 `AssumeRoleWithOIDC` 拿 1 小时临时凭证，再注入 `ALIBABA_CLOUD_ACCESS_KEY_ID/SECRET/SECURITY_TOKEN` |

三个刻意的设计：

- **`sub` 用 client_id，不用 SA 名**：这条链上没有 k8s 参与，身份就是「哪个客户端」。
  钉 client_id 才能做到「吊销一个客户端 = 吊销一把身份」。
- **不发 refresh token**：机器随时能用 secret 再换，refresh token 只会变成第二份长期凭据。
- **`aud` 是字符串不是数组**：`Sign` 走的 `ClaimStrings` 会序列化成 `["x"]`，
  而阿里云按字符串校验，数组直接被拒且报错不提数组。所以机器 token 单独一套 claims。

⚠️ 为什么要 runner 自己换：alicloud provider **1.x 没有 OIDC 参数**——provider 只认
`access_key + security_token`（或 `credentials_uri`），不会替我们调 `AssumeRoleWithOIDC`。
所以这一步必须自己做，注入的仍是 1 小时临时凭证，不是长期密钥。
代价是一次 run 超过 1 小时会失效（超长 apply 要注意）。

代价要认：这把身份不区分工作区。同一个客户端能扮演所有信任它的角色（prod / staging），
隔离靠「每个环境一个角色 + 各自的信任策略」。要更强隔离就每环境一个客户端。

**为什么不用静态密钥**：一把 AK 意味着"抄走就能永久用"，而平台上任何能看日志、
能读 DB 备份、能 exec 进 runner 的人都会顺带拿到它。联邦凭证 1 小时过期，
且绑定在固定的 SA 上——泄露半径从"整个账号"缩到"一次运行"。

**过渡态**：自建 k8s 或 IDC 里的场景拿不到 OIDC，允许 `cred_mode=static`，
密钥存 K8s Secret（外部 KMS 加密），DB 只存 `secret_ref`。这类账号在界面上必须显式标
「静态密钥」并在账号列表里可筛选——**让技术债可见，是控制它的唯一办法**。

需要提前确认的前置条件（见 §14）：集群是否有稳定公网出口；没有的话每个云要开
VPC 终端节点（PrivateLink / 私网接入点），否则 plan 直接超时，且报错信息很难指向网络。

---

## 4. State：一桶多前缀，平台锁为主

```
s3://ops-hub-tfstate/
  aliyun/prod/network/terraform.tfstate
  tencent/prod/cvm/terraform.tfstate
  aws/staging/eks/terraform.tfstate
  （plan 文件不在这个桶：放 artifacts 桶的 _plans/<workspace>/<run_id>.tfplan，
    因为它含明文敏感值，要能单独设 1 天生命周期）
```

- **一个桶、前缀按 `<云>/<env>/<workspace>` 分层**。不按云分桶——分桶之后权限模型要维护三份，
  而"按前缀授权"在 S3 系后端是一行 policy。
- **后端选型**：优先 MinIO（集群内，跨云中立）或已有对象存储。用云厂商自己的 OSS/COS 也可以，
  但要先验证**条件写**是否支持 `use_lockfile`（Terraform ≥ 1.10 的 S3 原生锁）。
  不支持时退化为 `-lock=false` + 平台 advisory lock。
- **平台锁是主锁，state 锁是兜底**。原因：平台是唯一写入者，人不能直连 state
  （桶凭据只给 runner，不给任何人）。这条必须写进运维规范，否则有人本地 `terraform apply`
  就把整套锁绕过去了。
- **桶必须开版本化**。state 损坏是少数"删了就完蛋"的场景之一，版本化是唯一便宜的后悔药。
- **state 里有明文 secret**（provider 生成的密码、TLS 私钥）。所以 state 读权限 = 平台的
  最高敏感级：前端永远不展示原始 state，只展示解析后的资源清单。

plan 文件同理：`terraform show -json <planfile>` 抽出摘要入库，原始 plan 加密存对象存储、
24 小时过期。**摘要用于人看，原文件只用于 apply**，避免"界面上看到的和实际 apply 的不是一份"。

---

## 5. 工作区：一个目录 × 一个账号 × 一个环境

```sql
CREATE TABLE core_iac_workspaces (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name          text NOT NULL UNIQUE,          -- aliyun-prod-network
    repo_url      text NOT NULL,
    path          text NOT NULL,                 -- infra/aliyun/network
    default_ref   text NOT NULL DEFAULT 'main',
    account_id    uuid NOT NULL REFERENCES core_iac_cloud_accounts(id),
    env           text NOT NULL,                 -- prod | staging | dev
    tf_version    text NOT NULL,                 -- 白名单内，1.9 / 1.10
    backend_key   text NOT NULL,                 -- 由 name 推导，不可手改
    vars          jsonb NOT NULL DEFAULT '{}',   -- 非敏感变量
    secret_refs   jsonb NOT NULL DEFAULT '{}',   -- 变量名 → K8s Secret key，不存值
    auto_plan     text NOT NULL DEFAULT '',      -- cron，空=不定时；'' 之外一律按漂移检测处理
    allow_destroy boolean NOT NULL DEFAULT false,
    last_applied_sha text NOT NULL DEFAULT '',   -- 漂移检测的基线，见 §12
    drift_state   text NOT NULL DEFAULT 'unknown', -- clean | drifted | unknown | pending_change
    drift_checked_at timestamptz,
    owner_team    text NOT NULL DEFAULT '',
    enabled       boolean NOT NULL DEFAULT true,
    created_by    text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);
```

几个刻意的约束：

- **`backend_key` 由 `name` 推导、不可改**。改名 = 换 state 文件 = 全量重建，这是最贵的事故。
  真要改，只能新建工作区 + `terraform state mv`，走人工流程。
- **变量分两栏**：`vars` 明文（region、副本数这类），`secret_refs` 只存引用。
  runner 起任务时把 Secret 挂成 tmpfs 里的 `*.auto.tfvars.json`，run 结束即销毁。
- **`allow_destroy` 是工作区级开关**，默认 false。prod 的 destroy 需要单独打开，
  和"有 apply 权限"分开——能改一台机器和能删掉整个 VPC 不是一个量级的授权。
- **env 只用来分隔 state 与权限，不做变量注入**。不同环境之间的差异必须体现在目录或 tfvars 里，
  否则"同一个目录、靠平台注入不同变量"会让 plan 结果无法从 Git 复现。

---

## 6. 运行模型：plan 是一等公民

```sql
CREATE TABLE core_iac_runs (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    uuid NOT NULL REFERENCES core_iac_workspaces(id),
    kind            text NOT NULL,              -- plan | apply | destroy | import | drift
    trigger         text NOT NULL,              -- manual | mr | schedule | drift | retry
    ref             text NOT NULL,              -- 分支或 tag
    commit_sha      text NOT NULL,              -- 实际跑的提交，必须落库
    plan_run_id     uuid REFERENCES core_iac_runs(id),  -- apply 必填
    state_serial    bigint,                     -- plan 时的 serial，apply 前比对
    add_count       int NOT NULL DEFAULT 0,
    change_count    int NOT NULL DEFAULT 0,
    destroy_count   int NOT NULL DEFAULT 0,
    state           text NOT NULL DEFAULT 'queued',
    -- queued | running | planned | applying | succeeded | failed | canceled | stale
    exit_code       int,
    error           text NOT NULL DEFAULT '',
    log_key         text NOT NULL DEFAULT '',   -- 对象存储 key，日志不进 PG
    requested_by    text NOT NULL DEFAULT '',
    requested_id    uuid,
    created_at      timestamptz NOT NULL DEFAULT now(),
    started_at      timestamptz,
    finished_at     timestamptz
);
CREATE INDEX idx_iac_runs_ws ON core_iac_runs (workspace_id, created_at DESC);
```

**状态机**（apply 的合法性只由状态机保证，不靠前端按钮置灰）：

```
plan:     queued → running → planned
                          ↘ failed
apply:    (plan_run 必须是 planned 且未过期)
          queued → running → applying → succeeded
                                     ↘ failed
destroy:  同 apply，但要求 workspace.allow_destroy = true
```

规则实现要点：

- **`stale` 是一个独立状态**，不是失败。plan 之后 state serial 变了（别人 apply 过）或
  commit 变了（分支有新提交）→ 该 plan 标 `stale`，apply 接口直接 409，前端提示「计划已过期，请重跑」。
  这和作业域把 `lost` / `unknown` 分开是同一个道理：**知道"没生效"和知道"不知道有没有生效"
  必须能区分**，否则人只能盲重试。
- **apply 不重新 plan**。`terraform apply tfplan` 会校验 plan 与当前 state 是否一致，
  不一致直接报错退出——这是我们想要的第二道闸。
- **run 存 `commit_sha` 而不是分支名**。分支会移动，三个月后无法解释"当时跑的是哪份代码"。
- **日志不进 PG**。一次 plan 的日志常常几 MB，逐行入库既拖慢库也撑大备份。
  日志写对象存储、DB 只存 `log_key`，前端按 key 拉流。这与作业域的 `core_job_logs`
  选择不同，原因是那儿的日志是"每机几行"，这儿是"单次几 MB"。

---

## 7. 执行器 `ops-hub-tfrun`

一个二进制、一个 Deployment，和 cored 分开部署。职责极窄：抢任务 → 准备目录 → 跑 terraform →
回传结果。

```go
// 抢任务：同一 workspace 串行，不同 workspace 并行
SELECT id FROM core_iac_runs
WHERE state = 'queued'
  AND workspace_id NOT IN (SELECT workspace_id FROM core_iac_runs WHERE state IN ('running','applying'))
ORDER BY created_at
FOR UPDATE SKIP LOCKED
LIMIT 1;
```

Pod 规格（这些不是可选项，是准入门槛）：

```yaml
automountServiceAccountToken: true    # OIDC 联邦要这个 token（IRSA/RRSA 靠它换凭证）
                                      # 不做 k8s 事靠 RBAC：该 SA 不绑任何 Role
securityContext:
  runAsNonRoot: true
  readOnlyRootFilesystem: true
  allowPrivilegeEscalation: false
  capabilities: { drop: ["ALL"] }
resources:
  requests: { cpu: 500m, memory: 1Gi }
  limits:   { cpu: "2",  memory: 4Gi }   # terraform 大模块会吃内存，别给 512Mi
volumes:
  - name: work        # emptyDir，每次 run 清空
  - name: tfvars      # emptyDir + 从 Secret 写入，run 结束销毁
  - name: plugin-cache # PVC，复用 provider 二进制，否则每次 plan 重新下载 1GB
```

网络策略只放行：对象存储、GitLab、各云 API 域名（阿里云 `*.aliyuncs.com`、
腾讯云 `*.tencentcloudapi.com`、AWS `*.amazonaws.com`）。**默认拒绝**，
因为 runner 拿着三朵云的凭证，它是整个平台里最值得被攻破的 Pod。

几个实现上的硬要求：

- **「无 k8s 权限」靠 RBAC 实现，不靠关 token**。IRSA/RRSA 用的正是这个 SA token
  （由 webhook 投影成云侧可验的 OIDC 令牌）。写成 `automountServiceAccountToken: false`
  会把联邦一起关掉，症状是"pod 正常启动、但拿不到云凭证"，很容易被误判成网络或权限策略问题。
- **每次 run 独立 `HOME` 与 `TMPDIR`**。terraform 把凭证缓存、provider 缓存、plan 都放 `HOME`，
  共用目录会导致跨 run 串味，出问题时根本无法解释。
- **`.terraform.lock.hcl` 必须来自 Git**，不允许 runner 自己 `init -upgrade`。provider 版本漂移
  会让"同一份代码、同一次 plan"产出不同结果，而差异只在日志里一行。
- **插件缓存按 `provider@version` 分目录**，不加锁。多个 run 同时写同一目录会装出半截二进制，
  表现为随机的 "inconsistent provider"——这类故障排查成本极高。
- **超时**：plan 20 分钟、apply 60 分钟，到点 `SIGINT` 让 terraform 自己收尾（保存 state），
  再等 60 秒 `SIGKILL`。直接 kill 会留下 state 锁和半写状态。
- **取消**：与超时同一条路径。不要只改 DB 状态——不杀掉进程，它会继续 apply 并回写结果。

---

## 8. 代码入口：Git 是真相，平台是视图

用户选的是「两者都要」，具体形态要克制：

| 能力 | 形态 | 说明 |
|---|---|---|
| 查看代码 | 只读，走 GitLab API 拉目录树/文件 | 平台不落副本，不建自己的代码表 |
| 小改 | 单文件 textarea → 提交到新分支 + 建 MR | 走 `commits` API，绝不直接推 `main` |
| 发起 plan | 选工作区 + ref（分支/tag/sha） | 默认 `default_ref`，允许临时指定，但落库 |
| 发起 apply | 只能对某个 `planned` 的 plan run | 页面上就是「应用这次计划」，没有第二个按钮 |

不做多文件 IDE、不做分支管理、不做代码搜索——那是 GitLab 的活，重做一遍只会做得更差。

### 8.1 代码从哪来：不要求从零手写，但必须进 Git

前面说的"平台不生成 `.tf`"，指的是**运行时**不注入；不等于每个模块都要人对着空白文件写。
减负有三层，按投入产出排序：

| 层 | 做法 | 业务方要写什么 | 什么时候有 |
|---|---|---|---|
| 1 | 内部模块仓（`modules/aliyun/vpc`、`modules/aws/eks`…） | 一段 `module` 调用 + 变量，通常 20~40 行 | 阶段 0 就要有，先抽 3 个最高频的 |
| 2 | 工作区向导：选模板、填参数，平台生成骨架并**提交 MR** | 评审 MR；合并后归仓库 owner | 阶段 2 |
| 3 | 平台内改参数（tfvars、变量默认值），仍以 MR 提交 | 点几下，不碰 `.tf` 正文 | 阶段 2 |

第 2 层是这里唯一容易搞混的地方：**生成一次、提交进 Git、此后由人维护**，
和"每次 plan 前动态写进去"是两件不同的事。前者是脚手架，后者才是被否掉的运行时生成。
脚手架的内容（`backend`、`required_providers`、模块版本、一段 `module` 调用）都是固定写法，
评审时一眼能看完，不是黑盒。

判据只有两条：**生成物必须出现在 MR diff 里；合并后的修改不再经过平台。**
做不到就别做生成——宁可让人 `cp -r` 一个已有目录，再改三行。

还有一类需求会被混进来："我要一个 RDS，给我开一个"。这不是 IaC，是自助服务：
应该走资源申请（表单 → 后端调云 API，或调一个参数固定的 module），产物不需要人看见 HCL。
把它塞进 IaC 域，最后会得到一个既不能评审、也不能复用、还绕过 Git 的东西。

**审批不在平台内做**。仓库刚把平台审批删掉（`0028_drop_approvals.sql`），
不该为了 Terraform 再引回来。plan 评审的自然位置是 MR：

1. MR 打开/更新 → webhook 触发该目录对应工作区的 plan；
2. plan 摘要（add/change/destroy 计数 + 前 N 条变更）作为 commit status + MR note 回写；
3. GitLab MR approvals 通过 + 操作者有 `iac:apply` → 平台才允许 apply。

**不要做 `/apply` 评论命令**。MR 评论区是任何有读权限的人都能写字的地方，
把执行入口挂在评论上，等于把权限判定交给字符串匹配。

---

## 9. 数据模型（其余四张表）

```sql
-- 云账号：一个云 + 一个账号 + 一种联邦方式
CREATE TABLE core_iac_cloud_accounts (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    provider      text NOT NULL,                -- aliyun | tencent | aws
    name          text NOT NULL UNIQUE,
    account_id    text NOT NULL,                -- 云侧账号 ID
    default_region text NOT NULL,
    cred_mode     text NOT NULL DEFAULT 'oidc', -- oidc | static
    role_arn      text NOT NULL DEFAULT '',
    secret_ref    text NOT NULL DEFAULT '',     -- 仅 static 用
    max_parallel  int  NOT NULL DEFAULT 2,      -- 单账号并发上限（防 API 限流）
    created_by    text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now()
);

-- 资源快照：apply 成功后从 state 抽取，供资产页交叉校验
CREATE TABLE core_iac_resources (
    workspace_id uuid NOT NULL REFERENCES core_iac_workspaces(id) ON DELETE CASCADE,
    run_id       uuid NOT NULL REFERENCES core_iac_runs(id),
    provider     text NOT NULL,
    rtype        text NOT NULL,                 -- alicloud_instance / aws_vpc ...
    rname        text NOT NULL,
    rid          text NOT NULL DEFAULT '',      -- 云侧 ID（instance-id / arn）
    region       text NOT NULL DEFAULT '',
    attrs        jsonb NOT NULL DEFAULT '{}',   -- 只留白名单字段，state 原文不入库
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, rtype, rname)
);
```

`attrs` 只存白名单字段（ip、规格、标签、创建时间），**不存整个资源对象**。原因是
state 快照里有 password、private_key 这类字段，一旦整份入库，前面所有关于 state 的保护都白做。

---

## 10. 权限

新增四个能力（`internal/core/authz/caps.go`）：

| cap | 含义 | 默认给谁 |
|---|---|---|
| `iac:read` | 看工作区、run、日志、资源 | 全部角色 |
| `iac:plan` | 发起 plan / 漂移检测 | oncall、release、sre |
| `iac:apply` | 应用某个 plan、发起 destroy | sre（release 只给 staging） |
| `iac:admin` | 建/改工作区与云账号、改 `allow_destroy` | sre |

两条与现有体系对齐的规则：

- **不按 workspace 拆分角色，按团队 scope 过滤**。`authz.Scope` 已有 team 维度，
  workspace 有 `owner_team`，复用同一套 `assetScopeOf` 的写法，不新造一套。
- **`iac:apply` 与 `allow_destroy` 是两个独立条件**，destroy 还要二次输入工作区名。
  三重确认不是为了防手滑，是为了让"删掉 prod 网络"这件事在日志里有一个明确的、可追溯到人的时刻。

审计写 `core_audit`：谁、对哪个工作区、哪个 commit、plan 摘要、plan 文件 hash、结果。
**plan 文件 hash 必须记**——出事后要能证明"批的和跑的是同一份"。

---

## 11. 与资产域的联动（多云管理真正的价值）

能跑 terraform 只是入场券。多云管理真正难回答的是三个问题：

1. 这个账号下一共有多少资源，分布在哪些区域？
2. 这台机器是 terraform 建的还是人手工建的？归谁？
3. 这个资源最近一次变更是谁、为了什么？

做法：每次 apply 成功后，从 `terraform show -json` 抽 `managed` 资源写 `core_iac_resources`，
资产页新增「云资源」tab，与 `core_servers` 按 IP / instance-id 对齐：

| 组合 | 含义 | 页面动作 |
|---|---|---|
| tf 里有，台账也有 | 纳管完整 | 正常展示，可跳 run 历史 |
| tf 里有，台账没有 | 缺归属 | 提示「未登记负责人」，一键带出登记表单 |
| 台账有，tf 里没有 | 手工资源（漂移/技术债） | 标「非 IaC」，可筛出来做迁移计划 |
| 两边都没有，但云上存在 | 平台完全不知道 | 二期接云 API 全量巡检才能发现 |

**不做反向写入**：tf 的标签不能替代人工登记的归属。云标签是"谁创建时打的"，
归属是"现在谁负责"，这两件事在组织变动后必然分叉。

---

## 12. 漂移检测：先想清楚它测的是什么

漂移 = **云端实际状态与 state 记录不一致**。它不等于"云端和 Git 不一致"——那还混进了
"代码改了但还没 apply"。这两件事必须分开算，否则每周一早上会收到一堆假告警，
两周之后所有人开始无视它。

### 12.1 用哪个 commit 跑

关键决定：漂移 plan 跑**最后一次 apply 成功的 commit**（`last_applied_sha`），不是 `main` 的 HEAD。

- 跑 HEAD：MR 里已合并未 apply 的改动、或者刚合进来还没发版的提交，都会被算成"漂移"。
  告警里分不清"有人在控制台动了手"和"我们自己还没发"，等于没有告警。
- 跑 `last_applied_sha`：配置与 state 是同一份快照，plan 出来的任何 diff 只可能来自云端。

于是 workspace 多两个状态位（§5 已加列）：

| 字段 | 含义 |
|---|---|
| `last_applied_sha` | 最后一次 apply 成功的 commit，漂移基线 |
| `drift_state` | `clean` / `drifted` / `unknown` / `pending_change` |

`pending_change` 必须单独存在：HEAD 已经领先 `last_applied_sha`，说明"有新改动没部署"。
这时不做漂移判定（判了也解释不清），只在列表标"待部署"。把"没部署"和"被改过"
混成一个红点，是这类监控最常见的失败方式。

### 12.2 怎么跑

与普通 plan 共用同一条链路，`kind='drift'`，只是参数和优先级不同：

- `plan -refresh=true -detailed-exitcode`：退出码 2 = 有差异，0 = 干净，1 = 出错。
- **不抢写锁**：plan 不持久化 refresh 结果（只在内存），不阻塞人工 apply。
  排队时 apply 优先，drift 是可丢弃的低优先级任务，被挤掉就下一轮。
- **失败必须与"干净"区分**：凭证过期、API 限流、provider 崩溃都返回 1。
  连续 3 次失败 → `unknown` + 告警"检测能力失效"。**监控自己坏掉却显示全绿**，
  是这类系统最典型的事故，比漏报某一次漂移严重得多。

频率按"漂移的代价"分，不按资源数分：

| 分层 | 频率 | 理由 |
|---|---|---|
| prod 网络 / 安全组 / IAM | 每天 | 一条放通 `0.0.0.0/0` 的规则，晚一天发现代价很大 |
| prod 计算 / 存储 | 每周 | 规格被人改了，影响可控 |
| staging / dev | 不定时，手动 | 天天在变，测出来也是噪音 |

调度实现：K8s CronJob（`ops-hub-tfrun` 镜像带 `-scan-drift`）调
`POST /api/v1/iac/drift/scan`，服务端按「启用 + 有 last_applied_sha + 距上次检测超过阈值 +
没有在跑的 drift」挑候选，幂等入队。**扫描接口只能入队检测，不能发起 apply**——
检测出来的计划挂在列表里等人点。调度放 K8s 而不是进程内 goroutine：
多副本不会重复触发，手动补扫就是 `kubectl create job --from=cronjob/ops-hub-iac-drift`。

任务加 ±30 分钟随机抖动并错开整点，同一云账号受 `max_parallel` 限制。
一次全量 refresh 是"每资源一次 API 调用"，上千资源的 workspace 跑十几分钟很正常——
别规划"每小时全量扫一遍"。

### 12.5 按地址修复：为什么不走 CI

**结论**：部署（改代码）走 CI；修复（不改代码）留在平台。两者用不同角色、不同 session 名，
审计上能区分。

理由：修复不改仓库、不产生 commit，让 CI 跑一次「历史提交 + 指定资源」的 pipeline，
除了多一层调度没有收益，反而要求平台能触发 pipeline、还要处理"pipeline 报告没回来"。
代价是平台重新持有写权限 —— 所以必须把它约束成**权限大、能力窄**：

| 约束 | 服务端怎么保证 |
|---|---|
| 只修漂移项 | 地址必须 ⊆ 当前 `open` 的漂移条目，否则 400 |
| 只改指定资源 | 一定带 `-target`；空地址列表直接拒绝（那是部署，不是修复） |
| 只基于已部署的代码 | 强制 `last_applied_sha`，永不 checkout HEAD |
| 不推进基线 | `KindRepair` 不更新 `last_applied_sha`（代码没变，只是把现实拉回来） |
| 修完能收敛 | 成功后自动入队一次 drift 复核，否则界面会一直显示「有漂移」 |

`-target` 是 Terraform 官方标注「尽量别用」的参数，这里用它是因为**意图就是不要动其它资源**。
这个判断必须写在文档里，否则后人看到 `-target` 会以为是偷懒。

### 12.6 云端清单：可配置的同步范围

Terraform 只看 state，「云端有、state 里没有」的账外资源它永远发现不了。
所以平台自己调 `Describe*` 拉清单，按账号勾选要同步哪些类型（默认网络 + 计算）。

三条实现约束：

- **没勾的类型不参与「未纳管」判定**。只开了 VPC 却把 RDS 全标成未纳管，
  那是噪音不是发现。
- **权限不足 ≠ 没有资源**。阿里云返回 `Forbidden.*` 时必须单列 `permission_denied`，
  当成空列表就是最典型的假绿。
- **单类型失败不拖垮整轮**。一个服务限流或 API 改版，只让那一类标红。

采集用与 runner 相同的 OIDC 客户端，但 `RoleSessionName` 不同（`opshub-inventory`），
云审计里能区分「平台采集」和「runner 执行」。

**已知限制：当前采集不是只读的。** 采集和修复共用同一个角色与同一个 OIDC 客户端，
所以「平台采集只读」这件事**不成立**——cored 手里那把密钥同样能换到可写角色。
`RoleSessionName` 只是审计标签，不是权限边界，阿里云也不支持按会话名做策略条件。

要真正隔离，需要同时拆两样：新建 OIDC 客户端 `opshub-inventory`（`sub` 不同）+
只读角色只信任这个 `sub`；cored 只拿这个客户端的密钥。这一步没做之前，
任何"清单是只读的"说法都是错的。

### 12.3 plan 看不到的那一半

Terraform 只能回答两类问题：

1. state 里有、云端变了 → 能发现（update / delete）
2. config 里有、state 里没有 → 能发现（create）

它**发现不了**第三类："云端有，config 和 state 都没有"的资源——人工在控制台开的机器、
别人用别的工具建的桶。这些叫**账外资源**，恰恰是多云管理最该看见的东西。

所以要两条腿，别指望一条：

| 检测 | 覆盖 | 实现 | 阶段 |
|---|---|---|---|
| plan 对账 | 已纳管资源的漂移 | §12.1 / §12.2 | 2 |
| 云 API 巡检 | 账外资源 | 阿里云 Config / 腾讯云 Config / AWS Resource Explorer | 3 |

第二条不要一上来做实时：先每周拉一次资源清单快照，和 `core_iac_resources` 做差集，
差出来的进"未纳管"（§11 的四象限用的是同一张表）。**先让人能看见，再谈自动化。**

### 12.4 检测到之后做什么

**不自动 apply。** 漂移说明有人绕过了平台，自动 apply 会把证据抹掉，还可能覆盖对方
正在做的紧急修复。处置只有三条路，都要人点：

| 动作 | 语义 | 风险 |
|---|---|---|
| 按期望态收敛 | 重新走 plan → apply | 覆盖别人的改动，必须看清 diff |
| 接受现状 | `apply -refresh-only` 更新 state，再改代码对齐 | 等于把这次改动合法化，必须留原因 |
| 忽略 | 按 attribute path 忽略，**带 TTL 与 owner** | 永久忽略 = 关掉监控 |

忽略规则必须带过期时间。现实中云侧自己会改字段（RDS 维护窗口、ASG 扩缩、
成本系统批量打标签），这些不处理，漂移监控上线两周就会被静音，然后再没人看。

```sql
CREATE TABLE core_iac_drift_items (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL REFERENCES core_iac_workspaces(id) ON DELETE CASCADE,
    run_id       uuid NOT NULL,
    address      text NOT NULL,                  -- alicloud_security_group_rule.allow_all
    actions      text NOT NULL,                  -- update | delete | create
    attr_path    text NOT NULL DEFAULT '',       -- 具体字段；空表示整条资源
    summary      text NOT NULL DEFAULT '',
    state        text NOT NULL DEFAULT 'open',   -- open | accepted | ignored | resolved
    ignored_until timestamptz,                   -- 忽略必须带到期时间
    first_seen   timestamptz NOT NULL DEFAULT now(),
    last_seen    timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, address, attr_path)
);
```

明细不进 run 的历史摘要，是因为列表页要按 workspace 聚合未处置项，
不该每次去解析历史 run 的 plan JSON。

### 12.5 告警走哪条链路

推一条指标 `opshub_iac_drift{workspace,env,account} = 未处置项数` 到 VictoriaMetrics，
**复用现有的告警规则、静默和值班链路**。别为漂移再造一套通知系统：
静默、抑制、升级这三件事已经有人踩过坑了，重做一遍只会更差。

同时进待办面板（`TodoPanel` 已存在），按 `owner_team` 分发——漂移不是"告警"，是"该谁修"。

---

## 13. 安全清单

- runner 是唯一持有云凭证的组件，**它不能有 k8s API 权限**，也不能被 exec（关掉 `kubectl exec`
  的 RBAC，只有 break-glass 角色可以临时开）。
- 日志按 workspace 的 `owner_team` 授权读取；`TF_LOG` 默认关闭，需要排障时按次开启并标记为敏感。
- `terraform output -json` 里 `sensitive: true` 的值一律不入库、不回显。
- plan 文件、state 桶、日志桶三者使用不同前缀与不同凭据，最小权限。
- 云账号角色只授予必要的 action 白名单（阿里云自定义 RAM policy、AWS IAM policy 由 tf 自己管），
  并且**禁止 `*:*`**——一个能删 RDS 的 runner 和一个能改账号权限的 runner 完全不同。
- 定时漂移检测只跑 plan，不自动 apply。自动 apply 的诱惑很大，但它把"人在环里"这个前提取消了。

---

## 14. 落地阶段

| 阶段 | 内容 | 验收 |
|---|---|---|
| 0 | tfrun + S3/MinIO backend + 静态密钥单账号；plan/apply/destroy 跑通；日志与 state 落地；同步抽出 3 个内部模块 | 一个真实模块：plan → apply → 改一行 → 再 plan 看到 1 change → destroy 干净；另一个目录只写 module 调用也能跑 |
| 1 | 工作区/云账号管理 + 三云 OIDC 联邦 + 前端域（工作区/运行/日志/计划详情） | 三个账号各跑通一次 apply，日志里确认无 AK |
| 2 | GitLab MR 集成（自动 plan + 回写）+ 漂移检测（基线 sha、`unknown` 状态、忽略带 TTL）+ `stale` 校验 + 资源快照进资产页 + 工作区向导（生成骨架并提 MR） | 改一个 MR 能自动出 plan，apply 过期计划被 409；控制台改一条安全组规则，次日标 drifted 且能指出是哪条资源；凭证失效时标 unknown 而不是 clean |
| 3 | 并发与限流、destroy 二次确认、策略检查（conftest/OPA，先只报不拦）、云 API 清单巡检（账外资源）、Job 级强隔离（可选） | 同一账号并发 5 个 plan 不触发云 API 限流；手工在控制台开的实例能出现在「未纳管」列表里 |

阶段 0 不要接 OIDC。联邦配置（三朵云各一套 trust policy）是整个方案里最容易卡住的部分，
先用一把临时 AK 把"执行链路 + 状态 + 日志"跑通，再换凭证。**把不确定性和业务逻辑分开验证**，
否则出问题时无法判断是 "plan 逻辑错了" 还是 "拿不到凭证"。

---

## 15. 待拍板

1. **state 桶**：集群内 MinIO / 已有对象存储 / 某朵云的对象存储。倾向 MinIO（跨云中立），
   但要接受它自身的备份与高可用是新增运维面。
2. **集群出口**：三个云 API 是否可从集群直连；不通则需要各云 PrivateLink，这会影响阶段 1 的排期。
3. **腾讯云联邦细节**：TKE 的 SA→CAM 角色绑定是否已在用，provider 版本对临时密钥的支持需实测。
4. **GitLab webhook 可达性**：自建 `gitlab.ss-vip.cn` 到 cored 的网络路径，以及 webhook 签名密钥的存放。
5. **worker 隔离等级**：阶段 0/1 用常驻 Deployment，是否需要在阶段 3 之前就上 Job 模式
   （取决于是否要接外部团队的 tf 代码）。
6. **平台内编辑的边界**：单文件改动 + 建 MR 已经够，还是需要多文件？后者建议直接跳转 GitLab。

---

## 16. 当前实现（阶段 0 切片）

这一版落的是「能跑通一条真实链路」的最小集合，不是全部设计。

**已实现**

| 位置 | 内容 |
|---|---|
| `0029_iac.sql` | 云账号 / 工作区 / 运行 / 资源快照 / 漂移明细五张表 |
| `internal/iac` | 类型与状态机常量、`ValidateAccount/Workspace/Run`、plan 与 state 解析、Store |
| `internal/iac/exec` | git checkout（按 sha 拉历史提交）、backend 配置、init/plan/apply/destroy、超时与 SIGINT、失败写库 |
| `internal/iac/artifact` | 日志与 plan 文件存储：local + S3 兼容（minio-go） |
| `cmd/tfrun` | 执行器入口；helm 的 `deployment-tfrun.yaml`；`Dockerfile.tfrun` |
| `cored` | 12 个接口、4 个能力（`iac:read/plan/apply/admin`），按团队 scope 过滤 |
| `web/src/views/Iac.vue` | 工作区 / 运行记录 / 云账号三个页签，计划、应用、中止、日志轮询 |

几个实现时的具体决定：

- **apply 跑 plan 的 commit**，不是当前 HEAD。否则应用时用的是「最新的代码 + 旧的计划」，
  正好绕开了 plan 的评审。
- **destroy 走 `plan -destroy` + apply 那份文件**，所以它和 apply 一样只认 plan 产物，
  只是不需要人先点一次 plan。
- **日志按 3 秒整段覆盖上传**。逐行上传是请求风暴；跑完再传则卡住时什么都看不到。
- **漂移检测跑 `last_applied_sha`**，没有成功 apply 记录时标 `unknown`，不是 `clean`。

**还没做（按优先级）**

1. GitLab MR webhook：自动 plan + 摘要回写 commit status（§8）。
2. `auto_plan` 的调度器：字段已留，目前只有手动与 `kind=drift` 的执行能力，没有 cron。
3. 漂移项的处置接口：接受现状 / 忽略（带 TTL）——表结构已按这个设计。
4. plan 文件 24h 清理（现在依赖桶的生命周期规则，平台不主动删）。
5. 按云账号的 `max_parallel` 限流：`Claim` 目前只保证「同一工作区串行」。
6. 资源快照与 `core_servers` 的交叉校验页面（§11 的四象限）。
7. `import` 类型：只有枚举，没有入口。

**验证状态**：单测覆盖了 plan/state 解析（含密码字段不泄漏）、工作区与运行校验、
backend 配置、日志截断。**没有在真实 PG + 真实云账号上端到端跑过**——首次联调重点看
`terraform init` 的 backend 参数、apply 时的 serial 比对，以及取消是否真的收掉了 provider 子进程。

---

## 17. 上线检查（这一版能不能部署）

依赖已经就位，只剩「镜像推上去 + ArgoCD 同步」这一步。下面这张表是**出了问题时**
最先看的东西，不要跳过。

### 前置（已就位）

| 依赖 | 现状 | 缺了会怎样 |
|---|---|---|
| MinIO 桶 `ops-hub-tfstate` / `ops-hub-tf-artifacts` | gitops 的 `minio-init` Job 声明式创建，state 桶开版本化 | init 失败；退回本地 state 则 Pod 一重启就丢 |
| 专用账号 `tfrun`（策略 `ops-hub-tfrun`） | 同上；只允许这两个桶 | 用 root 跑 runner 等于把 GitLab 的桶一起交出去 |
| `_plans/` 前缀 1 天生命周期 | 同上（`mc ilm rule add`） | plan 文件里的明文敏感值会一直留着 |
| MinIO 内网地址 | `http://minio.minio.svc:9000`（ns `minio`，GitLab 也用它） | init 连不上，报错指向网络 |
| `ops-hub-tfrun` ServiceAccount | chart 创建（不绑任何 Role） | Pod `Pending: serviceaccount not found` |
| `ops-hub-tfrun-minio` Secret | gitops `62-ops-hub.yaml` 下发 | tfrun 起得来，但 init 401 |
| `IAC_GIT_TOKEN` / `IAC_GIT_USER`（私有仓库才需要） | gitops 已下发（deploy token，只读，2027-12 到期） | 只能跑公开仓库 |

**外网 443 只挂了 Console，S3 API 没有对外暴露**。所以 runner 必须用 Service DNS，
不要图省事写 `https://minio.ss-vip.cn`。

### 顺序

1. **填云角色注解**：`tfrun.serviceAccountAnnotations` 按集群所在云填一个
   （AWS `eks.amazonaws.com/role-arn` / 阿里云 `pod-identity.alibabacloud.com/role-name`；
   腾讯云在 TKE 控制台把 SA 与 CAM 角色绑定）。信任主体是
   `system:serviceaccount:ops-hub:ops-hub-tfrun`，**不要给它任何 RoleBinding**。
2. **合并**：CI 多推一个 `ops-hub-tfrun` 镜像，并把 values 里五个镜像 tag 一起回写。
   必须确认 `tfrunImage` 已指向 `sha-<本次提交>` —— 没回写就是 `ImagePullBackOff`。
3. **同步后检查**：
   - `kubectl -n ops-hub logs deploy/ops-hub-core | grep 迁移`，确认 0029 已执行；
   - `kubectl -n ops-hub get pod -l app.kubernetes.io/name=ops-hub-tfrun` 为 Running；
   - `kubectl -n ops-hub exec deploy/ops-hub-tfrun -- terraform version`；
   - `kubectl -n ops-hub exec deploy/ops-hub-tfrun -- git ls-remote <repo> HEAD`。
4. **跑第一条链路**：登记云账号 → 建工作区 → 点「计划」。第一次必然有摩擦，重点看
   `terraform init` 的 backend 参数和「应用」时的 serial 比对。
   仓库里的模块必须有 `backend "s3" {}` 空块（参数由 runner 通过 `-backend-config` 注入）。
   没有的话 runner 直接拒跑 —— 退回本地 state 的表现是「一切成功，重启后资源全部重建」。

### 回滚

回镜像即可。0029 只新增表、不改老表，旧代码不读这些表，回滚不会坏数据。
唯一要注意的是：回滚期间如果有 run 在跑，它的结果会停留在运行中（没有新版 tfrun 回写），
人工把状态改成 failed 并确认云端实际状态。

### 国内集群必须配 provider 镜像

不配 `tfrun.providerMirror` 时，`terraform init` 会去 registry.terraform.io 下载 provider：
在国内集群上**不报错，只是长时间卡住**，表现为 run 一直「运行中」、日志停在 init 那一行。
镜像配置通过 ConfigMap 挂成 `TF_CLI_CONFIG_FILE`，默认指向阿里云镜像。

### 已知会不舒服但可以先接受的两点

- `auto_plan` 字段还没有调度器：漂移检测只能手动点「计划」，或等下一阶段接 cron。
- 每次同步都会重跑 `minio-init`（它是 Sync hook）：命令幂等，但会有几秒的 Job 活动。
