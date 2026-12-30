# 发布域 · 发布晋级设计与原型（方案 B：ops-hub 自实现）

| 项 | 内容 |
|---|---|
| 版本 | v0.13 · 2026-12-29（v0.4 方案 B；v0.5 建应用向导；v0.6 仓库应用级 + 读组件；v0.7 仓库凭据；v0.8 先连接仓库 → 从仓库文件列表选生效文件；v0.9 凭据加密入平台库 + 主密钥走 env（ADR 0006）；v0.10 SSH 默认 / 文件列表过滤 / 生效文件不手填 / 改凭据留空语义 / 主密钥缺失降级；v0.11 关闭业务 Application 自动同步 + 平台持 sync token：一次 commit 写两侧 key + 两次 sync（next 先、main 后）；回滚 = 一次 commit 恢复两侧 key + sync 已同步侧；v0.12 未决项收口：Kargo 资产置 enabled:false / 多组件单文件嵌套 key / 未变组件不写 commit / ?app= 取第一个可见应用 / 观察窗 INCONCLUSIVE 停 observing 可重判；v0.13 未决项收口：应用名复用现有 id（App 注解是 platform.io/release-unit）/ independent 落点辅助发现（M5）/ 版本源凭据（Nexus 匿名读、镜像&git 走平台 env）/ 读写凭据先一份 / 选文件不校验 key / 文件解析单文件 ≤1MB、整体 15s；v0.14 执行动作异步（202 受理、后台等收敛；僵死运行态单兜底扫描）、建单版本只能选版本发现器已发现的、向导绑定 Argo CD 应用改为查列表选择） |
| 应用登记 | 页面「新建发布应用」4 步向导 → 落 `release_apps` 表；`releaseApps` 配置仅作初始种子（§2A.3） |
| 文档性质 | **设计草案**：确认「ops-hub 怎么自己写 gitops 生效文件完成晋级」的流程、状态机、接口与页面结构，以及「发布应用」怎么在页面上新建/管理 |
| 关系 | 取代 effi-platform 的发布执行链路（`gitwrite` 退役）；保留其九条风险规则与连接池预算算法 |
| 配套原型 | [`design/release-preview.html`](design/release-preview.html)（静态可点，亮/暗双主题） |
| Kargo 现状 | **不再参与发布链路**。gitops 的 `templates/100-kargo.yaml`（chart 安装）与 `templates/101-kargo-serving-cd.yaml`（serving 的 Project/Warehouse/Stage）：**M3 上线后先 `kargoServingCd.enabled: false` 停用（模板保留一个发布周期兜底），M4 收尾再删**；Kargo UI 仅留本地账号排障、不再走 SSO |
| 已接入业务 | 首批 serving（单组件 `locked`），接着接入一个多组件产品；**新应用一律走页面「新建发布应用」登记（不再手改 `releaseApps` 配置）**；详见 §2A |

> **v0.4 变更摘要**（相对 v0.3 的 Kargo 集成方案）：原 Kargo 承担的三件事——**版本发现（Warehouse）**、**制品不可变身份（Freight）**、**晋级写入（Promotion）**——全部由 ops-hub 接回：版本发现器扫版本源写平台表；发布单 `components[]` 快照代替 Freight 锁版；执行器直接改 gitops 生效文件并 commit/push，Argo CD（v0.4 时是 `automated + selfHeal`，**v0.11 起改为关闭业务 App 自动同步、平台持写 token 调两次 sync**，见 ADR 0007）自动收敛。**不再有「由人改仓库」的环节，也不再需要平台去调 Kargo API。**

---

## 1. 分工：谁是什么

一句话：**ops-hub 管单、管写、也管触发同步；Argo CD 只管收敛。** 两者都不碰集群（ops-hub 不调 kube-apiserver；对 Argo CD 只读状态 + 调 sync）。

| 关注点 | 归属 | 说明 |
|---|---|---|
| 版本发现 | **ops-hub 版本发现器** | 按 `releaseApps` 配置扫 Nexus helm 索引 / 镜像仓库 tag / git tag，写平台 `release_versions` 表（替代 Kargo Warehouse 轮询） |
| 版本组合的不可变快照 | **ops-hub 发布单** | 建单时把 `components[]` 的版本 + digest 快照进 `release_orders.components`，之后材料不再变（替代 Kargo Freight） |
| 晋级写入（改生效版本） | **ops-hub 执行器** | **一次发布 = 一次 commit**：同时写 `serving.chartVersion.next` 与 `serving.chartVersion.main` → push（两侧 key 同一次提交，commit sha 记入 `release_executions`）；「什么时候生效」交给下面的两次 sync（替代 Kargo Promotion） |
| 部署收敛（Sync） | Argo CD | **业务两侧 Application 关闭自动同步**（去掉 `syncPolicy.automated`，v0.11）；ops-hub 持写 token 调 `POST /api/v1/applications/{name}/sync`：**先 sync 小流量侧，观察通过并人工放行后再 sync 主侧（两次 sync）**；状态判定仍只读 status。根 `gitops` Application 保持 automated（只负责把 values 渲染成子 Application 的 targetRevision） |
| 发布单、审批、豁免 | **ops-hub** | 状态机与审批留痕在平台库 |
| 门禁（L3 建单 / L4 准出） | **ops-hub** | 判据只读平台告警规则状态，不自己比阈值 |
| 页面入口 | **ops-hub** | 业务方只看 ops-hub；Kargo UI 不再是任何流程的必要入口 |

**边界红线**（继承 effi 的架构约束，继续机检）：

1. 平台不调 kube-apiserver；对 Argo CD **只读 status + 仅调 sync**（业务两侧 Application，只在审批闸门之后由执行器触发），**不调 rollback、不删资源、不改 Application 对象**。
2. 平台**不直接改集群对象**；对 gitops 的写入只走 ops-hub 执行器这一条路径（带 commit 留痕、author 为操作人），不调 Kargo。
3. 平台代码里不出现指标阈值常量（p99 / 5xx 等），判据读平台告警规则状态。
4. 权重 90/10 是 git 常量，任何代码路径不改它。
5. 业务 Application 的 `syncPolicy.automated` 必须为空（关闭自动同步，`selfHeal` 随之失效，见 ADR 0007）；根 `gitops` Application 保持 automated。

---

## 2. 发布模型（serving）

两个分区**长期并存**，不是灰度期间才有：

| 侧 | Argo CD Application | 命名空间 | 承接流量 | gitops 生效 key |
|---|---|---|---|---|
| 小流量侧 `next` | `test-serving-next` | `serving-next` | 10% | `serving.chartVersion.next` |
| 主侧 `main` | `test-serving` | `serving` | 90% | `serving.chartVersion.main` |

（两侧的 `targetRevision` 分别取上面两个 values key；`values.yaml` 的写法沿用现有，不改模板结构。）

**一次提交、两次同步（v0.11）**：一次发布只做**一次 commit**（同时写 `next` 与 `main` 两个 key 为目标版本）和**两次 sync**（平台调 Argo CD sync API）：

```
approved → start：一次 commit 写 serving.chartVersion.{next,main} = 0.8.0（push master）
  → sync #1：POST /api/v1/applications/test-serving-next/sync → 收敛（10% 侧跑 0.8.0）
  → 观察 ≥ 30min
  → 人工放行（唯一必须有人判断的一步）
  → sync #2：POST /api/v1/applications/test-serving/sync → 收敛（90% 侧跑 0.8.0）
```

- 业务两侧 Application 的 `syncPolicy.automated` 已去掉（关闭自动同步）：commit 之后**不调 sync 就不会生效**；「谁能调 sync」= 平台的写 token，闸门在平台审批（`release:approve`）。
- 只 sync 小流量侧不需要人工放行：只影响 10%。
- 「放行升主侧」（第二次 sync）必须有人确认：10% 是真实用户。
- 同一个应用的 `next`/`main` 只是**两个 values key**，不存在两套 Stage 对象。
- **git 里是「目标版本」，集群里是「已同步版本」**：start 的 commit 已把 `main` key 也写成 0.8.0，但在放行后的 sync #2 之前，主侧集群仍跑 0.7.0（Argo CD `status.sync.revision = 0.7.0`、`OutOfSync`）。「两侧版本」要分别展示「目标版本（git key）」与「已同步版本（Argo CD `status.sync.revision`）」。
- 回滚 = **一次回滚 commit**（把本单 commit 写过的 key 恢复为写前值）+ sync 已同步过的侧（观察期只 sync 小流量侧；`succeeded` 后两侧都 sync）。不是 `git revert`（整文件 revert 会连带回退别人在同一文件的改动）。

---

## 2A. 多应用模型

**一个平台要接多个「发布应用」。** 应用不是一个代码仓库，也不是一个 Argo CD Application，而是**发布域自己的一等对象**：

> **发布应用（release app）** = 一套「**自己的 gitops 仓库**（repoURL + branch + 生效文件）+ 两侧生效 key 与 Argo CD 应用 + 一组要一起或各自晋级的组件」。

与 v0.3 的差别：**不再映射到 Kargo Project**（Project/Warehouse/Stage 都没了）；一个应用在平台侧是 **`release_apps` 表里一条记录**（含它自己的 `repo`：repoURL / branch / 生效文件）+ 该仓库里一组 values key + 一对 Argo CD Application。serving 是第一个；第二个应用在页面上「新建发布应用」登记即可，不改平台代码、也不改配置文件。

### 2A.1 按组件粒度描述：versionMode 只有两种

**不同应用的仓库与发布方式不同。** 有单仓库多组件用同一个版本（serving），也有多仓库多组件各自出不同版本（zhulong）。统一用「组件 + 版本模式」描述，**不要用 `shape: single|multi` 把两种维度混成一个枚举**。

| 方式 | 例 | 版本源 | 平台结构（gitops 落点） | 发布单粒度 |
|---|---|---|---|---|
| 单仓库单版本 | serving（10 个服务一个 chart） | 1 个 helm chart 源 | 1 组件，key `serving.chartVersion.{side}` | 1 个版本号 |
| **多仓库、锁定一组版本**（`locked`） | zhulong（api 1.5.0 / web 2.3.1 / gw 0.9.0） | 每组件一个版本源（chart / 镜像 tag） | N 组件＝**一次 commit 写 2N 个 key**（两侧一起写）：`zhulong.chartVersion.{next,main}.<component>` | 一张单锁 N 个版本 |
| **多仓库、各自独立节奏**（`independent`） | 平台型产品 | 每组件一个版本源 | **每组件一对独立 key + 一对独立 Argo CD 应用** | 每组件一张单（聚合视图） |

**两种 `versionMode`**：

- `locked`：一组组件的版本被**同一张单的一次提交锁住**。单组件就是长度 1 的退化情况。
- `independent`：每组件独立落点、独立进度，互不阻塞。

> **「锁」的含义变了**：v0.3 靠 Freight / git 清单 commit 锁版；方案 B 里**发布单自己就是锁**——建单时把 `components[]` 的版本组合快照进 `release_orders.components`，执行时一次性把整组版本写进 gitops。**没有「多订阅 Warehouse」「freightCreationCriteria」这类概念**：建单时逐组件选版本，缺一个就不能提交；「同版本号才允许放行」之类的约束如果以后需要，写成建单时的校验规则即可。
> 组件来自**多个镜像仓库**的场景：版本源里每组件登记自己的仓库/仓库凭据即可（见 `releaseApps` 的 `versionSource`），与 helm chart 源是同一接口。

**首批做 `locked`（含单组件退化）与 `independent`**；不要一开始就抽象出「任意 DAG」。

### 2A.2 应用元数据（从哪来，不重复存）

应用是**平台库里的 `release_apps` 表记录**（页面向导建的）；`platform.io/*` 注解只用来补展示字段（owner / weight / component），不再作为应用的唯一来源。Kargo 退场后**不再有 `release-project` / `release-warehouse`**：

| 注解 | 含义 | 例 |
|---|---|---|
| `platform.io/app-id` | 应用标识（发布单元 id） | `serving` |
| `platform.io/owner` | 归属团队（接 `core_team_ns` 的团队名） | `serving-team` |
| `platform.io/component` | **组件 id**（`locked` / `independent` 都要；单组件可缺省为 app-id） | `api` |
| `platform.io/side` | `main` 或 `next` | `next` |
| `platform.io/sideweight` | 声明权重（**只展示，不参与计算**） | `10` |

生效 key 与 Argo CD 应用名的对应关系**由 `release_apps` 记录决定**（2A.3），注解只用来补 `owner` / `weight` / `component` 这些展示性字段。

> **实况（v0.13 核）**：gitops 里 Argo CD Application 上写的是 `platform.io/release-unit`（`85-test-serving.yaml` / `90-serving-next.yaml` 等都是），`platform.io/app-id` 是 workload/监控 label（Prometheus relabel 用）。发布应用 id（`release_apps.id`）与它们**同名同值**（`serving`），不新增 `platform.io/release-app`。

**发现规则（继承 effi 的教训）**：

- 发现**只填空、不覆盖**（配置是权威，注解是默认来源）；启动时发现完必须 `Reproject` 一次，否则老字段还是空的。
- **不会因为集群里多一个 Application 就自动多一个应用** —— 必须先在 ops-hub 页面「新建发布应用」登记（或库里已有记录），注解只用来补字段。
- 按 `app-id` 精确匹配，**不做前缀匹配**（`serving` 不能命中 `serving-test`）。

### 2A.3 应用定义：页面新建，入库（`release_apps`）

**唯一需要人做的入口是页面**（§9 的「管理应用 / 新建发布应用」向导）——不再手改 `releaseApps` 配置。`releaseApps` 只作为**初始种子**（首次启动把配置里的应用 upsert 进表，之后以表为准）。

**三个原则**：

1. **gitops 仓库是应用级配置**：每个应用自己写 `repo = { repoURL, branch, file, auth }`（不是全局单一仓库）。**凭据也随应用走**：`auth = { mode: token|basic|ssh, username }`，凭据本体按 **ADR 0006（v0.9）** 处理——向导里填的一次性明文（Token / 密码 / SSH 私钥）**用主密钥加密后存入平台库 `release_app_credentials`（AES-256-GCM，独立表 + 只写不读）**；主密钥 `RELEASE_SECRET_KEY` 走 out-of-band（helm values → `ops-hub-secret` → env），**平台不接 k8s、不写 Secret**。表里/响应里永不出现明文或密文（只回 `hasCredential`）；编辑时只回填 `mode / username`，改凭据要重新填。也允许 `auth.source=env + envRef` 走 out-of-band 环境变量（给 bootstrap / 既有一个仓库的场景兜底）。第二个应用可挂自己的 gitops 仓 / 分支，仓库凭据各自独立。
2. **先访问仓库，再生效文件，再读组件（v0.8 起的顺序硬约束）**：`生效文件` 不手填——必须先填好 `repoURL` / `branch` / `auth` → 点「连接仓库」（平台用该凭据对 `repoURL@branch` 做只读探测，如 `git ls-remote` / `ls-tree`）→ 连通后列出该分支能读到的 yaml 文件（**v0.10 过滤规则见 §2A.3「连接仓库」第 1 步**）→ **从文件列表里选一个作为生效文件** → 再点「从仓库读取组件」。未连通不列文件、不能选生效文件、不能读取组件、不能保存。改 `repoURL` / `branch` / 凭据后连接状态作废（需重连、已选生效文件清空）；只换生效文件时连接仍在但需重读组件。**没有手填路径的逃生口**：列表不对就重连刷新；执行器写前仍校验 key 存在。
3. **组件从仓库配置读取，不是手写**：选好生效文件后点「从仓库读取组件」，平台读两处权威来源自动带出：
   - `values.yaml` 里该应用的 `chartVersion` 结构（`<app>.chartVersion.{next,main}` 单组件；`<app>.chartVersion.{next,main}.<component>` 多组件）→ 组件列表 + 两侧 key；
   - Argo CD Application 的 `platform.io/*` 注解（`app-id` / `component` / `side`）→ 组件 → 两侧 Argo CD 应用名。
   **识别不出才手工补一条**（如仓库里还没写 key 的新应用）。组件、两侧 key、Argo CD 应用在向导里都可手改，但**只作为确认，不是录入**。

**建应用 4 步向导**（原型已实现，`docs/prd/design/release-preview.html` 的 `view-app-wizard`）：

| 步骤 | 字段 | 说明 |
|---|---|---|
| ① 基本信息与仓库连接 | `id`、`name`、`owner`、**`repo.{repoURL, branch, auth}`** →「连接仓库」→「生效文件」（**从仓库文件列表里选**，不手填）→「从仓库读取组件」 | `id` 全局唯一、小写字母/数字/中划线、**不做前缀匹配**；仓库可在平台已知仓库里下拉选，也可手填；连通后列文件、选文件、读组件，顺序不能跳过（见下「连接仓库 → 选生效文件 → 读组件」） |
| ② 组件与版本源 | `versionMode`、`components[].{id, versionSource}` | 组件来自第 1 步读取的仓库配置（可手改）；`versionSource = {type: helm|image|git, chart, constraint}`；组件数 1 即单组件退化 |
| ③ 两侧落点 | `sides.{next,main}.{key, argoApp}`（`locked`，多组件 key 为 `<component>` 模板 + 按组件展开表）；每组件 `componentSides[].{next,main}.{key, argoApp}`（`independent`） | 由扫描结果填充：key 来自 `values.yaml` 实际路径，Argo CD 应用名来自注解 / 命名规律；可手改；与第 2 步组件按 id 同步（见下映射表） |
| ④ 确认 + 落地检查 | 只读摘要 + 生成的 `releaseApps` YAML（可复制） | 见下 |

**第 2 步「组件」→ 第 3 步「落点映射」怎么对应**（原型 `syncSides()` + `wizStep2()`）：

| versionMode | 第 2 步 `components[]` | 第 3 步 `sides` / `componentSides` | 映射规则 |
|---|---|---|---|
| `locked` 单组件 | 1 个组件（如 serving） | `sides.next/main = { key, argoApp }` 一对 | key 模板 = `<app>.chartVersion.{side}`（无占位符）；组件数从 1 → N 时模板自动加 `.<component>`，从 N → 1 时自动去掉 |
| `locked` 多组件 | N 个组件（如 zhulong 的 api/web/gw/worker） | `sides.next/main.key` 是**带 `<component>` 占位符的模板**（`<app>.chartVersion.{side}.<component>`）；第 3 步下方给「按组件展开」表（每组件一行：next key → app / main key → app，只读预览） | 扫描时由各组件实际 key 归一化出模板：`zhulong.chartVersion.next.api` → `zhulong.chartVersion.next.<component>`；执行器写时用组件 id 替换 `<component>` 展开；手改模板必须保留 `<component>`（缺占位符 → 落点检查 `bad`） |
| `independent` | N 个组件（如 platform 的 a/b） | `componentSides[]` = 每组件一条 `{ component, next:{key,argoApp}, main:{key,argoApp} }`，第 3 步每组件一张小卡 | 按**组件 id** 对应（不是按数组下标）；第 2 步改组件 id / 增删组件时自动重算：已有组件保留已手改的落点（按旧 id 或同位次找回），新组件用扫描缓存 `scanCache.byComp[id]` 或默认模板 `<app>.<component>.chartVersion.{side}` + `<app>-<component>[-next]` 补齐，删除组件则映射一并移除 |

- 未从仓库读取（手填组件、无 `scanCache`）时，落点用默认模板自动生成，仍可手改；
- 两侧 `argoApp`（Argo CD 应用名）在 `locked` 下是**一对应用覆盖整组组件**（多组件共享 `<app>-next` / `<app>`），在 `independent` 下是**每组件各一对**（`<app>-<component>-next` / `<app>-<component>`）；
- 切换 `versionMode` 或改应用 `id` 会触发 `syncSides()` 重新套模板（已手改的值尽量保留，不合模板的改回默认）。

**仓库凭据（`repo.auth`）怎么走**（v0.9 按 **ADR 0006**：加密入库，主密钥走 env）：

| 字段 | 含义 | 向导怎么填 |
|---|---|---|
| `mode` | `ssh`（**默认**，deploy key；本集群到 github 443 不通只有 22 通）/ `token`（HTTPS PAT）/ `basic`（HTTPS 用户名+密码） | 下拉选；默认 `ssh` |
| `username` | HTTPS basic 用户名（token 模式惯例 `x-access-token` / `oauth2`，GitLab deploy token 用它自己的用户名） | 可留默认 |
| `source` | `db`（默认：密文在平台库）/ `env`（out-of-band 引用，给 bootstrap 兜底） | 填了「环境变量引用」就 `env`，否则 `db` |
| `envRef` | 仅 `source=env`：env 变量名（如 `RELEASE_GITOPS_TOKEN`） | 可选，一般留空 |
| `secret`（仅请求草稿） | 明文 Token / 密码 / SSH 私钥，**只在保存请求里传一次** | 密码框一次性输入；保存后丢弃、绝不回显 |

- **存储**：新增独立表 `release_app_credentials(app_id PK, mode, cipher bytea, nonce bytea, key_version int, updated_by, updated_at)`。`cipher` = AES-256-GCM(key=主密钥, nonce=随机 12B, AAD=`app_id`)。**密文不放在 `release_apps` 行里**——`release_apps` 的响应 / seed / 列表页永远只有 `repo.auth = {mode, username, source}`。
- **主密钥**：`RELEASE_SECRET_KEY`（32 字节 base64；`openssl rand -base64 32`），随 `ops-hub-secret` 以 env 注入，**不进数据库、不进页面**；`RELEASE_SECRET_KEY_VERSION`（默认 1）写进每行 `key_version`，换代时旧密文按旧版本解。
- 保存顺序：校验 → 加密写 `release_app_credentials`（有明文时）→ 写 `release_apps`（同事务；任一步失败都不落半条）。**平台不调 kube-apiserver、不写 Secret**（红线 1/2 保持）。
- **改凭据的留空语义（v0.10）**：编辑已有应用时明文框留空 = **不改动** `release_app_credentials` 的现有行；要改就重新填一次明文（覆盖 `cipher` + `key_version`）。另给独立端点 `PUT /api/v1/release-apps/{id}/credential`（单改凭据，写审计但**不记明文**）。**不存在「留空 = 删除凭据」**——删除凭据是独立动作（改 `mode`/清空引用或归档应用），不做成空输入框的隐式后果。
- 只写不读：`GET` 永不返回 token/key（连掩码都不返回，只回 `hasCredential: true`）；解密只发生在「连接仓库」与 git 执行器内部，只在内存里，**不进日志、不进事件 detail、不进 URL**。
- 编辑应用时只回填 `mode / username / source`。
- 读/写共用**同一份**凭据（要读写分离见 §11 10c）。

**「连接仓库 → 选生效文件 → 读组件」三步实际做什么**（执行器复用同一套 git 读能力，只读不写）：

```
1. 连接仓库（POST /api/v1/release-apps/repo-files）：
   用 repo.auth（本次明文，或 release_app_credentials 解密，或 envRef）对 repoURL@branch 做只读探测。
   过滤规则（v0.10，三条件全过的才进候选列表）：
   a. 只列 *.yaml / *.yml（递归子目录，相对仓库根）；
   b. 排除 .git/、templates/、charts/ 目录下的文件；
   c. 逐文件解析，只保留「含 chartVersion 键」的（即真能当生效文件的）；
      文件名路径含 secret / credential 的不列（真实 gitops 仓的 values-secrets.yaml 有真私钥）
   排序按路径、上限 200 个；成功 → 返回 {connected:true, files[], defaultBranch}；
   失败 → 400/502，reason 区分「凭据缺失 / 凭据不可解密（主密钥缺失）/ 凭据无效（401）/ 仓库不存在 / 分支不存在」
2. 选生效文件：从上一步返回的文件列表里选一个（release_apps.repo.file 只接受列表内的值；无手填逃生口）
3. 读组件（POST /api/v1/release-apps/scan）：只读所选文件，按 <id>.chartVersion 前缀找 key
```

**「从仓库读取组件」实际做什么**（执行器复用同一套 git 读能力，只读不写）：

```
1. git fetch origin <branch>（只读凭据）
2. 读 <file>（如 values.yaml），按 <id>.chartVersion 前缀找 keys：
   - 找到 next/main 两个标量 key → 单组件，component = id
   - 找到 <id>.chartVersion.<side>.<name> 的嵌套 key → 多组件，components = 各二级 key 名
3. 用 Argo CD 只读接口列出 platform.io/app-id == <id> 的 Application：
   - 读 platform.io/component、platform.io/side → 组件 ↔ {main,next} 应用名
   - 注解缺失时按惯例 <id> / <id>-next（多组件 <id>-<component> / <id>-<component>-next）给出候选，标「待确认」
4. 返回草稿：versionMode 推断（有嵌套 component 层即可能 locked 多组件；每组件 Argo 应用成对（a / a-next）则独立）；
   components[]、两侧 key、Argo CD 应用名
```

**落地检查（保存前自动核对，读实时状态）**：

| 检查 | 怎么查 | 未过会怎样 |
|---|---|---|
| **仓库凭据已填** | 本次带了明文（保存时加密入库），或 `release_app_credentials` 已有该应用的行，或 `source=env` 且 `envRef` 已在环境里 | 保存被拒 |
| **gitops 仓库可访问** | 点「连接仓库」用该凭据对 `repoURL@branch` 做只读探测（`git ls-remote` / `ls-tree`）；未连接 = bad | 保存被拒（地址错或凭据无效） |
| **生效文件来自仓库文件列表** | 连接成功后从返回的 yaml 列表里选了 `repo.file`；未选 / 值不在列表 = bad | 保存被拒 |
| **仓库文件列表已列出** | 「连接仓库」返回该分支满足过滤规则的 yaml（递归 + 排除 templates/charts + 含 `chartVersion` 键 + 排除 secret 命名，上限 200） | 保存被拒（空列表） |
| 应用 id 唯一 & 格式 | 查 `release_apps` 表 | 保存被拒 |
| 组件与版本源 | 表单校验（来自读取或手补） | 保存被拒 |
| 两侧 Argo CD 应用存在 | 调 Argo CD 只读接口 `GET /api/v1/applications/{name}` | 允许保存，标 `warn`「需先在 Argo CD 建好」——执行器写前会再校验 |
| 两侧 values key 存在 | 第 1 步读到的 key 与实际 YAML 对比 | 允许保存，标 `warn`「先补 gitops」——执行器写前会再校验 |
| 归属团队 | owner 非空 | 允许保存，标 `warn`「仅全局权限可见」 |

> 保存**只写 `release_apps`，不改 gitops、不改 Argo CD**。第一次执行器写该应用时，会把「仓库可读 + 两侧 key 存在 + Argo CD app 存在 + 注解齐全」作为写前校验；缺了则 `failed` 并在事件里给出缺项（不产生半成品 commit）。

**`release_apps` 表结构**（迁移 0068 新增，见 §7）：`id PK`、`name`、`owner`、`version_mode`、**`repo jsonb`**（`{url, branch, file, auth:{mode, username, source, envRef?}}`，**不含凭据本体**；密文在 `release_app_credentials`）、`components jsonb`、`sides jsonb`（`locked` 存一对；`independent` 存 `componentSides[]`）、`checks jsonb`、`enabled bool`、`created_by/created_at/updated_at`。

**`release_apps` 行样例（serving / zhulong / platform 同构，seed）**：

```yaml
# 平台库 release_apps 的一行（serving），由 releaseApps 初始种子首次 upsert 生成
- id: serving
  name: 社区主站
  owner: serving-team
  versionMode: locked
  repo:
    url: "github.com/haobinfei/gitops"
    branch: master
    file: values.yaml
    auth: { mode: ssh, username: '', source: db }   # 凭据密文在 release_app_credentials（独立表，只写不读），表里只有 mode/username/source
  components:
    - { id: serving, versionSource: { type: helm, chart: serving, constraint: ">=0.7.0" } }
  sides:
    next: { key: "serving.chartVersion.next", argoApp: test-serving-next }
    main: { key: "serving.chartVersion.main", argoApp: test-serving }
```

> `releaseApps` 配置的结构与上表同构（只多了 `components[].versionSource`）；表单保存后，表是唯一真相源，配置里同名应用不再覆盖表。

### 2A.4 隔离：三层，一个都不能串

| 层 | 隔离什么 | 机制 |
|---|---|---|
| **gitops 写入** | 应用间的生效 key | 每应用的 key 前缀独立（`serving.*` / `zhulong.*` / `platform.*`）；执行器只改目标 key，**不整文件覆盖**（yaml Node 级别 set，保留注释与顺序） |
| **平台数据** | 发布单 / 事件 / 执行记录 | `release_orders.app_id`，所有按 id 的读写都过 `load` 校验 app_id 属于当前上下文（不一致返回 `ErrNotFound`，**和不存在完全一样**） |
| **权限** | 谁能看/批哪个应用 | `visibleGroups` + `core_team_ns` 按团队过滤；能力仍用 `release:read/approve/rollback`，**应用作用域走团队归属，不新造一套 ACL** |

**关键**：不能「有 `release:read` 就能看全公司所有应用」。照 `assetScope` 的写法：有全局能力 → 看全部；否则只看 `visibleGroups` 里自己团队的应用；**没有归属团队的应用只给全局权限的人看**（否则等于绕开隔离）。

### 2A.5 路由与 URL

**用 `?app=` 查询参数，不用路径前缀**（effi 的教训：十几个端点全在 `/api/` 下，改前缀会动每个注册点、老链接全失效）。

- 前端：`/release/list?app=serving`、`/release/detail/R-1042`（单号全局唯一，详情页自己带 app 上下文）；URL 始终回写 `?app=<id>`（不传时解析为「当前用户第一个可见应用」）
- 后端：所有 `/api/v1/delivery/*` 和 `/api/v1/releases*` 都接受 `?app=`；**不传 / 未知 app 时取当前用户第一个可见应用**（按 `release_apps.id` 排序）；一个可见的都没有 → 空态「你还没有可见的发布应用」（**不退回 `serving`**）。
- 列表页的应用切换器是一个顶部下拉（不是侧栏），因为应用是「视图过滤」，不是「导航层级」。

### 2A.6 每个应用独立装配

参考 effi 的硬教训：**每个应用必须独立装配一套** `readonly.Service` / `release.Service` / `Verdicter`。注入进去的是闭包，捕获了该应用的 **gitops 写入落点（values 文件 + 两侧 key 模板）、Argo CD 应用名、版本源**（都从 `release_apps` 记录装配）。**`release.Service` 上不允许有 `WithApp()` 之类的克隆捷径** —— 克隆会把 A 的配置带给 B，而且界面上看不出异常。

### 2A.7 发布单按 `versionMode` 分叉

| `versionMode` | 单的表示 | 发布动作 | 准出判据 |
|---|---|---|---|
| `locked` | 一张单绑**一组组件版本**（`components[]` 快照 N 个组件的 version） | **一次 commit 写整组两侧 key**（`zhulong.chartVersion.{next,main}.<component>` → 2N 个 key）→ **两次 sync**（先 `next` 侧应用，放行后 `main` 侧应用） | 按整套判；任一组件规则 FAIL 则整套不放行 `main` |
| `independent` | 一张单里 N 个子动作 `(component, version, state)` | 每组件**各自一次 commit（写该组件 next+main 两侧 key）+ 各自两次 sync**，**互不阻塞** | **按组件聚合**：某组件 FAIL 只挡该组件的主侧，其他组件照常放行 |

**`locked` 的执行细节**：

- 单组件（serving）退化为一对一：一次 commit 写 `serving.chartVersion.{next,main}` 两个 key（同一 commit），两次 sync 分两次生效。
- 多组件（zhulong）：一次 commit 把 `zhulong.chartVersion.{next,main}.{api,web,gw,worker}` 整组写为新值（`{component}` 占位符展开；**版本未变的组件不写进 commit** —— 只写有新值的 key，`commit message` 正文列出整组版本摘要），放行时只调 sync，不再 commit。
- **一张 `locked` 单只有一次人工放行**（不是每组件一次）—— 锁住的是一组版本，放行也是整组。4 个组件的 zhulong 也只有 1 条放行按钮，执行器只做 1 次 commit + 2 次 sync。
- 组件来自多个镜像仓库：每个组件在 `versionSource` 里各写自己的源；没有 Warehouse/Freight 的聚合概念，整组就是单子里的 `components[]`。

**`independent` 的执行细节**：

- 每组件一对独立 key + 一对独立 Argo CD 应用（`platform-a` / `platform-a-next` …）；发布单是**聚合视图**，内部 N 个子单各自一个状态机。
- 组件之间的顺序靠**单内组件顺序 / 人工操作顺序**（v0.3 靠 Stage 的 `sources.stages`，Kargo 退场后不再由 Kargo 声明；首批不做自动顺序编排，先基础组件后上层由操作人按序放行）。
- 首批 `independent` 不要求全部组件同时就绪：一个组件放行不等待另一个。

**不做的**：组件级「任意 DAG 编排」、跨组件的依赖图计算。

---

## 3. 端到端流程

```
① CI（serving 仓 tag 流水线）
     └─ 产 chart 0.8.0 → 上传 Nexus helm 仓
② ops-hub 版本发现器（每 5m，或点「立即检查」）
     └─ 扫 Nexus helm 索引 → 发现 0.8.0 → 写 release_versions（component=serving, version=0.8.0, digest）
③ 建发布单（人填或自动生成草稿）
     └─ 逐组件选版本（默认最新，可选历史版本）→ 写进 release_orders.components（含 digest 快照）
     └─ 走 L3 门禁：风险检查单（九条规则）· 连接池预算 · 资源余量
④ 审批
     └─ 管理员/发布工程师 approve → 单进入 approved
⑤ 执行第一段（start：一次 commit 写两侧 key + sync #1）
     └─ 执行器：git fetch → 校验 next 与 main 两个 key 的当前值 == 平台记录的上次生效值
     └─ 改 values.yaml：serving.chartVersion.next = 0.8.0 与 serving.chartVersion.main = 0.8.0（一次 commit 写全）
     └─ commit（author = 操作人，committer = ops-hub）→ push → 记 release_executions（action=next，commit sha、argoApp=test-serving-next）
     └─ 根 gitops Application（保持 automated）把 values 渲染成两侧 Application 的 targetRevision；两侧子 Application 已关闭自动同步，不会自己动
     └─ **sync #1**：POST /api/v1/applications/test-serving-next/sync（写 token）→ 部署 serving-next 到 0.8.0
⑥ 收敛确认（只读）
     └─ GET /api/v1/applications/test-serving-next：sync.status=Synced 且 sync.revision == 0.8.0（chart 源的 revision 是 chart 版本，不是 commit sha）、health=Healthy
     └─ 单进入 observing
⑦ 观察窗（≥30min）
     └─ 平台并排展示两侧：目标版本（git key）与已同步版本（Argo CD sync.revision）—— 观察期主侧：git 已是 0.8.0、集群仍是 0.7.0
     └─ Pod 就绪、告警状态、L4 准出判据：读平台告警规则状态 + 样本量 → PASS / FAIL / INCONCLUSIVE
⑧ 人工放行（唯一闸门）
     └─ 判据 PASS 且审批人确认 → **不再写 git、不新 commit**：**sync #2** POST /api/v1/applications/test-serving/sync（写 token）
     └─ 等 Argo CD test-serving 收敛（Synced + Healthy + revision=0.8.0）→ 单 succeeded
⑨ 完成
     └─ release_executions 两条记录：action=next（commit sha 在这条）与 action=main（同 commit，仅 sync）可回溯
```

任意一步失败：

- **写 git 失败**（push 被拒、权限、网络）→ 执行记录 `failed` + 错误信息，单 `failed`，可重试（重试会重新 fetch 并重放）；**不留半成品**（要么 commit 成功要么不写）。
- **commit 成功但 sync 调用失败 / 收敛超时**（默认 10min）→ 单 `failed`，记录 commit sha 与 Argo CD 当前状态；重试**不再重写 git**，只重新调 sync 或继续等收敛；或走回滚。
- **sync 之前先确认根 App 已渲染**：调 sync 前 GET 目标 Application，`spec.source.targetRevision` 必须已是目标版本（根 `gitops` Application 已把 values 渲染下来）；没到就等（短轮询），超时判 `failed`（否则会 sync 了旧版本）。
- **观察窗判 `FAIL`** → 不放行 `main`，按钮置灰并给出规则名 / 样本量原因；只能回滚（回滚 commit 恢复两侧 key + sync 小流量侧）。
- **观察窗到点判 `INCONCLUSIVE`**（样本量不足）→ 单**停在 `observing`**，不自动转 `failed`；可人工点「重判」（`POST .../judge`）或后台每 5 分钟自动重判，直到 PASS 或 FAIL；期间不放行 `main`、可回滚。
- **Argo CD 不可达** → 单保持原状态（`promoting_*`），页面显示「等待 Argo CD 状态」，不伪造进度。
- **观察到 gitops branch 被外部改了**（HEAD ≠ 上次记录）→ 执行前以最新 HEAD 为基准只改目标 key 重放（yaml Node 级别 set，不整文件覆盖）；若目标 key（next 或 main）已被平台以外的 commit 改过 → 失败并提示「旁路修改」。

---

## 4. 发布单状态机（ops-hub 库）

```
draft ──submit──▶ pending_approval ──approve──▶ approved
                      │                            │
                      └─reject──▶ draft            ├─start next──▶ promoting_next
                                                   │                   │
                                                   │        ┌──────────┴──────────┐
                                                   │        ▼                     ▼
                                                   │     observing           failed ──retry──┐
                                                   │        │                     ▲         │
                                                   │        ├─verdict FAIL────────┘         │
                                                   │        ├─release(main)──▶ promoting_main│
                                                   │        │                     │            │
                                                   │        │              ┌──────┴──────┐     │
                                                   │        │              ▼             ▼     │
                                                   │        │          succeeded      failed ─┘
                                                   │        │
                                                   │        └─rollback──▶ rolling_back ──▶ rolled_back
                                                   │
                                                   └─cancel──▶ cancelled
```

- 非法跃迁拒绝（如 `draft → promoting_next` 直接 409）。
- `succeeded` 后不可再改版本 / 重新放行；可回滚（`succeeded → rolling_back`，先校验本单是该组 key 的最新写入者，否则 409）或新建单。
- **只有 `approved → promoting_next` 与回滚会写 gitops**（v0.11：一次 commit 写两侧 key）；`observing → promoting_main` **不写 git**，只调一次 sync；`succeeded → rolling_back` 允许。状态名沿用 v0.3，语义已改为「平台已提交 commit / 调 sync，等 Argo CD 收敛」。
- **并发锁**：同一业务同一时刻只允许一张单处于 `promoting_next / observing / promoting_main / rolling_back`。

### 与执行器 / Argo CD 的对应

| ops-hub 状态 | 平台 / 外部事实 | 怎么判 |
|---|---|---|
| `promoting_next` | `release_executions` 最新一条 `action=next, status=running` | 执行器 push 成功（记下 commit sha）→ 调 sync(`test-serving-next`) → 只读轮询：`Synced` + `Healthy` + `sync.revision == 目标版本` |
| `observing` | 无（平台概念） | 观察窗计时 + 告警规则状态查询 |
| `promoting_main` | `release_executions` 最新一条 `action=main` | 只调 sync(`test-serving`)（不写 git）→ 同上的收敛判定 |
| `succeeded` | next 与 main 已收敛 + 观察窗 PASS | 执行记录成功 + Argo CD Health |
| `failed` | `release_executions.status=failed` | 记录错误消息（push 被拒 / 收敛超时 / 判据 FAIL） |
| `rolled_back` | `action=rollback` 的回滚 commit 收敛，且两侧 `sync.revision` == 回滚目标版本 | 读 Argo CD 已同步版本 + Healthy |

**不存 gitops 的镜像/健康状态**：Argo CD 应用状态每次实时拉；git key 是**目标版本**、Argo CD `status.sync.revision` 是**已同步版本**，两者在 `observing` 期间可以不同（v0.11）。`components` 里的版本只在**建单时快照一次**（审批要对照「当时锁的是什么」）。

---

## 5. ops-hub 接口清单

### 5.1 平台自有 API（前端调）

> 所有接口都接受 `?app=<app-id>` 指定应用；**不传或未知 app 时取当前用户第一个可见应用**（按 `release_apps.id` 排序；一个可见的都没有则空态，不退回 `serving`）。

| 方法 | 路径 | 能力 | 说明 |
|---|---|---|---|
| GET | `/api/v1/release-apps` | `release:read` | 可见的发布应用列表（按 `visibleGroups` 过滤） |
| GET | `/api/v1/releases?app=` | `release:read` | 发布单列表（默认进行中，可通过 `?state=` 过滤） |
| POST | `/api/v1/releases` | `release:create` | 建单（body：`app`, `components: [{component, version}]`, `comment`；服务端补 digest 快照；**版本只能选版本发现器已发现的**，不在 `release_versions` 的版本 400 拒绝；前端是下拉不是手输） |
| GET | `/api/v1/releases/{id}` | `release:read` | 详情：单 + 事件 + 最近执行记录（commit sha / Argo CD 收敛状态） |
| POST | `/api/v1/releases/{id}/submit` | `release:create` | 提交审批（跑 L3 门禁） |
| POST | `/api/v1/releases/{id}/approve` | `release:approve` | 批准 |
| POST | `/api/v1/releases/{id}/reject` | `release:approve` | 驳回 |
| POST | `/api/v1/releases/{id}/start` | `release:create` | 升 next：**一次 commit 写两侧 key**（next+main）+ **调 sync 小流量侧**；**异步**：commit 与转 promoting_next 同步完成，等根 App 渲染 + sync 收敛在后台（返回 202） |
| POST | `/api/v1/releases/{id}/release` | `release:approve` | 放行升 main（唯一闸门）：**只调 sync 主侧（不写 git、不新 commit）**；异步（转 promoting_main 后返回 202）。闸门：判据 `PASS`；**L4 自动判据未接入前**，verdict 未判且观察窗已到点（`observingUntil` ≤ now）也可由审批人直接放行；`FAIL` / `INCONCLUSIVE` 拒绝（只能重判/回滚） |
| POST | `/api/v1/releases/{id}/rollback` | `release:rollback` | 回滚：一次回滚 commit 恢复本单写过的 key + sync 已同步过的侧；异步（转 rolling_back 后返回 202） |
| POST | `/api/v1/releases/{id}/retry` | `release:create` | 重试失败步骤；异步（转 promoting_next / promoting_main 后返回 202） |
| POST | `/api/v1/releases/{id}/judge` | `release:approve` | **重判 L4**（观察窗到点判 `INCONCLUSIVE` 时用）：重读平台告警规则状态 + 样本量，写 `verdict` + 事件；PASS 才允许放行，FAIL 只可回滚 |
| GET | `/api/v1/releases/{id}/events` | `release:read` | 事件流水（谁、何时、做了什么、commit 是哪条） |
| GET | `/api/v1/delivery/versions?app=` | `release:read` | **可用版本**（发现器结果 + 每组件是否已生效于 next/main，读 gitops） |
| GET | `/api/v1/delivery/argo-apps` | `release:admin` | **Argo CD Application 列表**（向导「绑定 Argo CD 应用」下拉：`name` / `project` / `namespace` / `releaseUnit`（`platform.io/release-unit` 注解）/ `targetRevision`；`?releaseUnit=` 可按发布单元过滤）。不再手填猜名（猜错运行期 sync 403） |
| POST | `/api/v1/delivery/versions/refresh?app=` | `release:create` | 立即重扫版本源（写 `release_versions`） |
| GET | `/api/v1/delivery/sides?app=` | `release:read` | 两侧**目标版本（git key）** + **已同步版本（Argo CD `status.sync.revision`）** + 权重常量标记 |
| GET | `/api/v1/release-apps/{id}` | `release:read` | 单个应用的完整定义（向导编辑用） |
| POST | `/api/v1/release-apps` | `release:admin` | **新建发布应用**：body 同 `release_apps` 记录（含 `repo`、`components`、`sides`，不含 checks）；`repo.auth.secret` 若带明文则**用主密钥加密写入 `release_app_credentials`，同事务再写 `release_apps`**（响应只回 `hasCredential`，永不回明文/密文）；服务端校验 id 唯一/格式 + 仓库可访问 + `repo.file` 在仓库 yaml 文件列表内；返回落地检查结果 |
| PUT | `/api/v1/release-apps/{id}` | `release:admin` | 编辑（`id` 不可改）；改 `versionMode`/key 前校验无进行中单；带明文凭据则重新加密覆盖 `release_app_credentials` 行；不带则不动凭据 |
| PUT | `/api/v1/release-apps/{id}/credential` | `release:admin` | 只改凭据：body `{mode, username, secret}`（明文一次性）；加密写 `release_app_credentials`，记录审计（**不记明文**） |
| DELETE | `/api/v1/release-apps/{id}` | `release:admin` | 归档（软删：`enabled=false`；有未结束单时拒绝） |
| POST | `/api/v1/release-apps/check` | `release:admin` | **落地检查**：body 为应用定义草稿，实时查「仓库可读 + 两侧 key 存在 + Argo CD 应用存在 + 注解」，返回逐项 `ok/warn/bad` |
| POST | `/api/v1/release-apps/repo-files` | `release:admin` | **连接仓库**：body `{repo:{url, branch, auth}}`（`auth` 可带一次性明文或已保存凭据引用）；只读探测 `repoURL@branch` 连通性 + 按过滤规则解析出候选生效文件列表（v0.10：递归 `*.yaml`/`*.yml`、排除 `.git/` `templates/` `charts/`、只留含 `chartVersion` 键、路径含 `secret`/`credential` 不列、上限 200；v0.13：单文件 ≤ 1MB、超大的跳过并记 `skipped`、整体解析超时 15s）；成功返回 `{connected:true, files:[<相对仓库根路径>], skipped:[{path,reason}], defaultBranch}`；失败返回 `reason: 凭据缺失｜凭据不可解密（主密钥缺失）｜凭据无效(401)｜仓库不存在｜分支不存在`。不写库 |
| POST | `/api/v1/release-apps/scan` | `release:admin` | **从仓库读取组件**：body `{repo:{url, branch, file, auth}, id}`，`file` 必须是 `repo-files` 返回过的路径；只读所选生效文件（读 `<file>` 的 `chartVersion` 结构）+ Argo CD 注解，返回组件草稿（components / 两侧 key / Argo CD 应用名 / 推断的 versionMode），不写库。**`id` 必填，只保留顶层 key == app id 的 chartVersion 结构**（文件里只发现别的应用如 serving → 400 说明，不把别的应用的组件返回给新应用） |

> 按 id 的入口（详情 / 各 action）**不走 `?app=`**：单号全局唯一，`load` 时校验 `app_id` 与当前身份可见范围一致，不一致返回 `ErrNotFound`（与不存在同形，不泄露「存在但不归你」）。

新增能力位（`internal/core/authz/caps.go`）：

| 能力 | 含义 | 现有角色建议 |
|---|---|---|
| `release:approve` | 审批发布单、放行升 main | 发布工程师 / sre / admin |
| `release:rollback` | 回滚（恢复本单写过的两侧 key + sync 已同步侧） | 发布工程师 / sre / admin |
| `release:admin` | 新建/编辑/归档发布应用（登记发布域对象） | admin / 平台管理员 |

> 注意：`web/src/data/mock.js` 里已经出现过 `release:approve`（前端先行），后端 `caps.go` 里还没有，需要补。

### 5.2 ops-hub 执行器（内嵌，无外部任务系统）

没有 Kargo 了，执行器就在 ops-hub 进程内（`internal/core` 下一个 `release` 子包），三个部件：

| 部件 | 读/写 | 做什么 | 复用 |
|---|---|---|---|
| **版本发现器** | 读外部 | 按 `releaseApps.components[].versionSource` 拉版本列表：helm → Nexus helm 索引（`index.yaml` 或 REST 搜索）；image → registry tag API + digest；git → `git ls-remote --tags`。按 semver 约束过滤后 upsert `release_versions`；凭据：Nexus helm **匿名读**，镜像仓 / 私有 git tag 需要时走平台 env（`RELEASE_REGISTRY_USERNAME`/`PASSWORD` 或 `RELEASE_REGISTRY_TOKEN` / `RELEASE_GITHUB_TOKEN`），不进 `release_app_credentials` | 新代码（`net/http` + 现有 semver 或简单解析） |
| **gitops 写入器** | 读+写 git | 按应用 `repo.{url,branch,file}` 克隆 → 改生效 key → commit → push；读 branch 当前 values 做「两侧版本对照」「读组件」「写前校验」 | `internal/iac/exec/git.go`（已有 `checkout` + `runGit`：token 走 `-c http.extraHeader=Authorization: Basic …`，**不入 URL 不入日志**）；需补 `commit` / `push` 与 yaml Node 级 set（`gopkg.in/yaml.v3` 已是依赖） |
| **Argo CD 客户端** | 读 status + **调 sync** | 收敛判定：`GET {ARGOCD_URL}/api/v1/applications/{name}` 取 `status.sync.status` / `status.sync.revision` / `status.health.status`；写动作只有 **`POST /api/v1/applications/{name}/sync`**（业务两侧、只在审批闸门之后），用单独的写 token（`ARGOCD_SYNC_TOKEN`）；**不调 rollback、不删资源、不改 Application 对象** | 新代码（`net/http` + Bearer token） |

**一次发布 = 一次 commit + 两次 sync（v0.11）**：

```
开始（start，approved → promoting_next）：
1. fetch origin <branch> → 记下 base HEAD sha
2. 校验：next 与 main 两个 key 的当前值 == 平台记录的上次生效值（任一不等 → 判「旁路修改」失败）
3. yaml.v3 Node 级 set 两个 key（保留注释与顺序，不整文件重写）：<app>.chartVersion.next = V，<app>.chartVersion.main = V
   （locked 多组件 = 2N 个 key；independent = 该组件 2 个 key）
4. commit：author = 登录用户邮箱（提交人），committer = ops-hub（执行账号）
   message = "release(<app>): next+main <version 摘要> (<order-id>)"  例：release(serving): next+main 0.8.0 (R-1042)
5. push 到目标分支；非 fast-forward 拒绝 → 重新 fetch 并从第 2 步重放，最多 3 次
6. 写 release_executions（order_id, action=next, commit_sha, commit_before, argo_app=test-serving-next, status=running）
7. 等根 gitops Application 把 values 渲染到子 Application：轮询 GET 两侧，spec.source.targetRevision == 目标版本
8. 调 POST /api/v1/applications/test-serving-next/sync（ARGOCD_SYNC_TOKEN） → 轮询 GET 判收敛：
   status.sync.status=Synced + status.health.status=Healthy + status.sync.revision == 目标版本（间隔 10s，超时 RELEASE_CONVERGE_TIMEOUT 默认 10m）

放行（release，observing → promoting_main）：
1. 不写 git、不新 commit（main key 已在 start 的 commit 写好）
2. 调 POST /api/v1/applications/test-serving/sync → 同上判收敛
3. 写 release_executions（action=main，commit_sha 同本单 commit，argo_app=test-serving）

回滚（rollback）：
1. 校验两个 key 的当前值 == 本单 commit 写入值（否则 409「版本已前进，请回滚最新单」）
2. 一次回滚 commit 把本单写过的 key 恢复为 commit_before 里的旧值 → push
3. 只 sync 已同步过的侧（observing 期仅 test-serving-next；succeeded 后两侧）→ 等收敛
```

**执行动作异步（v0.14）**：`start` / `release` / `rollback` / `retry` 的 HTTP 响应只等「短动作」——写 git、状态迁移（→ promoting_next / promoting_main / rolling_back）、写 running 执行记录；`sync` 与等收敛（最长 `RELEASE_CONVERGE_TIMEOUT` 10m 两次）在后台 goroutine 跑（上下文 `context.WithoutCancel` 派生 + 超时，不随请求断连取消），返回 **202**。为什么必须异步：同步阻塞时网关先读超时 504（nginx ~60s），请求 ctx 被取消 → 失败收尾写库失败 → 单永久卡在 `promoting_next`（issue #5 端到端演练暴露，2026-12-30）。前端详情页在执行态（promoting_next / promoting_main / rolling_back）每 3s 轮询直到离开。**兜底**：每分钟扫「上述三态且 `updated_at` 超 `2×convergeTimeout + 2min` 没动过」的单 → 收尾 running 执行记录并转 `failed`（可 retry / rollback），防止进程重启等原因留下僵死单占住应用并发锁。

**sync 调用（v0.11）**：`POST {ARGOCD_URL}/api/v1/applications/{name}/sync`，body 带 `prune: true`（原 `automated.prune: true` 的等价行为，因关闭 automated 后平台需显式带）；用 `ARGOCD_SYNC_TOKEN`（`get` + `sync` 权限的本地账号 token），不调 rollback / 不删资源。两次 sync 分两个闸门：start 后 sync 小流量侧，放行后 sync 主侧。

**多仓库 + 多凭据写入**：执行器的 git 写入器按应用的 `release_apps.repo` 逐次取 `{url, branch, file, auth}`，凭据解析顺序：`source=env` 的 `envRef` → `RELEASE_GITOPS_TOKEN` 兜底 → **`release_app_credentials` 解密**（AES-256-GCM，AAD=app_id）。HTTPS 走 `-c http.extraHeader=Authorization: Basic …`；SSH 走临时 key 文件 + `GIT_SSH_COMMAND`（临时文件 0600、用完即删；**执行器要补 SSH 支持**，现有 `internal/iac/exec/git.go` 只有 HTTPS token —— **v0.10 定为 M3 前置**，否则 github 的 gitops 仓（22 端口）根本写不动）。一次 clone/commit/push 只针对该应用自己的仓库与分支，不再假定单一仓库、单一 token。

**SSH 传输（v0.10 新增，默认方式）**：`mode=ssh` 时执行器把解密出的私钥写到 `0700` 临时目录下的 `0600` 文件，`GIT_SSH_COMMAND="ssh -i <key> -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=<tmp>/known_hosts"`；命令结束即删 key 与 known_hosts；不走 `~/.ssh`、不写全局 git config。`strictHostKeyChecking=accept-new` 首次记录主机指纹。HTTPS（`token`/`basic`）保留给 `gitlab.ss-vip.cn` 等内网 https 仓。

**安全约束**：

- git 凭据只给 ops-hub 一个身份，权限限定 gitops 仓单个分支的写入；人不需要也不能直接改生效文件（见 §6）。
- token/私钥从 Secret 注入（`RELEASE_GITOPS_TOKEN` 等），**不进 URL、不进日志、不进事件 detail**。
- 每次 commit 带 order-id 与操作人，git log 即审计流水；平台事件流里同时记 `commit_sha`。
- **sync 只由平台调**：业务两侧 Application 的 `syncPolicy.automated` 关闭、Argo CD 上人只有只读（人工 sync 权限收回，见 §11 16）；否则在 Argo CD UI 点一下 Sync 就能绕过平台放行闸门。
- **主密钥缺失/解密失败（v0.10 降级）**：`RELEASE_SECRET_KEY` 为空时只禁用「填明文 → 加密入库」这条路径（向导提示只能填 env 引用），应用启动不报错退出；已有密文但解不开时，`repo-files` / `scan` / 执行器均返回 503「凭据不可解密，请重填」，**不伪造成功**。

**新增配置项**（`internal/core/server.go` 的 `Config`）：

| 配置 | 说明 | 默认/例 |
|---|---|---|
| `RELEASE_SECRET_KEY` | **主密钥**（32 字节 base64）：应用仓库凭据的 AES-256-GCM 密钥；env 注入，**不进库**；为空时不阻止启动，只禁用「明文加密入库」路径（只能 env 引用）；已有密文则报 503「凭据不可解密」 | 生产必填（`openssl rand -base64 32`） |
| `RELEASE_SECRET_KEY_VERSION` | 主密钥版本号（写进 `release_app_credentials.key_version`，供轮换） | `1` |
| `RELEASE_GITOPS_TOKEN` | **可选兜底**：应用未配 `repo.auth` 时用的平台级 git 凭据（保留给「只有一个仓库」的简单场景）；配了应用级凭据就以应用级为准 | Secret 注入，可空 |
| `RELEASE_GITOPS_SSH_KEY` | **可选兜底（v0.14）**：平台固定 SSH 私钥（gitops 仓写 deploy key）；向导不填凭据时用它（`auth.source=platform`）；与 `RELEASE_GITOPS_TOKEN` 二选一按 `auth.mode` 取 | Secret 注入（gitops 复用 `kargoServingCd.gitSshPrivateKey`） |
| `RELEASE_GITOPS_REPOS` | **可选**：可作为向导下拉候选 / 权限白名单的仓库列表（每个 `{url, defaultBranch}`）；**不是应用的仓库来源**——应用仓库在 `release_apps.repo` 里 | 例 `[{url: github.com/haobinfei/gitops, defaultBranch: master}, {url: github.com/haobinfei/gitops-billing, defaultBranch: main}]` |
| `RELEASE_GITOPS_ALLOWED_HOSTS` | 允许向导填的 gitops 域名白名单（防 SSRF / 写错地址） | `github.com,gitlab.ss-vip.cn` |
| `RELEASE_GITOPS_USER` | HTTPS basic 用户名（现有 `runGit` 约定） | `oauth2` / `x-access-token` |
| `RELEASE_GITOPS_COMMITTER` | committer 身份 | `ops-hub <release-bot@ss-vip.cn>` |
| `RELEASE_REGISTRY_TOKEN` | （可选）版本发现器读镜像 tag 的静态 Bearer token；走 env，不进库 | 可空 |
| `RELEASE_REGISTRY_USERNAME` / `RELEASE_REGISTRY_PASSWORD` | （可选）镜像版本源的 registry 账号密码：Basic 试 → 401 带 `WWW-Authenticate: Bearer` 挑战时去 token 服务换 `access_token` 再重试（ACR `registry.cn-hangzhou.aliyuncs.com` 用这组）；走 env，不进库 | 可空（gitops 复用 `imagePullSecret` 的 ACR 账号） |
| `RELEASE_GITHUB_TOKEN` | （可选）版本源为 git 仓（私有 github）时 `git ls-remote` 的凭据 | 可空 |
| `ARGOCD_URL` | Argo CD API 地址（集群内 `http://argocd-server.argocd`，server 带 `--insecure` 已核） | — |
| `ARGOCD_TOKEN` | 只读 API token（状态轮询 / 页面） | Secret 注入 |
| `ARGOCD_SYNC_TOKEN` | **写 token**：Argo CD 本地账号 `ops-hub-release`（RBAC `applications, get` + `applications, sync`，仅业务两侧）；只用于调 sync，`argocd account generate-token` 生成 | Secret 注入（v0.11） |
| `RELEASE_SCAN_INTERVAL` | 版本发现器周期 | `5m` |
| `RELEASE_CONVERGE_TIMEOUT` | Argo CD 收敛超时 | `10m` |
| `RELEASE_OBSERVE_WINDOW` | 观察窗时长（常量，不许建单时改） | `30m` |

---

## 6. 权限与审批

- **审批闸门在平台**：生效文件在 gitops 仓，写凭据只在 ops-hub 执行器手里；**sync 也只能由平台调**（业务 Application 关闭 auto-sync、Argo CD 人工 sync 权限收回）。人没有直推凭据（就算有，流程上也要求走平台，平台会检出旁路修改）。所以「谁能放行」只能是 ops-hub 的 `release:approve`。
- **审批留痕**：`release_orders` 记当前审批人；`release_events` 记每个跃迁（`actor`, `action`, `at`, `comment`, `commit_sha`）。
- **与 git 实际内容对账（旁路修改检测）**：
  - 每次执行前校验 next 与 main 两个 key 的当前值 == 平台记录的上次生效值；不等 → 拒绝执行并标「旁路修改」。
  - 打开发布单详情 / 版本对照页时，实时读 gitops key 并对比 `release_executions` 里最近一次平台 commit：若 `git log -1 -- <file>` 的 commit 不是平台写的（不在 `release_executions`），或 Argo CD 已同步版本 ≠ 平台记录（有人在 Argo CD 手点了 sync）→ 页面出现**越权提示**，并在事件里标一条只读告警。

---

## 7. 数据表（迁移 0068）

```sql
CREATE TABLE release_orders (
  id              text PRIMARY KEY,           -- 短 id（展示用）
  app_id          text NOT NULL,              -- 发布应用 id（serving / zhulong …）
  version_mode    text NOT NULL,              -- locked | independent
  components      jsonb NOT NULL DEFAULT '[]',-- [{component, version, digest, state, commit}]；单组件＝长度 1
  version_label   text NOT NULL,              -- 冗余展示：0.8.0（locked 多组件＝展示串/主组件）
  state           text NOT NULL,              -- draft / pending_approval / ...
  current_leg     text,                       -- next | main
  commit_sha      text,                       -- 本单唯一 commit（v0.11：一次写 next+main 两侧 key）
  rollback_commit text,                       -- 回滚 commit（恢复本单写过的 key）
  observing_until timestamptz,                -- 观察窗截止时刻
  verdict         text,                       -- PASS / FAIL / INCONCLUSIVE
  created_by      text NOT NULL,
  approved_by     text,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  UNIQUE (app_id, id)                          -- 按应用隔离读写
);

-- 并发锁：同一应用同一时刻只允许一张在跑（部分唯一索引）
CREATE UNIQUE INDEX release_orders_one_running
  ON release_orders (app_id)
  WHERE state IN ('promoting_next', 'observing', 'promoting_main', 'rolling_back');

-- 一次晋级 = 一条执行记录（对应 v0.3 的 Promotion）
CREATE TABLE release_executions (
  id            bigserial PRIMARY KEY,
  order_id      text NOT NULL REFERENCES release_orders(id),
  component     text,                         -- 组件 id（locked 整组单为空；independent 必填）
  action        text NOT NULL,                -- next（commit + sync 小流量侧）| main（仅 sync 主侧，无新 commit）| rollback
  commit_before text,                         -- 写前 branch HEAD
  commit_sha    text,                         -- 本次回滚/写入的 commit（失败可能为空）
  argo_app      text NOT NULL,                -- test-serving-next / test-serving
  argo_revision text,                         -- Argo CD status.sync.revision（收敛后记）
  argo_health   text,                         -- Healthy / Progressing / Degraded ...
  status        text NOT NULL,                -- running | succeeded | failed
  message       text,                         -- 失败原因（push 被拒 / 收敛超时 …）
  started_at    timestamptz NOT NULL DEFAULT now(),
  finished_at   timestamptz
);

CREATE TABLE release_events (
  id          bigserial PRIMARY KEY,
  order_id    text NOT NULL REFERENCES release_orders(id),
  component   text,                           -- 组件 id（单组件为空；independent 必填）
  action      text NOT NULL,                  -- create / submit / approve / start / release / rollback / retry ...
  actor       text NOT NULL,                  -- ops-hub 登录邮箱
  comment     text,
  commit_sha  text,                           -- 该事件关联的 git commit（v0.3 这里是 promotion 名）
  detail      jsonb,
  at          timestamptz NOT NULL DEFAULT now()
);

-- 发布应用定义（v0.5 入库；v0.6 每个应用自带 repo: {url, branch, file}）
CREATE TABLE release_apps (
  id            text PRIMARY KEY,            -- 应用 id（全局唯一，小写字母/数字/中划线）
  name          text NOT NULL,
  owner         text,                        -- 归属团队（接 core_team_ns；空 = 仅全局权限可见）
  version_mode  text NOT NULL,               -- locked | independent
  repo          jsonb NOT NULL,              -- {url, branch, file, auth:{mode,username,secretRef}}：应用级仓库+凭据引用（不含明文）
  components    jsonb NOT NULL,              -- [{id, versionSource:{type,chart,constraint}}]，来自读仓库/或手补

  sides         jsonb NOT NULL,              -- locked：{next:{key,argoApp}, main:{...}}；independent：componentSides[]
  checks        jsonb NOT NULL DEFAULT '{}', -- 最近一次落地检查 {id, comps, argo, keys, owner: ok|warn|bad}
  enabled       boolean NOT NULL DEFAULT true,
  created_by    text NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  updated_at    timestamptz NOT NULL DEFAULT now()
);

-- 仓库凭据本体：加密后在平台库（ADR 0006），独立表、只写不读；release_apps.repo.auth 只存 mode/username/source。
-- 主密钥 RELEASE_SECRET_KEY 走 env（ops-hub-secret），不进库；密文不放 release_apps 行。
CREATE TABLE release_app_credentials (
  app_id      text PRIMARY KEY REFERENCES release_apps(id) ON DELETE CASCADE,
  mode        text NOT NULL,                  -- token | basic | ssh
  cipher      bytea NOT NULL,                 -- AES-256-GCM 密文（AAD = app_id）
  nonce       bytea NOT NULL,                 -- 12 字节随机
  key_version integer NOT NULL DEFAULT 1,
  updated_by  text NOT NULL,
  updated_at  timestamptz NOT NULL DEFAULT now()
);

-- 版本发现器结果（替代 v0.3 实时拉 Kargo Freight）
CREATE TABLE release_versions (
  app_id        text NOT NULL,
  component     text NOT NULL,
  version       text NOT NULL,
  digest        text,
  source        text,                         -- helm | image | git
  source_ref    text,                         -- chart 名 / 镜像 repo:tag / git tag
  discovered_at timestamptz NOT NULL,         -- 源上的发布时间（能拿到就填）
  first_seen_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (app_id, component, version)
);
```

**不存 gitops 的镜像/健康状态**：Argo CD 应用状态每次实时拉。`components` 里的版本只在**建单时快照一次**（审批要对照「当时锁的是什么」）；`commit_sha` 冗余本单唯一 commit 便于列表展示，完整历史在 `release_executions`（v0.11：`action=main` 行 `commit_sha` 照抄本单 commit，不产生新 commit）。

**`independent` 的表示**：仍是一张单（聚合视图），`components[]` 每个元素带自己的 `commit` / `state`；组件自身状态记在 `components[].state`，事件与执行记录写 `component`。**不为每个组件建独立单号**（否则审批列表会被一个产品的一次发布刷屏）。

---

## 8. 门禁

| 层 | 做什么 | 执行位置 | 本版落地 |
|---|---|---|---|
| L3 发布门禁 | 九条风险规则 + 连接池预算 + 资源余量 | `submit` 时跑 | 从 effi `risk/` 移植算法（结构按 `release_orders.components` 重定义） |
| L4 准出判据 | 平台告警规则状态 + 样本量 → `PASS/FAIL/INCONCLUSIVE` | 观察窗结束 / 放行前 | 只读规则状态；无阈值常量 |

`FAIL` 时「放行升 main」置灰；`INCONCLUSIVE` 不算通过（样本量不足）：**单停在 `observing`（不转 `failed`）**，页面给「重判」（`POST /api/v1/releases/{id}/judge`），后台每 5 分钟自动重判，直到 PASS / FAIL；期间可回滚。**L4 自动判据接入前**：观察窗到点（`observingUntil` ≤ now）且 verdict 未判时，审批人可直接点「放行」（verdict 留空，人工确认即闸门）；`FAIL` / `INCONCLUSIVE` 仍置灰。

---

## 9. 页面（对应原型）

发布域（`release`，沿用现有域 key，名称改「发布」）下四个子页：

1. **发布单**（列表 + 详情页）
   - 顶部**应用切换器**（下拉，只列当前用户可见的应用），切换后列表/版本/版本对照全部跟着过滤。
   - 进行中单：版本、两侧状态、当前卡在哪一步、等待时长。
   - 待我审批：突出「放行升 main」。
2. **发布详情**：发布进度（建单 → 升小流量侧 → 观察窗 → 放行升主侧）、每步的 **commit 与 Argo CD 收敛状态**、审批与事件流、判据结论、操作按钮（开始 / 放行 / 回滚 / 重试）。
3. **版本（可用版本）**：版本发现器扫出来的版本清单（每组件各版本的版本号、digest、来源、是否已生效于 next/main、发现时间）、「立即检查新版本」。点「建单」带版本进新建单。
4. **版本对照**：主侧 / 小流量侧**目标版本（git key）**与**已同步版本（Argo CD `status.sync.revision`）**、Argo CD 同步状态、是否同版本、权重 90/10 常量标记。
5. **管理应用**（列表）+ **新建/编辑发布应用**（4 步向导）：入口在发布页应用切换器旁的 `＋ 新建应用` / `管理应用`；列表列 应用、版本模式、组件与生效文件、两侧 Argo CD 应用、落地检查状态、创建人；向导见 §2A.3。

**多应用下的页面变化（v0.2）**：

- 页面顶部的应用切换器是**视图过滤**，不是导航层级；`?app=` 写进 URL，刷新/分享保留上下文。
- 「我的审批」永远按当前用户身份过滤，**不随应用切换**（否则会漏掉其他应用待我审批的单）。
- 卡片与表格里出现应用名（`serving` / `zhulong`）时用 `tag` 样式，**不用 pill**（pill 留给状态）。

**多组件下的页面变化（v0.3）**：

- **版本表**要能展开看「一组版本里 N 个组件的版本」——`locked` 应用按组件列出 `api 1.5.0 / web 2.3.1 / gw 0.9.0`；`independent` 应用的版本按组件分行（每组件自己的版本源）。
- **版本对照**按组件分行（`independent`）或按整套显示（`locked`）；`locked` 多组件顶部标「整组锁版」。
- **发布详情**的发布进度：`locked` 仍是单条链（next → 观察窗 → main，内部 N 个组件一起改、一次 commit）；`independent` 是**每组件一条链**，各自独立状态。
- 详情页始终显示 `versionMode` 徽标，避免「为什么这张单要审批 4 次」这类疑问。
- **版本卡不做版本号展示位**：服务/组件一多，把版本串塞进 KPI 卡（如 `api 1.5.0 / web 2.3.1 / gw 0.9.0 / worker 0.9.0`）会溢出/截断。KPI 只给**聚合摘要 + 差异分档**：单组件显示版本号；多组件显示「N 套版本」，右上角徽标「主侧=小流量侧 / k/N 待升 / N 个领先」，hover 或点击看组件明细并高亮版本对照。完整逐组件版本只在「版本对照」出现，且用标签列而非长字符串。

**方案 B 下的文案变化（v0.4）**：

- 不再出现 Freight / Warehouse / Stage / Promotion / Project 这些 Kargo 名词；「制品（Freight）」页签改「版本」，「已到 Stage」改「已生效于 next / main」。
- 详情页「升小流量侧 / 放行升主侧」节点副标题写 **commit sha**（`commit 3f9a1c2 → Argo CD Synced/Healthy`），不再写 Promotion 名。
- 「查看 Kargo Promotion」按钮改「查看执行记录」（展开 `release_executions`：时间、执行人、action、commit、Argo CD 状态）。
- 应用切换器副标题写 `serving · locked · gitops values.yaml`（生效文件），不再写 `Kargo serving-cd`。

**v0.5 页面变化（新建应用）**：

- 应用切换器右侧加 `＋ 新建应用`、`管理应用` 两个按钮（不再需要「改配置加应用」）。
- 「管理应用」页：已登记应用列表 + 落地检查状态（已就绪 / 待补落地项）；新建与编辑都进同一个 4 步向导。
- 向导右侧固定「落地检查」+「releaseApps 配置」两块：检查实时随输入变化（id 唯一 / 组件版本源 / Argo CD 应用 / values key / owner）；配置块可复制（只读生成，不是编辑入口）。
- 新应用保存后立刻出现在应用切换器里（空列表：0 单、0 版本），直到有一次「立即检查」发现版本才能建单。

**v0.6 页面变化（应用级仓库 + 读组件）**：

- 向导第 1 步改为「基本信息与 gitops 仓库」：`repoURL`（下拉候选或手填）、`branch`、`生效文件`，外加「从仓库读取组件」按钮；
- 第 2 步不再让人手填组件：显示「从仓库读取」的结果（组件 / 版本源），未读取时给 × 提示 + 回第 1 步 / 手补按钮；
- 落地检查多一项「gitops 仓库可读」；读成功后两侧 Argo CD 应用 / values key 标 ok，未读时只 warn；
- 管理应用列表的组件列显示 `<repoURL>@<branch> · <file>`。

**v0.7 页面变化（仓库凭据）**：

- 向导第 1 步 gitops 仓库块新增「仓库凭据」：认证方式下拉（HTTPS Token / HTTPS 用户名+密码 / SSH 私钥）、Secret 引用名、用户名、（非 SSH）一次性明文密码框（`type=password`，保存后不回显）；
- 落地检查新增「仓库凭据」项（未填明文且无 Secret 引用 → bad，阻断「从仓库读取组件」与保存）；
- 管理应用列表组件列加「凭据: token · secret gitops-readwrite」摘要（只显示 mode + secretRef）；
- 生成的 `releaseApps` YAML 的 `gitops` 行加 `auth: { mode, secretRef }`（**绝不出现明文 token**）。

**v0.8 页面变化（先连接仓库，再生效文件）**：

- 向导第 1 步重排：基本信息（id / name / owner）→ gitops 仓库（repoURL / branch / 凭据）→「连接仓库」按钮 + 连通状态文案 → **连通后才出现「生效文件」下拉**（选项来自仓库文件列表，未连通时该区域只有提示，不存在可手填的输入框）→「从仓库读取组件」按钮（未连通或未选文件时 disabled）；
- 改 `repoURL` / `branch` / 凭据 → 连接状态作废、生效文件清空、组件读取状态作废，提示「需重新连接仓库」；只换生效文件 → 连接保留，提示「需重新读取组件」；
- 落地检查拆项：「gitops 仓库」（url/branch 已填）、「仓库可访问」（连通了没）、「生效文件」（来自仓库文件列表 / 已选）、「仓库凭据」、「应用 id」、「组件」、「Argo CD 应用」、「values.yaml 里的两侧 key」、「归属团队」共 9 项；
- 保存前拦：未连通、或生效文件不在文件列表里 → 保存被拒；
- mock 仓库的 `files` 增为 `['values.yaml', 'values-secrets.yaml']`，`scan` 按 `生效文件 → 应用 id` 分桶，用来演示「同一仓库多个 yaml，选哪个就只读哪个」。

**v0.10 页面变化（SSH 默认 / 文件过滤 / 凭据留空语义）**：

- 向导凭据块 `认证方式` 默认选 **SSH 私钥（deploy key）**（github 的 gitops 仓 443 不通只有 22）；
- 「连接仓库」的候选文件列表按 v0.10 过滤：递归 yaml/yml、排除 `.git/` `templates/` `charts/`、只留含 `chartVersion` 键的文件、路径含 secret/credential 不列（`values-secrets.yaml` 不再出现）、上限 200；
- 编辑应用时明文框留空 = 不改凭据；填了才覆盖；无「留空即删除」；
- 主密钥缺失时保存/连接给「凭据不可解密，请重填」提示，不假装成功。

**v0.11 页面变化（关闭自动同步 / 一次 commit 两次 sync）**：

- 发布详情节点 2（升小流量侧）副标题：`一次 commit 3f9a1c2（next+main 两侧 key）→ sync test-serving-next`；节点 4（放行升主侧）副标题：`人工放行 → 调 sync test-serving（不新 commit）`；
- 「版本对照」与两侧版本分「目标（git key）」/「已同步（Argo CD sync.revision）」两列；观察期主侧显示「目标 0.8.0 / 已同步 0.7.0（待放行 sync）」；
- 观察窗提示「主侧目标版本已写进 git，但未 sync，不生效」；
- 回滚文案按状态：观察期「回滚小流量侧（sync next 回上一版）」，已成功「回滚本次发布（两侧都退）」；
- 事件流「升小流量侧」写「改 key（两侧）→ commit … → sync next」；「放行升主侧」写「调 sync main（不再写 git）」。

**v0.9 页面变化（凭据加密入库）**：

- 向导第 1 步凭据块：`Secret 引用` 改为**「环境变量引用（可选）」**；说明文案改为「明文只在保存时用一次；保存后加密进平台库（密钥在 ops-hub-secret，不进库）、不回显」；
- 编辑应用时凭据区显示「已保存（加密 · 仅服务端可读）」；改凭据 = 重新填明文（或清空保持原值）；
- 落地检查「仓库凭据」项：有密文行 / 有 env 引用 / 本次带明文 → ok；否则 bad。

原型：`docs/prd/design/release-preview.html`（单文件无依赖，支持亮/暗切换；点击页签与「放行升 main」「回滚」有状态变化演示）。

---

## 10. 里程碑

| 阶段 | 内容 | 验收 |
|---|---|---|
| M1 只读 | 版本发现器 + 读 gitops values.yaml 生效值 + Argo CD 只读 client；`/release-apps` + `/delivery/versions` + `/delivery/sides`；发布域「版本」「版本对照」两页；**应用切换器** | 页面显示的版本与 `git show master:values.yaml` / `kubectl get applications` 一致；切换应用后数据跟着变 |
| M2 发布单 + 审批 | `release_orders/events` 表（含 `app_id`）+ 状态机 + `submit/approve`；L3 门禁移植；**按应用隔离 + 团队可见性** | 能建单、审批不写 git；A 应用的单在 B 应用上下文里看不到 |
| M3 执行 | **前置**：gitops 仓把业务两侧 Application（`85-test-serving` / `90-serving-next` 及后续接入应用的每一对）的 `syncPolicy.automated` 去掉、根 `gitops` 保持 automated；Argo CD 建本地账号 `ops-hub-release` + 写 token（RBAC 仅 `get`+`sync`）；执行器 git 写入（**一次 commit 写两侧 key**，yaml Node set）；调 sync API 两次（next / main）+ 收敛轮询；观察窗 + 告警规则判据；回滚（回滚 commit + sync 已同步侧） | 一次真实 0.8.0 发布全流程在平台完成，`git log` 里有**一条** `release(serving): next+main 0.8.0 (R-1042)`；`test-serving-next` 与 `test-serving` 各被平台 sync 一次；不调 sync 时集群不会自己变 |
| M4 收尾 | `release:approve/rollback` 角色配置；旁路修改对账；gitops 写凭据只留 ops-hub；Kargo 停用收尾（M3 已 `kargoServingCd.enabled: false`；本轮删 101 模板；100-kargo 保留或卸载）；effi deployment 下线 | 发布动作只留 ops-hub 一条路径；gitops 里无 Kargo Stage 参与发布 |
| M5 多应用接入 + 建应用向导 | `release_apps` 表（含 `repo` jsonb）+ `/api/v1/release-apps` CRUD + `/api/v1/release-apps/scan`（读仓库带出组件）+ `/check`；4 步新建/编辑向导；执行器按应用级仓库写入；接入第 2 个应用（`versionMode: locked` 多组件） | 页面上连接仓库 → 从仓库文件列表选生效文件 → 读组件 → 保存 → 建单 → 发布全程不手改配置；两个应用（可不同 gitops 仓）互不串台 |
| M6 组件独立晋级 | `versionMode: independent` 支持；每组件独立 key + Argo CD 应用对；按组件聚合判据 | 某组件 FAIL 只挡该组件主侧 |

---

## 11. 未决项

1. **gitops 写凭据形态**：**已定（v0.10）**：默认 `ssh`（deploy key），执行器补 `GIT_SSH_COMMAND` + 临时 key 文件（0600，用完即删），**列为 M3 前置**；`token`/`basic`（HTTPS）保留给内网 https 仓库（`gitlab.ss-vip.cn`）。
2. **master 分支保护**：**已核（2026-12-29）**：`gh api repos/haobinfei/gitops/branches/master/protection` 返回 403（GitHub 私有免费仓需升级 Pro）→ 仓库当前**无分支保护**，机器人可直推 master；不需要 bypass 或 PR 方案。
3. **回滚实现方式**：**已定（v0.11 修订）**：一次回滚 commit（把本单 commit 写过的 key 恢复为 `commit_before` 里的旧值）+ sync 已同步过的侧（观察期只 sync next；`succeeded` 后两侧）；`succeeded → rolling_back` 允许，但先校验本单仍是该组 key 的最新写入者（否则 409）。不走 `git revert`。
4. **Kargo 资产处置**：**已定（v0.12）**：M3 上线后先 `kargoServingCd.enabled: false`（serving 的 Kargo 资产停用，模板保留一个发布周期兜底），M4 收尾再删 `templates/100-kargo.yaml` / `templates/101-kargo-serving-cd.yaml`；Kargo UI 只留本地账号排障、不再走 SSO。
5. **应用名冲突**：**已定（v0.13）**：发布应用 id（`release_apps.id`）复用现有值（如 `serving`），不新增 `platform.io/release-app`。已核：Argo CD Application 注解实际是 `platform.io/release-unit`（85/90 模板），`platform.io/app-id` 是 workload/监控 label（Prometheus relabel 用）；两者与 `release_apps.id` 同名同值。只有出现「一个资产挂多个发布应用」再加区分字段。
6. **多组件生效文件布局**：**已定（v0.12）**：单文件嵌套 key，写在同一个 `values.yaml`（`zhulong.chartVersion.{next,main}.<component>`，与 serving 现有写法同形）；不新建 `release/<app>.yaml`。业务 Application 的 `targetRevision` 直接引 `{{ .Values.zhulong.chartVersion.main.api }}`，不改 helm valueFiles 结构。
7. **`independent` 建应用向导的落点输入**：**已定（v0.13）**：M5 顺手做「按 `platform.io/component` 注解自动带出 Argo CD 应用名」的辅助发现 —— **只填空不覆盖**，失败回退手填。
8. **`independent` 的审批粒度**：一张聚合单一次放行全部组件，还是每组件一个放行按钮？**已定：每组件一个**（判据是按组件的，一次放行全部等于绕过按组件门禁；原型已按此改）。`locked` 一律整组一次放行、不随组件数增加。
9. **`?app=` 的默认值**：**已定（v0.12）**：不传 / 未知 app 取「当前用户第一个可见应用」（按 `release_apps.id` 排序）；一个可见的都没有 → 空态「你还没有可见的发布应用」（不落 `serving`）；URL 始终回写 `?app=<id>`。
10. **版本发现器的源凭据**：**已定（v0.13）**：Nexus helm **匿名读**（已核：`20-argocd.yaml` 的 `repositories` 只配了 github，Argo CD 拉 `helmRepo` 没有配任何凭据）；镜像仓 / 私有 git tag 需要时走**平台 env**（`RELEASE_REGISTRY_TOKEN` 按 host map、`RELEASE_GITHUB_TOKEN`），不进 `release_app_credentials`、不进库不进页面。
10b. **应用级仓库凭据的实现落点**：**已定（ADR 0006，v0.9）**：明文一次性 → 主密钥（`RELEASE_SECRET_KEY`，env 注入、不进库）AES-256-GCM 加密 → 独立表 `release_app_credentials`（app_id 为键，只写不读）；`release_apps.repo.auth` 只存 `{mode, username, source}`；平台不调 k8s、不写 Secret。遗留：同一仓库被多应用引用时**每个应用各存一份密文**（`app_id` 为键，先不做共享引用；要共享再加 `repo_credential` 表）。
10c. **读写凭据是否分离**：**已定（v0.13）**：先一份（read/write 共用同一份凭据），不拆；有合规要求再扩 `release_app_credentials(app_id, purpose)` 两行。
11. **`locked` 多组件「未变组件」是否写进 commit**：**已定（v0.12）**：只写有新值的 key（未变组件不写进 commit，diff 干净），commit message 正文列出整组版本摘要。
12. **仓库文件列表的范围**：**已定（v0.10）**：递归 `*.yaml`/`*.yml`；排除 `.git/`、`templates/`、`charts/`；逐文件解析只留含 `chartVersion` 键的；路径含 `secret`/`credential` 不列；排序按路径、上限 200。
13. **生效文件是否必须包含该应用的 key**：**已定（v0.13）**：选文件时**不校验** key（新应用首次接入允许文件里还没有该应用）；「读取组件」找不到 `chartVersion` 结构时提示；执行器写前仍强校验 key 存在。
14. **Argo CD 凭据（v0.11 起含写 token）**：**已定**：`ARGOCD_URL=http://argocd-server.argocd`（server 带 `--insecure`，集群内可达）；`ARGOCD_TOKEN` 只读保留 + 新增写 token `ARGOCD_SYNC_TOKEN`（本地账号 `ops-hub-release`，RBAC `applications, get` + `applications, sync`，`argocd account generate-token`）。**实施待办**：在 Argo CD（`argocd-cm` / `argocd-rbac-cm` 或 `20-argocd.yaml`）建账号与 policy。
15. **仓库文件解析的大小上限**：**已定（v0.13）**：单文件 ≤ 1MB（超大的跳过并记 `skipped[{path,reason}]`）；整体解析超时 15s（超时返回已扫描部分 + note）；与候选上限 200 一起生效，实测再调。
16. **关闭自动同步的配套（M3 前置）**：① gitops 里业务两侧 Application 去掉 `syncPolicy.automated`（根 `gitops` 保持 automated —— 它只渲染子 Application 的 targetRevision，不承载业务流量）；② Argo CD 上回收人对业务 Application 的 sync 权限（否则 UI 点 Sync 绕过平台闸门）；③ 关掉 automated 后 `selfHeal` 也没了（手工 drift 不再自动拉回）、`prune` 需平台调 sync 时显式带 `prune: true`（见 ADR 0007）。
