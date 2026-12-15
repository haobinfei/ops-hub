"""烛阴 (zhuyin) —— 时序指标侦探：掌管时间轴上的 VictoriaMetrics 波动取证。"""

from pydantic import BaseModel, Field

from app.llm.client import complete_structured
from app.schemas.contract import EvidenceItem
from app.schemas.state import InvestigateState
from app.tools.prometheus import query_instant

SYSTEM_PROMPT = """你是时序指标侦探「烛阴」。根据白泽派发的任务与工单事实，生成最多 2 条只读 PromQL 查询。
只输出 JSON：
{"queries": [{"promql": "...", "description": "查询目的"}]}"""


class _QueryItem(BaseModel):
    promql: str
    description: str = ""


class _ZhuyinPlan(BaseModel):
    queries: list[_QueryItem] = Field(default_factory=list, max_length=2)


async def run_zhuyin(state: InvestigateState) -> dict:
    triage = state.get("triage", {})
    if not triage.get("dispatch_zhuyin", True):
        return {}

    req = state["request"]
    tasks = "；".join(triage.get("zhuyin_tasks", [])) or "核查目标对象的核心黄金指标与资源水位"
    plan, tokens = await complete_structured(
        SYSTEM_PROMPT,
        f"派发任务：{tasks}\n\n工单背景：\n{req.ask[:4000]}",
        _ZhuyinPlan,
        model=req.model or None,
    )

    findings: list[str] = []
    evidences: list[EvidenceItem] = []
    for q in plan.queries[:2]:
        if not q.promql.strip():
            continue
        summary, item = await query_instant(q.promql.strip(), q.description)
        findings.append(f"[烛阴指标] {q.description or q.promql}: {summary}")
        evidences.append(item)

    return {
        "findings": findings,
        "evidence": evidences,
        "agents_invoked": ["zhuyin"],
        "tokens_used": tokens,
    }
