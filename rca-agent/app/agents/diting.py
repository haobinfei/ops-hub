"""谛听 (diting) —— 日志与调用链侦探：捕获海量日志中的异常堆栈与熔断回声。"""

from pydantic import BaseModel, Field

from app.llm.client import complete_structured
from app.schemas.contract import EvidenceItem
from app.schemas.state import InvestigateState
from app.tools.loki import query_logs

SYSTEM_PROMPT = """你是日志侦探「谛听」。根据白泽派发的任务与工单事实，生成最多 2 条只读 LogQL 检索语句。
只输出 JSON：
{"queries": [{"logql": "{namespace=\"serving\"} |~ \"error|exception|timeout\"", "description": "检索目的"}]}

LogQL 语法要求：
- 多个关键字或匹配用正则过滤器 `|~ "a|b"`，**禁止**写 `or |=` 这种非法语法；
- 时间窗与 limit 由工具自动带上（最近 1 小时），logql 里不要写时间条件，只写流选择器与过滤器。"""


class _LogQueryItem(BaseModel):
    logql: str
    description: str = ""


class _DitingPlan(BaseModel):
    queries: list[_LogQueryItem] = Field(default_factory=list)


async def run_diting(state: InvestigateState) -> dict:
    triage = state.get("triage", {})
    if not triage.get("dispatch_diting", True):
        return {}

    req = state["request"]
    tasks = "；".join(triage.get("diting_tasks", [])) or "检索目标对象异常时间窗内的错误日志与熔断记录"
    plan, tokens = await complete_structured(
        SYSTEM_PROMPT,
        f"派发任务：{tasks}\n\n工单背景：\n{req.ask[:4000]}",
        _DitingPlan,
        model=req.model or None,
    )

    findings: list[str] = []
    evidences: list[EvidenceItem] = []
    for q in plan.queries[:2]:
        if not q.logql.strip():
            continue
        summary, item = await query_logs(q.logql.strip(), description=q.description)
        findings.append(f"[谛听日志] {q.description or q.logql}: {summary}")
        evidences.append(item)

    return {
        "findings": findings,
        "evidence": evidences,
        "agents_invoked": ["diting"],
        "tokens_used": tokens,
    }
