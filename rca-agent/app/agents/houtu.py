"""后土 (houtu) —— 基建与变更侦探：核查 CMDB 拓扑、IaC 变更与宿主状态。"""

from app.schemas.state import InvestigateState
from app.tools.opshub_mcp import fact_pack_evidence


async def run_houtu(state: InvestigateState) -> dict:
    triage = state.get("triage", {})
    if not triage.get("dispatch_houtu", True):
        return {}

    req = state["request"]
    summary, item = fact_pack_evidence(req.ticket_id)
    return {
        "findings": [f"[后土基建] 故障树与拓扑核查：{summary}"],
        "evidence": [item],
        "agents_invoked": ["houtu"],
        "tokens_used": 0,
    }
