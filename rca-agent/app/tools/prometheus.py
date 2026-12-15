"""烛阴 (zhuyin) 专用：VictoriaMetrics 只读查询工具。"""

import time
import httpx

from app.config import settings
from app.schemas.contract import EvidenceItem, EvidenceResult


async def query_instant(promql: str, description: str = "") -> tuple[str, EvidenceItem]:
    """执行瞬时 PromQL 查询，返回文本摘要与标准 EvidenceItem。"""
    desc = description or f"查询指标: {promql}"
    if not settings.vm_query_url:
        item = EvidenceItem(
            toolset_name="zhuyin",
            tool_name="vm_query_instant",
            description=desc,
            result=EvidenceResult(status="error", params={"query": promql}, summary="VM_QUERY_URL 未配置"),
        )
        return "[跳过] VictoriaMetrics 未配置", item

    t0 = time.perf_counter()
    url = f"{settings.vm_query_url.rstrip('/')}/api/v1/query"
    try:
        async with httpx.AsyncClient(timeout=15.0) as client:
            resp = await client.get(url, params={"query": promql})
            resp.raise_for_status()
            payload = resp.json()
        elapsed = round(time.perf_counter() - t0, 3)
        results = payload.get("data", {}).get("result", [])
        summary = f"命中 {len(results)} 条时间序列: {str(results[:5])[:800]}"
        item = EvidenceItem(
            toolset_name="zhuyin",
            tool_name="vm_query_instant",
            description=desc,
            result=EvidenceResult(
                status="success", elapsed_seconds=elapsed, params={"query": promql}, summary=summary
            ),
        )
        return summary, item
    except Exception as exc:
        elapsed = round(time.perf_counter() - t0, 3)
        item = EvidenceItem(
            toolset_name="zhuyin",
            tool_name="vm_query_instant",
            description=desc,
            result=EvidenceResult(
                status="error", elapsed_seconds=elapsed, params={"query": promql}, summary=str(exc)
            ),
        )
        return f"[查询失败] {exc}", item
