"""谛听 (diting) 专用：Loki 只读日志检索工具。"""

import time
import httpx

from app.config import settings
from app.schemas.contract import EvidenceItem, EvidenceResult


async def query_logs(logql: str, limit: int = 30, description: str = "") -> tuple[str, EvidenceItem]:
    """执行 LogQL 检索，返回精简错误行摘要与标准 EvidenceItem。"""
    desc = description or f"检索日志: {logql}"
    if not settings.loki_url:
        item = EvidenceItem(
            toolset_name="diting",
            tool_name="loki_query_range",
            description=desc,
            result=EvidenceResult(status="error", params={"query": logql}, summary="LOKI_URL 未配置"),
        )
        return "[跳过] Loki 未配置", item

    t0 = time.perf_counter()
    url = f"{settings.loki_url.rstrip('/')}/loki/api/v1/query_range"
    try:
        async with httpx.AsyncClient(timeout=15.0) as client:
            resp = await client.get(url, params={"query": logql, "limit": limit})
            resp.raise_for_status()
            payload = resp.json()
        elapsed = round(time.perf_counter() - t0, 3)
        streams = payload.get("data", {}).get("result", [])
        lines: list[str] = []
        for s in streams[:5]:
            for _, line in s.get("values", [])[:5]:
                lines.append(line[:240])
        summary = f"命中 {len(streams)} 个日志流，样本: {' | '.join(lines)[:900]}"
        item = EvidenceItem(
            toolset_name="diting",
            tool_name="loki_query_range",
            description=desc,
            result=EvidenceResult(
                status="success", elapsed_seconds=elapsed, params={"query": logql}, summary=summary
            ),
        )
        return summary, item
    except Exception as exc:
        elapsed = round(time.perf_counter() - t0, 3)
        item = EvidenceItem(
            toolset_name="diting",
            tool_name="loki_query_range",
            description=desc,
            result=EvidenceResult(
                status="error", elapsed_seconds=elapsed, params={"query": logql}, summary=str(exc)
            ),
        )
        return f"[日志查询失败] {exc}", item
