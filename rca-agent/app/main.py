"""FastAPI 服务入口：提供 /healthz、/v1/investigate 与 /v1/verify。"""

import asyncio
import logging
import time

from fastapi import Depends, FastAPI, Header, HTTPException

from app.agents.siming import run_siming
from app.config import settings
from app.graph.workflow import rca_workflow
from app.schemas.contract import (
    AgentTrace,
    InvestigateRequest,
    InvestigateResponse,
    StructuredAnalysis,
    VerifyRequest,
    VerifyResponse,
)

logging.basicConfig(
    level=getattr(logging, settings.log_level.upper(), logging.INFO),
    format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
)
logger = logging.getLogger("rca-agent")

app = FastAPI(title="ops-rca-agent", version="0.1.0")


def verify_token(x_agent_token: str = Header(default="")):
    if settings.agent_shared_secret and x_agent_token != settings.agent_shared_secret:
        raise HTTPException(status_code=401, detail="invalid X-Agent-Token")


@app.get("/healthz")
async def healthz():
    return {"ok": True, "pantheon": ["baize", "zhuyin", "diting", "houtu", "xiezhi", "shennong", "siming"]}


@app.post("/v1/investigate", response_model=InvestigateResponse, dependencies=[Depends(verify_token)])
async def investigate(req: InvestigateRequest) -> InvestigateResponse:
    t0 = time.perf_counter()
    logger.info("开始根因分析 request_id=%s ticket_id=%s", req.request_id, req.ticket_id)
    try:
        final_state = await asyncio.wait_for(
            rca_workflow.ainvoke({"request": req, "review_round": 0}),
            timeout=req.timeout_seconds,
        )
        duration_ms = int((time.perf_counter() - t0) * 1000)
        analysis: StructuredAnalysis = final_state["analysis"]
        return InvestigateResponse(
            status="completed",
            analysis=analysis,
            evidence=final_state.get("evidence", []),
            remediation=final_state.get("remediation"),
            agent_trace=AgentTrace(
                agents_invoked=final_state.get("agents_invoked", []),
                review_rounds=final_state.get("review_round", 1),
                total_tokens=final_state.get("tokens_used", 0),
                duration_ms=duration_ms,
            ),
        )
    except Exception as exc:
        duration_ms = int((time.perf_counter() - t0) * 1000)
        logger.exception("根因分析执行失败 request_id=%s", req.request_id)
        return InvestigateResponse(
            status="failed",
            analysis=StructuredAnalysis(
                conclusion="分析服务执行异常，未能得出结论",
                candidates=[],
                verdict="data_missing",
                history_consistency="none",
                verify_first="请人工检查监控与日志",
            ),
            agent_trace=AgentTrace(duration_ms=duration_ms),
            error=str(exc),
        )


@app.post("/v1/verify", response_model=VerifyResponse, dependencies=[Depends(verify_token)])
async def verify_remediation(req: VerifyRequest) -> VerifyResponse:
    if req.wait_seconds > 0:
        await asyncio.sleep(req.wait_seconds)
    return await run_siming(req)
