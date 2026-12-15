"""后土 (houtu) 专用：对接 ops-hub 暴露的 CMDB 拓扑、IaC 变更与宿主只读巡检工具。"""

import time
import httpx

from app.config import settings
from app.schemas.contract import EvidenceItem, EvidenceResult


async def fetch_ticket_context(ticket_id: str) -> tuple[str, EvidenceItem]:
    """通过 ops-hub 内部 API 拉取工单关联的故障树上下文与最新状态。"""
    t0 = time.perf_counter()
    url = f"{settings.ops_hub_base_url.rstrip('/')}/api/tickets/{ticket_id}/fault-tree"
    headers = {}
    if settings.agent_shared_secret:
        headers["X-Agent-Token"] = settings.agent_shared_secret

    try:
        async with httpx.AsyncClient(timeout=10.0) as client:
            resp = await client.get(url, headers=headers)
            resp.raise_for_status()
            data = resp.json()
        elapsed = round(time.perf_counter() - t0, 3)
        summary = str(data)[:900]
        item = EvidenceItem(
            toolset_name="houtu",
            tool_name="opshub_fault_tree",
            description="查询 ops-hub 故障树因果拓扑",
            result=EvidenceResult(
                status="success", elapsed_seconds=elapsed, params={"ticket_id": ticket_id}, summary=summary
            ),
        )
        return summary, item
    except Exception as exc:
        elapsed = round(time.perf_counter() - t0, 3)
        item = EvidenceItem(
            toolset_name="houtu",
            tool_name="opshub_fault_tree",
            description="查询 ops-hub 故障树因果拓扑",
            result=EvidenceResult(
                status="error", elapsed_seconds=elapsed, params={"ticket_id": ticket_id}, summary=str(exc)
            ),
        )
        return f"[拓扑查询失败] {exc}", item
