# ops-rca-agent

`ops-hub` 的多 Agent 根因分析与受控自愈规划引擎，用于替代单体 Holmes。

## 神祇分工

- **白泽 (`baize`)**：分诊调度官，解析 `rcad` 事实包并拆解调查子任务
- **烛阴 (`zhuyin`)**：时序指标侦探，负责 VictoriaMetrics 波动取证
- **谛听 (`diting`)**：日志与链路侦探，负责 Loki 错误堆栈与熔断探测
- **后土 (`houtu`)**：基建与变更侦探，负责 CMDB 拓扑、IaC 变更与宿主只读巡检
- **獬豸 (`xiezhi`)**：铁面裁决官，校验证据链、防“现象当机制”、裁定 `verdict`（支持打回补查）
- **神农 (`shennong`)**：自愈开方师，仅针对 `real_incident` 从动作白名单生成带前置检查与回滚的修复提案
- **司命 (`siming`)**：闭环验收官，自愈动作执行后复查指标定夺关单或回滚

## 本地启动

```bash
cd rca-agent
cp .env.example .env
uv sync --dev
uv run uvicorn app.main:app --reload --port 8090
```
