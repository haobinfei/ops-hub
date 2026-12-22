"""后土 (houtu) 专用：事实包里的故障树/拓扑上下文归档。

历史实现调 `/api/tickets/{id}/fault-tree`：该路径不存在，真实接口 `/api/v1/fault-tree`
要用户会话鉴权（X-Agent-Token 不放行）→ 恒 404，纯噪声证据。故障树/上游链与拓扑线索
已由 rcad 在 fact pack（request.ask）里拼好随请求带来，这里不再发 HTTP，只把上下文
归档成一条成功的证据条目。
"""

from app.schemas.contract import EvidenceItem, EvidenceResult


def fact_pack_evidence(ticket_id: str) -> tuple[str, EvidenceItem]:
    summary = "故障树/拓扑上下文已随 rcad 事实包携带（不再单独拉取拓扑接口）"
    item = EvidenceItem(
        toolset_name="houtu",
        tool_name="fact_pack_context",
        description="从事实包归档故障树与上游链线索",
        result=EvidenceResult(
            status="success",
            elapsed_seconds=0.0,
            params={"ticket_id": ticket_id},
            summary=summary,
        ),
    )
    return summary, item
