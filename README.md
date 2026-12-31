# ops-hub · 运维中枢

统一入口 + 认证服务。当前处于**只实现了 auth 与前端壳**的阶段，其余域（工单 / 告警 / 审批 / 资产 / 作业）还没搬进来。

```
web/        前端：Vue 3 + Vite + vue-router（hash 路由）
  src/views/      概览 / 告警 / 作业 / 效能 / 资产 / 审批 / 用户与权限 / 登录
  src/components/ 顶栏、侧栏、状态栏、审批抽屉、通用小件
  src/lib/        api.js（fetch 封装）、store.js（会话与能力清单）
  src/data/       尚未接后端的示例数据
cmd/authd   认证服务入口
cmd/tfrun   Terraform 执行器：抢任务、跑 terraform、回写结果
cmd/rcad    根因分析执行器：自动入队、反推症状起点、调 Holmes、写结果
internal/auth           登录、会话、OIDC、用户与组、OIDC 客户端
internal/iac            基础设施域：工作区/运行/云账号、执行器、日志存储
internal/rca            根因分析：证据组装、模型调用、症状反推、排查手册
internal/platform/...   config / db（含迁移）
```

## 边界：只管认证，不管授权

| | 归谁 | 说明 |
|---|---|---|
| 认证 | **authd** | 密码、会话、OIDC 签发、用户与组 |
| 授权 | 中枢 core（未实现） | 角色、能力、审批判定 |
| 平台角色 | authd | 只有 `admin` / `user`，用来回答「能不能进认证控制台」 |

`/api/v1/auth/me` 返回的 `caps` 是**给前端渲染用的占位**，不是权限边界。接口侧永远自己校验。

## 两种跑法

### 1. 两个镜像（生产形态）

前后端分开构建：

镜像 tag 由 CI 自动回写：`main` 上推 `sha-<7>`，打 `v*` tag 时推版本号。回写提交带
`[skip ci]`，避免自激；ArgoCD 跟随 `main` 自动同步。

| 镜像 | 内容 | 端口 |
|---|---|---|
| `ss-vip/ops-hub-auth` | authd 二进制（只做认证） | 8080（只对内） |
| `ss-vip/ops-hub-web` | nginx + Vite 产物 | 8080（对外） |
| `ss-vip/ops-hub-tfrun` | tfrun + terraform + git（不对外） | 无 |
| `ss-vip/ops-hub-rcad` | rcad：根因分析 worker（不对外） | 无 |

web 的 nginx 把 `/api`、`/oauth`、`/.well-known` 反代到 auth——**必须同源**，否则会话 cookie 要改成 `SameSite=None` 并配 CORS。

命名约定：仓库是平台（`ops-hub`），里面每个服务一个镜像和一个 Dockerfile——
`Dockerfile.auth` → `ops-hub-auth`；将来 core/runner 同理（`Dockerfile.core` → `ops-hub-core`）。
不要用 `server` 这种名字，它会让「哪个才是后端」在第二个服务出现时变成歧义。

```bash
export ADMIN_PASSWORD='<至少 12 位、非纯数字>'
docker compose up -d --build
# 打开 http://localhost:8080/
```

本地不想起 nginx 时，也可以让 authd 直接托管 dist（仅开发用）：

```bash
cd web && npm ci && npm run build && cd ..
WEB_DIST=./web/dist DATABASE_URL=... go run ./cmd/authd
```

### 2. Vite 开发模式（有 HMR）

```bash
cd web && npm install && npm run dev   # http://localhost:5173，/api 代理到 :8080
```

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `DATABASE_URL` | 必填 | Postgres 连接串 |
| `ADDR` | `:8080` | 监听地址 |
| `ISSUER` | `http://localhost:8080` | OIDC issuer，**换它会让已签发的 token 全部失效** |
| `JWT_KEY_DIR` | `./.keys` | RSA 私钥目录（`jwt_rsa.pem`）。本地/compose 里首次启动自动生成；K8s 里来自只读挂载的 Secret（`opsHub.auth.keysSecret`，必填），缺文件启动即失败（Secret 模式不自动生成，防止静默换钥） |
| `SESSION_TTL` | `12h` | 浏览器会话有效期 |
| `ACCESS_TOKEN_TTL` | `15m` | 访问令牌有效期 |
| `REFRESH_TOKEN_TTL` | `720h` | refresh token 有效期 |
| `COOKIE_SECURE` | `false` | 上线走 HTTPS 时必须设 `true` |
| `ADMIN_EMAIL` / `ADMIN_PASSWORD` | 空 | 只在**没有任何用户**时创建初始管理员 |
| `FEISHU_APP_ID` / `FEISHU_APP_SECRET` | 空 | 飞书扫码登录（ADR 0009）。两者都配置才启用 |
| `FEISHU_JIT` | `true` | 飞书首次登录无同邮箱用户时自动建号（角色=成员）；`false` 则拒绝未绑定账号 |
| `FEISHU_AUTHZ_URL` / `FEISHU_TOKEN_URL` / `FEISHU_USERINFO_URL` | 官方地址 | 覆盖飞书 OAuth 端点（Lark 国际版用） |
| `WEB_DIST` | 空 | 设置后托管该目录的静态文件 |
| `ALLOWED_ORIGINS` | 空 | 额外允许的 CORS 来源（逗号分隔） |

## 飞书扫码登录

个人飞书账号（免费版建"团队"即可，无需企业认证）就能接入：

1. [飞书开放平台](https://open.feishu.cn/app)创建**企业自建应用**（不要选商店应用），拿 App ID / App Secret；
2. 权限管理开通「获取用户邮箱信息」（`contact:user.email:readonly`，用于按邮箱绑定已有账号）；
3. 安全设置 → 重定向 URL 加 `https://hub.ss-vip.cn/api/v1/auth/feishu/callback`；
4. 版本管理与发布 → 发布应用（个人版免审核）；
5. 生产：把 `FEISHU_APP_ID` / `FEISHU_APP_SECRET` 加进 `ops-hub-secret`（gitops 侧），重启 auth；本地：export 后 `docker compose up auth`。

登录行为：首次扫码按邮箱匹配绑定已有账号；没有匹配（或飞书没绑邮箱）且 `FEISHU_JIT=true`
时自动创建成员账号。管理员可在「认证控制台 → 用户」里绑定 / 解绑 open_id，把飞书身份挪到
自己的账号上。密码登录不受影响，admin 兜底入口永远保留。

## 基础设施执行器（tfrun）的环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `DATABASE_URL` | 必填 | 与 cored 同一个库 |
| `TF_BACKEND_BUCKET` | 必填 | state 桶（S3 兼容），**没有它 apply 会写本地盘** |
| `TF_BACKEND_ENDPOINT` | 空 | MinIO/OSS/COS 的地址；空=标准 S3 |
| `TF_BACKEND_REGION` | `us-east-1` | 桶区域 |
| `TF_BACKEND_ACCESS_KEY` / `TF_BACKEND_SECRET_KEY` | 空 | 留空表示用实例/节点角色 |
| `ARTIFACT_DIR` | `/var/lib/ops-hub/tf` | 日志与 plan 的本地目录（S3 未配时使用） |
| `ARTIFACT_S3_ENDPOINT` / `_BUCKET` / `_USE_SSL` | 空 | 日志与 plan 的 S3 存储 |
| `GIT_TOKEN` | 空 | 拉私有仓库的只读令牌（建议 GitLab deploy token，scope 只 read_repository） |
| `GIT_USER` | `oauth2` | basic auth 用户名。deploy token 要用 `gitlab+deploy-token-N`，用错就是 401 |
| `OIDC_TOKEN_URL` | 空 | 自建 OIDC 联邦：换 token 的端点（如 `https://hub.ss-vip.cn/oauth/token`） |
| `OIDC_CLIENT_ID` | 空 | 机密客户端 ID（需 `machine` scope） |
| `OIDC_CLIENT_SECRET` | 空 | 客户端密钥，来自 Secret |
| `OIDC_PROVIDER_ARN` | 空 | 云侧 OIDC 提供商 ARN（阿里云 `acs:ram::...:oidc-provider/<name>`） |
| `TF_BIN` | `terraform` | terraform 二进制路径 |
| `PLAN_TIMEOUT` / `APPLY_TIMEOUT` | `20m` / `60m` | 超时先 SIGINT 保存 state，再 SIGKILL |

## 根因分析（RCA）

工单详情页的「AI 候选根因」：模型（Holmes，带指标 / 日志 / 链路工具）给出 1~3 条候选根因、证据和真假判定（真故障 / 阈值问题 / 证据不足），人工采纳后写回 `root_cause`。

**不是「一键出结论」，三个角色刻意分开：**

- `cored` 只做短动作：手动触发插一行 `rca_finding`（pending）、读结果、采纳
- `rcad` 常驻 worker：给最近 30 分钟内、还没有调查记录的 S1/S2 告警单自动入队 → 排队期间反推症状起点 → 到点领取 → 调分析引擎 → 写结果
- 前端只轮询：有 pending/running 时每 5 秒拉一次，全部终态就停

分析引擎可选（`RCA_ENGINE`）：默认 `holmes`（单体模型服务，行为不变）；设为 `multi_agent` 则改调独立的 Python 多 Agent 服务 [`rca-agent/`](./rca-agent)（白泽分诊 → 烛阴/谛听/后土并行取证 → 獬豸裁决 → 神农开方 → 司命验收），并可产出结构化自愈提案（写入 `rca_finding.remediation`）。切换只改配置，Holmes 随时可回退。

为什么拆进程：调查几十秒到几分钟，放在 API 进程里任何一个外部依赖变慢都会拖住工单接口，而且 cored 每次发版都会打断正在跑的调查。两者只通过 PG 通信，不引消息队列。

**平台自己先查一遍**（不消耗模型的工具预算）：preflight（集群标签 / Redis / PG / Pod / 节点 / 重启 / 熔断日志）、服务拓扑（Istio 或 OTel）、症状起点反推（规则 `expr` + `for` 反查 VM）、按规则名匹配排查手册、同团队历史根因。

降级是逐项的：没配 VM 就没有拓扑 / preflight / 反推；没配 Loki 就跳过熔断探测；对应的服务地址为空则整块关闭，建单与工单流程完全不受影响。

运维注意：`rca_finding` 里 `status='pending' AND not_before < now() - 10min` 持续大于 0，说明 rcad 没在跑（或 Holmes 不可达），应当告警——否则表现只是「AI 分析怎么不出了」。

| 变量 | 默认 | 说明 |
|---|---|---|
| `RCA_ENGINE` | `holmes` | 执行引擎：`holmes`（默认，行为与升级前一致）或 `multi_agent`（独立 Python 多 Agent 服务） |
| `HOLMES_URL` | 必填（holmes 引擎） | Holmes 模型服务地址；`holmes` 引擎下为空 = 整块关闭（cored 的接口返回 503） |
| `HOLMES_MODEL` | `deepseek` | Holmes 的 modelList 别名 |
| `AGENT_URL` | 必填（multi_agent 引擎） | 多 Agent 服务地址（如 `http://rca-agent:8090`） |
| `AGENT_MODEL` | 服务端默认 | 多 Agent 的模型全名（litellm 形式，如 `deepseek/deepseek-chat`）；空则用服务端 `DEFAULT_MODEL` |
| `AGENT_SHARED_SECRET` | 空 | rcad 与多 Agent 服务间的共享密钥（Header `X-Agent-Token`）；两端都空则不校验 |
| `RCA_MIN_SEVERITY` | `S2` | 自动调查的最低级别；S1 立即跑，S2 排队 |
| `RCA_DELAY` | `90s` | S2 的排队延迟，等同一团队的并列告警到齐 |
| `RCA_TIMEOUT` | `180s` | 单次调查上限 |
| `VICTORIAMETRICS_URL` | 空 | 拓扑 / preflight / 症状反推；空则跳过 |
| `LOKI_URL` | 空 | 熔断日志探测；空则跳过 |

排查手册存在 `rca_playbook`，在侧栏「管理 → 排查手册」（`/config`，页内保留排查手册 / 合并维度 / 根因调查）维护；按告警规则名由 PG 正则 `~` 匹配。规则改名导致旧名命中、新名不再命中时的发布/回滚会返回 `warnings` 提示（不阻断），详情见 ADR 0005。规则不再有 `runbook` 字段，模型建议域已下线（前端入口删除，后端写接口统一 410，历史数据只读保留）。

## 规则中心（分诊 / 抑制 / 规则级因果边）

ADR 0003 起，规则是数据库中的结构化对象，**DB 是唯一真相源**（不再挂规则 ConfigMap / 读 `ALERT_RULES_DIR`）：

- **生效版本**：`alert_rule_state.active_version` → `alert_rule_releases.payload` 全量快照；`alert_rules` / `alert_rule_edges` 是生效版物化表。发布事务 = 写 release + 物化 + 切指针；回滚前向生成新版本（只增不回拨）。
- **传播**：`alertd` 每 30 秒轮询 `active_version`，变了才拉快照校验后热加载；失败保留上一份有效规则；`/metrics` 暴露 `alert_rules_active_version`。`core` 直读库，RCA 规则来源同样切到库。
- **编辑**：页面「管理 → 规则与收敛配置」（`/rules` 四页签：规则 / 因果全图 / 覆盖缺口 / 版本历史）。规则级检出锁（15 分钟 TTL）+ 按规则一份共享草稿；**保存草稿即释放锁**，下一位检出者看到同一份草稿继续改；草稿 `rev` 校验防丢更新；发布校验整版（`causes` 环带路径、自环、重复 id、空 expr、非法 notify/severity、recover=0、抑制边缺等值维度、被引用规则停用等）。
- **分诊**：`alert_rules.notify`（ticket / evidence，evidence 术语称「线索」）；`scope` / `signal` 可为空并进覆盖缺口看板。建单/证据/抑制/归并依据全部来自规则列与规则级边。
- **归并**：`merge_key = <level>:<value>|<rule_id>`；跨规则归并走 `causes` 边，锚点深度来自规则级上游链，抑制检查走 `suppresses` 边（空 `equal` 不抑制）。旧的 `fault_class` / 类别图 / 按单求值链已删除。
- **历史清零**：一键脚本 `DATABASE_URL=... sh deploy/sql/cleanup_alert_data.sh --yes [--with-drop]`（pg_dump 备份 → `cleanup_alert_history.sql` 快照行数写 audit → TRUNCATE 12 表 → 可选 drop 旧表/列 → 可选清理 Redis → 核对）。导入旧 YAML：`go run ./cmd/ruleimport -dir <rules-dir>`（同时把旧 glob 桶转 `implies` 簇边）。

## 接口

**会话**

- `POST /api/v1/auth/login` `{email,password}` → 种 `opshub_sid` cookie
- `POST /api/v1/auth/logout`
- `GET  /api/v1/auth/me` → `{user, caps}`

**用户 / 客户端（需要 admin）**

- `GET/POST /api/v1/users`
- `PATCH /api/v1/users/{id}` `{name,role,status}`
- `POST /api/v1/users/{id}/password` `{password}`
- `GET/POST /api/v1/clients`

**OIDC**

- `GET  /oauth/authorize`（授权码 + PKCE）
- `POST /oauth/token`（`authorization_code` / `refresh_token`）
- `GET  /oauth/userinfo`
- `POST /oauth/revoke`
- `GET  /.well-known/openid-configuration`
- `GET  /.well-known/jwks.json`

**基础设施（Terraform）**

- `GET/POST /api/v1/iac/accounts`（写要 `iac:admin`）
- `GET/POST /api/v1/iac/workspaces`、`PATCH /api/v1/iac/workspaces/{id}`
- `GET/POST /api/v1/iac/runs`、`GET /api/v1/iac/runs/{id}`、`GET .../logs`
- `POST /api/v1/iac/runs/{id}/cancel`
- `GET /api/v1/iac/resources`、`GET /api/v1/iac/drift`

apply **不是**独立接口：必须带 `plan_run_id`，指向一条 `planned` 的计划。
能力：`iac:read` / `iac:plan` / `iac:apply` / `iac:admin`（destroy 另需工作区开启 `allow_destroy`）。

**根因分析**

- `GET  /api/v1/tickets/{id}/rca` → `{enabled, findings}`（要 `ticket:read`）
- `POST /api/v1/tickets/{id}/rca` 手动触发一次调查（要 `rca:analyze`；已有调查在跑返回 409）
- `POST /api/v1/tickets/{id}/rca/{fid}/accept` 采纳为根因结论（要 `rca:analyze`）

`rca:analyze` 与 `ticket:write` 分开：发起调查会消耗模型额度、采纳会改工单结论，只读审计角色能看到历史结论但不该顺手点一下。

支持的 scope：`openid` `profile` `email` `groups` `offline_access`。
public 客户端强制 PKCE(S256)；confidential 客户端支持 `client_secret_basic` 与 `client_secret_post`。

## 安全上做了什么

- 密码 bcrypt cost 12，最短 12 位，禁止纯数字、禁止等于邮箱
- 会话令牌 32 字节随机，**库里只存 sha256**
- 授权码一次性、5 分钟、存哈希、`SELECT ... FOR UPDATE` 防并发重放
- refresh token 轮换（取用即吊销旧的）
- 登录按邮箱限速（5 次/分钟），用户不存在时也跑一次 bcrypt，避免时序枚举
- 写接口校验 `Origin`，配合 `SameSite=Lax` 挡 CSRF
- `redirect_uri` 必须与注册值精确匹配，不合法时**不跳转**（防开放重定向）
- 登录事件落 `login_events`（登录 / 失败 / 停用 / 登出）

## 前端说明

- Vue 3 + `<script setup>`，路由用 hash 模式（`/#/job/runs/1024`），不需要服务端重写规则
- 前端独立镜像：`web/Dockerfile` 多阶段构建 → nginx；反代配置在 `web/nginx/default.conf.template`
- auth 镜像不含前端产物；`WEB_DIST` 只用于本地开发时让 authd 直接托管 dist
- 会话校验在路由守卫里：刷新任何深链先打一次 `/api/v1/auth/me`，401 就跳登录并带上 `next`
- 能力清单只用于渲染导航与按钮；`can()` 是体验优化，不是权限边界
- 「用户」tab 已接真实接口（列表 / 新建 / 改角色 / 启停 / 重置密码）；其余 tab 仍是示例数据，页面右上角有标注
- 工单抽屉里的「AI 候选根因」接真实接口：状态、真假判定、摘要/完整分析、证据链、告警快照、采纳

## 扩展点（加东西时改哪里）

| 要加什么 | 改哪里 | 不用碰 |
|---|---|---|
| 一个新的运维域 | `web/src/domains.js` 加一条 + 新建 `views/Xxx.vue` | 路由、侧栏、状态栏 |
| 域里的一个新页面 | `web/src/data/mock.js` 的 `PAGES.<域>` 加一条（带 `d` 字段就自动是「待建」页） | 任何组件 |
| 换数据来源（示例 → 接口） | `web/src/lib/datasource.js` | 视图 |
| 新的大屏 / 打印视图 | 新增 layout，复用 `datasource` 与 `can()` | 现有视图 |

两条硬约束：

- 视图**不直接** import `data/mock`，只通过 `ds`
- 域的元信息（路径、分组、所需能力、页面清单）只在 `domains.js` 出现一次

## 还没做

- 只做了认证与用户管理；`web` 里的「角色与权限 / 应用接入 / 变更记录」仍是示例数据
- RCA 只做了核心闭环：没有追问 / 自由提问、没有历史结论的向量召回（当前退化成「同团队最近 5 条」）
- 分支条件没有页面编辑器（SQL 维护）；证据单自动吸收只处理「唯一宿主」的情况，多候选需要人工判断
- 没有 MFA、密码重置邮件、会话列表（踢下线）
- 没有 SCIM / LDAP 联邦
- 多副本时登录限速是进程内的，要全局一致得接 Redis
- **没有在有 PG 的环境里跑过端到端 OIDC 流程**：本机只有单元测试（密码策略、PKCE、JWT 签名与过期、JWKS 结构）。接环境后第一件事是跑一遍 `authorization_code`。
