"""司命 (siming) —— 闭环验收官：自愈动作执行后复查黄金指标，定夺关单或触发回滚。"""

from pydantic import BaseModel

from app.llm.client import complete_structured
from app.schemas.contract import EvidenceItem, VerifyRequest, VerifyResponse
from app.tools.prometheus import query_instant

SYSTEM_PROMPT = """你是自愈验收官「司命」。根据自愈动作执行后的最新指标核查结果，判定故障是否已恢复。
只输出 JSON：
{
  "recovered": true,
  "decision": "close_ticket | rollback | escalate_s1",
  "summary": "一句话验收结论（含恢复前后关键指标对比）"
}"""


class _SimingVerdict(BaseModel):
    recovered: bool
    decision: str = "escalate_s1"
    summary: str


async def run_siming(req: VerifyRequest) -> VerifyResponse:
    # 复查核心错误率/健康状态指标（后续可按动作 target 动态拼接）
    evidences: list[EvidenceItem] = []
    check_notes: list[str] = []
    for act in req.executed_actions:
        summary, item = await query_instant(
            f'up{{instance=~"{act.target}.*"}}',
            description=f"验收动作 {act.action} 后目标 {act.target} 存活状态",
        )
        evidences.append(item)
        check_notes.append(f"- 目标 {act.target} ({act.action}): {summary}")

    verdict, _ = await complete_structured(
        SYSTEM_PROMPT,
        f"原故障背景：\n{req.original_ask[:3000]}\n\n执行后复查结果：\n" + "\n".join(check_notes),
        _SimingVerdict,
    )
    decision = verdict.decision if verdict.decision in ("close_ticket", "rollback", "escalate_s1") else "escalate_s1"
    return VerifyResponse(
        recovered=verdict.recovered,
        decision=decision,  # type: ignore[arg-type]
        summary=verdict.summary,
        evidence=evidences,
    )
