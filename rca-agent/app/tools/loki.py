"""谛听 (diting) 专用：Loki 只读日志检索工具。"""

import re
import time
import httpx

from app.config import settings
from app.schemas.contract import EvidenceItem, EvidenceResult

# 默认查询最近 1 小时；时间窗由工具统一补齐，不靠模型自己写（实测模型会漏，
# Loki 的 query_range 缺 start/end 直接 400）。
DEFAULT_WINDOW_SECONDS = 3600


def normalize_logql(logql: str) -> str:
    """把模型常写错的 `|="" or |=""` 归一化成 Loki 支持的 `or` 过滤器。

    实测 deepseek-v4-flash 会输出 `{ns="serving"} |= "circuit open" or |= "fast fail"`，
    LogQL 里 `or` 后面跟的是模式串而不是再来一个 `|=` → 400。归一化成
    `|= "circuit open" or "fast fail"`（Loki 的 or 过滤器语法）。
    """
    q = logql.strip()
    q = re.sub(r'\s+or\s+\|=\s*"', ' or "', q)
    q = re.sub(r"\s+or\s+\|=\s*'", " or '", q)
    return q


async def query_logs(
    logql: str,
    limit: int = 30,
    description: str = "",
    window_seconds: int = DEFAULT_WINDOW_SECONDS,
) -> tuple[str, EvidenceItem]:
    """执行 LogQL 检索，返回精简错误行摘要与标准 EvidenceItem。"""
    query = normalize_logql(logql)
    desc = description or f"检索日志: {query}"
    if not settings.loki_url:
        item = EvidenceItem(
            toolset_name="diting",
            tool_name="loki_query_range",
            description=desc,
            result=EvidenceResult(status="error", params={"query": query}, summary="LOKI_URL 未配置"),
        )
        return "[跳过] Loki 未配置", item

    t0 = time.perf_counter()
    now_ns = int(time.time() * 1e9)
    start_ns = now_ns - int(window_seconds * 1e9)
    url = f"{settings.loki_url.rstrip('/')}/loki/api/v1/query_range"
    params = {
        "query": query,
        "limit": limit,
        "start": str(start_ns),
        "end": str(now_ns),
    }
    try:
        async with httpx.AsyncClient(timeout=15.0) as client:
            resp = await client.get(url, params=params)
            if resp.status_code >= 400:
                # 把 Loki 的错误正文带出来（只有状态码看不出是语法错还是时间窗错）
                raise RuntimeError(f"HTTP {resp.status_code}: {resp.text[:200]}")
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
                status="success",
                elapsed_seconds=elapsed,
                params={"query": query, "window_seconds": window_seconds},
                summary=summary,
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
                status="error",
                elapsed_seconds=elapsed,
                params={"query": query, "window_seconds": window_seconds},
                summary=str(exc)[:400],
            ),
        )
        return f"[日志查询失败] {exc}", item
