"""离线回归评测脚本：回放历史工单样本，验证白泽->诸神->獬豸->神农链路。"""

import asyncio
import json
from pathlib import Path

from app.graph.workflow import rca_workflow
from app.schemas.contract import InvestigateMeta, InvestigateRequest


async def main():
    sample_file = Path(__file__).parent / "dataset_sample.jsonl"
    if not sample_file.exists():
        print(f"未找到样本文件: {sample_file}")
        return

    total = 0
    matched = 0
    for line in sample_file.read_text(encoding="utf-8").splitlines():
        if not line.strip():
            continue
        row = json.loads(line)
        req = InvestigateRequest(
            request_id=row["id"],
            ticket_id=row["ticket_id"],
            ask=row["ask"],
            meta=InvestigateMeta(severity=row.get("severity", "S2")),
        )
        res = await rca_workflow.ainvoke({"request": req, "review_round": 0})
        got_verdict = res["analysis"].verdict
        expected = row.get("expected_verdict")
        total += 1
        if expected and got_verdict == expected:
            matched += 1
        print(f"[{row['id']}] expected={expected} got={got_verdict} conclusion={res['analysis'].conclusion}")

    if total:
        print(f"\n评测完成: {matched}/{total} ({matched / total:.1%})")


if __name__ == "__main__":
    asyncio.run(main())
