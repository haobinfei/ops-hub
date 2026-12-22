# ADR 0005：规则不再带 runbook；排查手册只保留 rca_playbook；模型建议域下线

- 状态：已接受（2026-12-22）
- 决定人：用户（SRE / 运维架构）
- 相关代码：`internal/alertengine/rules.go`、`internal/core/rules/`（`store.go`、`rename_warnings.go`）、`internal/core/rules_api.go`、`internal/core/alerts_rules.go`、`internal/core/model_offline.go`、`internal/rca/playbook.go`、`web/src/views/Rules.vue`、`web/src/views/Config.vue`、迁移 `0066_drop_rule_runbook.sql`
- 相关文档：`docs/adr/0003-规则中心.md`（本文废止其中规则 `runbook` 字段部分）、`GLOSSARY.md`、GitHub issue #3（规格）

## 背景

规则中心落地后留下两处「看起来存在、实际错位」的东西：

1. **排查手册有两个名字、两套落点**：规则字段 `alert_rules.runbook` 被创建、编辑、导入导出，但**没有任何运行期消费者**；RCA 真正加载进 prompt 的是 `rca_playbook`（按告警规则名正则匹配、支持 `depends_on` 组件补齐）。两处并存必然漂移，配置者也无法判断该写哪里。
2. **模型建议域已与规则中心脱节**：`rule_mapping` / `branch_condition` 的目标表（`fault_rule_map` / `fault_branches`）已被 ADR 0003 删除，生成接口直接报错、页面入口却仍存在，部分旧建议的「一键采纳」会被后端拒绝（400），形成「按钮亮着、点了报错」的半成品状态；其余建议的 prompt 仍按旧「故障类别」口径生成，且只能人工照做。

另外，`rca_playbook` 是唯一保留的排查手册后，它匹配的是**规则名**，而规则中心允许直接修改规则名并发布。规则改名后旧手册会**静默不再命中**，与「这次故障恰好没匹配到手册」完全同形；回滚也可能把规则名改回/改走。

## 决定

### 1. 规则不再携带 runbook，排查手册只保留 rca_playbook

- 规则模型（评估引擎 Rule、规则中心快照 RuleJSON、YAML 导入导出、审计 diff、只读 RuleView）全部移除 `runbook` 字段；规则表单去掉对应输入框；审计字段级 diff 不再比较它。
- 新增迁移 `0066_drop_rule_runbook.sql`：`ALTER TABLE alert_rules DROP COLUMN IF EXISTS runbook`。历史迁移与历史 release/draft payload 保持不可变；旧快照中的 `runbook` 键反序列化时自然忽略，草稿下次保存/发布后新快照不再包含。
- 手册统一在侧栏「排查手册」（原「配置管理」，路由保持 `/config`）维护，页内保留「排查手册」（可写）与「合并维度」「根因调查」（只读）子页签。

### 2. 规则改名 → 手册失配告警（只告警、不阻断）

- **触发点**：发布草稿（`Publish`）与前向回滚（`Rollback`）两条路径都做；比较改动前生效版与变更后版本中同 ID 规则的 `name` 变化（新增/删除规则不算改名）。
- **判定口径**：读取启用且 `match_pattern` 非空的 `rca_playbook`，对每个改名项判断「旧名命中且新名不命中」，正则判断走 PostgreSQL `~`（与 RCA `matchPlaybooks` 同口径），手册按 `priority DESC, name` 稳定排序。
- **容错**：单本历史手册正则非法或查询失败时跳过该手册并记录日志，不得让发布/回滚事务失败，也不影响其他手册的判定。
- **响应与审计**：发布/回滚成功响应新增 `warnings` 字符串数组（无警告为空数组）；每条文案包含规则旧名、新名与受影响手册名列表。现有 `alert_rule.publish` / `alert_rule.rollback` 审计记录中带 `warnings`。前端在规则中心顶部显示可关闭的警告横幅；无警告时仍走原有 toast。

### 3. 模型建议域整页下线

- **前端**：删除 `model` 域注册（导航与路由消失）、`web/src/views/Model.vue`、`PAGES.model` 与 `api.js` 中的模型建议封装；删除依赖该页面的前端契约测试，替换为「域已下线」契约断言。
- **后端**：保留 `GET /api/v1/model/suggestions` 与 `GET /api/v1/model/eval-cases` 的只读实现；`POST /api/v1/model/generate`、`POST /api/v1/model/suggestions/{id}/accept`、`POST /api/v1/model/suggestions/{id}/reject`、`POST /api/v1/model/eval-cases/seed`、`PUT /api/v1/model/eval-cases/{ticketID}` 统一返回 HTTP 410 Gone，带可读错误说明。
- 下线文案集中在 `internal/core/model_offline.go` 一处；不删除数据表、`internal/model` 包与历史数据，后续「模型建议输出一条规则或一条规则级边」改造完成后替换路由映射即可重开。

## 代价与未决

- 规则改名告警依赖发布/回滚路径的运行时查询；若手册表现有正则不规范，只跳过不报错，需要在手册管理页依靠写入校验兜底。
- 手册仍按规则名匹配，未改为规则 ID 绑定（改绑定涉及历史手册迁移与 RCA 语义变化，不在本次范围）。
- 模型建议历史数据保留只读，但前端已无查看入口；需要回放时直接查表或调用 GET 接口。

## 被否决的方案

- **规则 `runbook` 改为真正生效（RCA 优先读它）**：需要同时改造规则发布模型、RCA 读取与手册依赖补齐，两处手册仍然并存；相比直接收口到 `rca_playbook` 只增加复杂度。
- **改名时直接拒绝发布/回滚**：规则改名是合法编辑（只影响展示），阻断会让紧急改名无法发布；告警 + 审计让配置者当场看到影响即可。
- **只删前端页面、保留后端写接口**：页面没了但接口仍能写出「只能人工照做」或注定 400 的建议，后续调用方（脚本/旧客户端）继续产出无效数据；410 明确告知下线并保留历史只读。
