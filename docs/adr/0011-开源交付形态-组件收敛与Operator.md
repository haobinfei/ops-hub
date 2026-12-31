# ADR 0011：开源交付形态——组件收敛（all-in-one）为体，Operator 为壳

- 状态：已接受（2026-12-31）
- 决定人：用户（SRE / 运维架构）
- 相关代码：`deploy/helm/ops-hub/`、`cmd/authd|cored|alertd|rcad|tfrun`、`Dockerfile.*`、`web/`（待建：`cmd/ops-hub`、operator 模块）
- 相关文档：`GLOSSARY.md`、`docs/adr/0002`（tfrun 安全域）、`docs/adr/0004`（断点续跑，rcad 并入的前提）、`deploy/helm/ops-hub/templates/deployment-auth.yaml`（私钥 Secret 化先例）
- 关联 issue：haobinfei/ops-hub#30（父，含子任务拆分 #31–#40）

## 背景

作为开源系统对外，部署门槛是第一印象。现状：

- **7 个 Deployment + 1 CronJob + 6 Service**：authd / cored / web / rcad / rca-agent / alertd / tfrun + drift CronJob，多份 Dockerfile、7 个镜像；
- **5 个外部中间件**：Postgres、Redis、VictoriaMetrics、Loki、MinIO；
- 内部安装靠 gitops + Argo CD + 精调 valuesObject，这套「安装知识」开源用户没有。

两个问题必须分开看：

1. **组件数量**是架构问题——组件分开各有理由（伸缩域、技术栈、安全域），但对中小安装是过度拆分；
2. **交付形态**是打包问题——operator 只能**隐藏**组件数，不能减少它；而且 Postgres 等 5 个中间件 operator 管不动（把它们 claim 进 reconcile = 复杂度爆炸，否决）。

前置：auth 的 JWT 私钥已从 RWO PVC 迁到只读挂载 Secret（见 deployment-auth.yaml 头注释），「把每 Pod 状态外部化 → 副本无状态 → 滚动更新」的改造已开了先例。

## 决定

- **三阶段演进，operator 是终点不是起点**：
  1. 现状 chart 全拓扑——内部安装与降级路径保留；
  2. **组件收敛**：Go 服务合并为单二进制 `ops-hub`，按子命令分角色；
  3. **Operator**：`OpsHub` CRD 一个 CR 拉起收敛后的拓扑，reconcile 复用 chart 模板（单源）。

- **组件收敛（阶段二）的目标拓扑——镜像 7→2，部署单元默认 2~3**：
  - `ops-hub serve`：一个进程 = web 静态资源 + authd + cored + alertd + rcad。
    - web 静态文件嵌进 Go 二进制，nginx 容器退役；API 与页面天然同源，deployment-web 头注释记录的反代 / SameSite 跨域问题消失。
    - rcad 并入 serve 的前提是 ADR 0004 断点续跑：serve 重启打断在跑调查由 checkpoint + 孤儿回收接管；terminationGracePeriodSeconds ≥ 现值（240s）。
    - alertd 分片退化为进程内分片（`SHARD_TOTAL` 环境变量语义废弃），评估循环随 serve 启停。
  - `ops-hub worker --role=iac`（tfrun）：**永不并入**——公网出口、专属 SA（RBAC 为空）、网络策略单独放行，是独立安全域（ADR 0002）。
  - `ops-hub-rca-agent`（Python）：保留独立镜像与 Deployment；RCA 关闭时不部署。
  - 角色开关 `--role`/`--roles`：默认单进程全角色；规模上来时把 rcad / tfrun 拆回独立 Deployment——收敛是默认形态，不是唯一形态。
  - 兼容期保留 `cmd/authd` 等独立入口，不删除（灰度 / 回滚路径）。

- **Operator（阶段三）的边界**：
  - CRD `OpsHub`（group `ops-hub.io`，与现有 label / annotation 域一致）：spec 收敛后只剩少量字段——镜像 / 副本 / 角色开关 / 中间件连接串引用 / RCA 开关；status 出 conditions（组件健康、版本、中间件连通性）。
  - **模板单源**：operator 内嵌 `deploy/helm/ops-hub/templates` 作为唯一 YAML 来源（helm engine 渲染），不另写一套 kubebuilder manifest——杜绝 chart 与 operator 双源漂移。
  - **不 claim 中间件**：PG / Redis / VM / Loki / MinIO 由用户自备；operator 只做连通性检查写进 status。「依赖预装」参考 manifest 可以给，但不进 controller。
  - 分发：MVP 用静态 manifests（CRD + RBAC + operator Deployment），不做 OLM bundle。

## 代价与未决

- 单进程故障域变大：serve 挂 = 页面 / 认证 / 工单 / 告警评估全挂。缓解：`--role` 可拆；告警评估是 30s 周期任务，中断一轮无感。
- serve 的滚动更新窗口会打断在跑调查：依赖 ADR 0004 断点续跑兜底，需要专门验证（含 SIGTERM grace 内收尾）。
- 模板单源要引入 helm engine 依赖（或等价渲染器），operator 镜像变大；CRD schema 与 values 的映射要写转换层。
- 中间件门槛没有解决：PG / Redis / VM / Loki / MinIO 仍要自备。未决：是否提供指向 bitnami 等子 chart 的「一键依赖」参考安装。
- CI / bump-chart 需要适配单镜像：现有按镜像 tag 逐个回写的 job 要改。
- 阶段二的切换窗口：内部集群先影子并行（all-in-one 实例旁路跑）再切，还是直接切？未决。
- operator 是新的维护承诺（CRD 演进、RBAC、兼容矩阵）；收敛完成前不动工，避免 reconcile 一个 7 组件拓扑。

## 被否决的方案

- **直接做 operator、不收敛组件**：CRD 要复刻整份 values.yaml，7 个组件的 reconcile / 升级编排全进 controller——复杂度最高，组件门槛原样留给用户。
- **tfrun 并入 serve**：破坏安全域（公网出口、空 RBAC SA、独立网络策略），违反 ADR 0002 的隔离意图。
- **rca-agent 重写进 Go**：Python 生态（LangGraph / LiteLLM）迁移成本高、收益低；保留独立可选组件。
- **operator 顺带 claim 中间件**：把 5 个中间件拉进 reconcile 是另一个平台级工程，先把平台自己管好。
- **只留 chart、不做 operator**：用户明确要求 operator 作为开源分发形态；chart 降级为内部路径与 operator 的模板单源。
