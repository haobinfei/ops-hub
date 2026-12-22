"""FastAPI 服务入口：提供 /healthz、/v1/investigate 与 /v1/verify。"""

import asyncio
import logging
import time
from contextlib import asynccontextmanager

from fastapi import Depends, FastAPI, Header, HTTPException

from app.agents.siming import run_siming
from app.config import settings
from app.runtime import InvestigationBusy, InvestigationRuntime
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


@asynccontextmanager
async def lifespan(app: FastAPI):
    """进程生命周期：连上 DB/checkpointer 就开续跑，连不上就降级为无 checkpoint。"""
    rt = InvestigationRuntime(settings.database_url, settings.checkpoint_schema)
    await rt.start()
    app.state.runtime = rt
    try:
        yield
    finally:
        await rt.stop()


app = FastAPI(title="ops-rca-agent", version="0.2.0", lifespan=lifespan)


def _runtime() -> InvestigationRuntime:
    """没走 lifespan（比如测试里直接 import app）时的兜底实例。"""
    rt = getattr(app.state, "runtime", None)
    if rt is None:
        rt = InvestigationRuntime()
        app.state.runtime = rt
    return rt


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
        return await _runtime().investigate(req)
    except InvestigationBusy:
        logger.info("同一调查正在执行中 request_id=%s", req.request_id)
        raise HTTPException(status_code=409, detail="该调查正在执行中")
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
            error=str(exc) or exc.__class__.__name__,
        )


@app.post("/v1/verify", response_model=VerifyResponse, dependencies=[Depends(verify_token)])
async def verify_remediation(req: VerifyRequest) -> VerifyResponse:
    if req.wait_seconds > 0:
        await asyncio.sleep(req.wait_seconds)
    return await run_siming(req)
