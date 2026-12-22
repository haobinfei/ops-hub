"""调查执行运行时：checkpoint 续跑、幂等返回、并发锁与 TTL 清理。

设计（ADR 0004 / issue #2）：
- 正式引擎为 multi_agent 时，`rcad` 用 finding id 作 `request_id`；这里拿
  `request_id` 当 LangGraph 的 `thread_id`。
- 有 checkpoint 且 `next` 非空 → 续跑（`ainvoke(None)`），已完成节点不重跑；
  若 checkpoint 超过 `resume_window_minutes` 或 `graph_version` 不匹配 → 删掉
  旧 thread 从头跑。
- thread 已完成 → 直接返回缓存结果（幂等，不重复扣模型额度）。
- 同一 thread 并发请求用 PG advisory xact lock 互斥；拿不到锁返回 409。
- checkpoint 不做主动删除接口，按 `checkpoint_ttl_hours` 定时清理（读
  `rca_runtime_config`，页面可配）。
- 没有 DATABASE_URL 时降级为旧的「无 checkpoint、无锁、不可续跑」路径，
  方便本地/单测；生产由 helm 注入 DATABASE_URL。
"""

from __future__ import annotations

import asyncio
import logging
import time
from contextlib import asynccontextmanager, suppress
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import Any, Awaitable, Callable

from langgraph.checkpoint.postgres.aio import AsyncPostgresSaver
from langgraph.checkpoint.serde.jsonplus import JsonPlusSerializer

from app.config import settings
from app.graph.workflow import GRAPH_VERSION, build_rca_graph
from app.schemas.contract import (
    AgentTrace,
    CandidateCause,
    EvidenceItem,
    EvidenceResult,
    InvestigateMeta,
    InvestigateRequest,
    InvestigateResponse,
    RemediationAction,
    RemediationPlan,
    StructuredAnalysis,
)

logger = logging.getLogger("rca-agent")

# 与 internal/rca/runtime_config.go 的默认值一致；读库失败/无库时使用
DEFAULT_RESUME_WINDOW_MINUTES = 30
DEFAULT_CHECKPOINT_TTL_HOURS = 24

# checkpoint 序列化白名单：state 里有 pydantic 模型，LangGraph 新版本默认会拦截
# 未注册类型；显式列出来，别等版本升级后续跑静默失效。
_ALLOWED_MODELS = [
    InvestigateRequest,
    InvestigateMeta,
    CandidateCause,
    StructuredAnalysis,
    EvidenceResult,
    EvidenceItem,
    RemediationAction,
    RemediationPlan,
    AgentTrace,
]


class InvestigationBusy(RuntimeError):
    """同一 thread 正在执行中（并发请求被 advisory lock 拒绝）。"""


@dataclass
class RuntimeConfig:
    resume_window_minutes: int = DEFAULT_RESUME_WINDOW_MINUTES
    checkpoint_ttl_hours: int = DEFAULT_CHECKPOINT_TTL_HOURS


def build_serde() -> JsonPlusSerializer:
    return JsonPlusSerializer(allowed_msgpack_modules=_ALLOWED_MODELS)


def fresh_input(req: InvestigateRequest) -> dict[str, Any]:
    """新调查的初始 state。`graph_version` 用于续跑时识别过期的旧图状态。"""
    return {
        "request": req,
        "review_round": 0,
        "graph_version": GRAPH_VERSION,
        "started_at": time.time(),
    }


def response_from_state(state: dict[str, Any], fallback_duration_ms: int = 0) -> InvestigateResponse:
    """把最终 state 还原成对外响应（首次返回与幂等重放共用，保证两次一致）。"""
    analysis = state.get("analysis")
    if not isinstance(analysis, StructuredAnalysis):
        analysis = StructuredAnalysis.model_validate(
            analysis
            or {
                "conclusion": "分析服务执行异常，未能得出结论",
                "candidates": [],
                "verdict": "data_missing",
                "history_consistency": "none",
                "verify_first": "请人工检查监控与日志",
            }
        )
    remediation = state.get("remediation")
    if isinstance(remediation, dict):
        remediation = RemediationPlan.model_validate(remediation)
    return InvestigateResponse(
        status="completed",
        analysis=analysis,
        evidence=list(state.get("evidence", []) or []),
        remediation=remediation,
        agent_trace=AgentTrace(
            agents_invoked=list(state.get("agents_invoked", []) or []),
            review_rounds=int(state.get("review_round", 1) or 1),
            total_tokens=int(state.get("tokens_used", 0) or 0),
            duration_ms=int(state.get("duration_ms") or fallback_duration_ms),
        ),
    )


def checkpoint_expired(created_at: Any, window_minutes: int) -> bool:
    """checkpoint 的最后写入时间是否已超过续跑窗口。

    解析失败按「过期」处理：宁可从头重跑，也不拿时间不明的旧状态续跑。
    """
    if window_minutes <= 0:
        return True
    if created_at is None:
        return True
    try:
        if isinstance(created_at, datetime):
            ts = created_at
            if ts.tzinfo is None:
                ts = ts.replace(tzinfo=timezone.utc)
        else:
            ts = datetime.fromisoformat(str(created_at).replace("Z", "+00:00"))
            if ts.tzinfo is None:
                ts = ts.replace(tzinfo=timezone.utc)
    except Exception:
        return True
    age = (datetime.now(timezone.utc) - ts).total_seconds()
    return age > window_minutes * 60


class InvestigationRuntime:
    """进程内单例：持有 checkpointer、图、DB 池与清理任务。"""

    def __init__(
        self,
        database_url: str = "",
        schema: str = "rca_agent",
        *,
        workflow: Any | None = None,
        saver: Any | None = None,
        lock_factory: Callable[[str], Any] | None = None,
        runtime_config_loader: Callable[[], Awaitable[RuntimeConfig]] | None = None,
    ) -> None:
        self.database_url = database_url
        self.schema = schema
        self.pool: Any | None = None
        self.saver: Any | None = saver
        self.workflow = workflow if workflow is not None else build_rca_graph(None)
        self._lock_factory = lock_factory or self._pg_lock
        self._runtime_config_loader = runtime_config_loader
        self._cleanup_task: asyncio.Task | None = None
        self._configured = workflow is not None and saver is not None

    # ------------------------------------------------------------------ 生命周期
    async def start(self) -> None:
        if self._configured:
            return
        if not self.database_url:
            logger.warning(
                "DATABASE_URL 未配置：checkpoint 续跑/幂等/并发锁全部关闭（仅本地/单测可接受）"
            )
            return
        from psycopg_pool import AsyncConnectionPool

        async def configure(conn):
            await conn.execute(f'SET search_path TO "{self.schema}", public')

        self.pool = AsyncConnectionPool(
            self.database_url,
            min_size=1,
            max_size=16,
            open=False,
            kwargs={"autocommit": True, "prepare_threshold": 0},
            configure=configure,
        )
        await self.pool.open()
        # 防御性建 schema/跟踪表：迁移 0065 已建 schema；这里幂等兜底，
        # 即使只起了 rca-agent 单进程也能跑（DDL 需要建表权限）。
        async with self.pool.connection() as conn:
            await conn.execute(f'CREATE SCHEMA IF NOT EXISTS "{self.schema}"')
            await conn.execute(
                """
                CREATE TABLE IF NOT EXISTS rca_agent_thread (
                    thread_id   text PRIMARY KEY,
                    updated_at  timestamptz NOT NULL DEFAULT now()
                )
                """
            )
        self.saver = AsyncPostgresSaver(self.pool, serde=build_serde())
        await self.saver.setup()
        self.workflow = build_rca_graph(self.saver)
        # 启动先清一遍过期 checkpoint，再按周期跑
        self._cleanup_task = asyncio.create_task(self._cleanup_loop())

    async def stop(self) -> None:
        if self._cleanup_task is not None:
            self._cleanup_task.cancel()
            with suppress(asyncio.CancelledError):
                await self._cleanup_task
            self._cleanup_task = None
        if self.pool is not None:
            await self.pool.close()
            self.pool = None

    # ------------------------------------------------------------------ 配置/锁
    async def read_runtime_config(self) -> RuntimeConfig:
        if self._runtime_config_loader is not None:
            return await self._runtime_config_loader()
        cfg = RuntimeConfig()
        if self.pool is None:
            return cfg
        try:
            async with self.pool.connection() as conn:
                cur = await conn.execute(
                    "SELECT resume_window_minutes, checkpoint_ttl_hours "
                    "FROM rca_runtime_config WHERE id = 1"
                )
                row = await cur.fetchone()
            if row:
                cfg.resume_window_minutes = int(row[0]) if row[0] else DEFAULT_RESUME_WINDOW_MINUTES
                cfg.checkpoint_ttl_hours = int(row[1]) if row[1] else DEFAULT_CHECKPOINT_TTL_HOURS
        except Exception:
            logger.warning("读取 rca_runtime_config 失败，使用默认值", exc_info=True)
        return cfg

    @asynccontextmanager
    async def _pg_lock(self, thread_id: str):
        if self.pool is None:
            yield True
            return
        async with self.pool.connection() as conn:
            # 事务级 advisory lock：连接归还/事务结束自动释放，不怕忘记解锁
            async with conn.transaction():
                cur = await conn.execute(
                    "SELECT pg_try_advisory_xact_lock(hashtext(%s))", (thread_id,)
                )
                row = await cur.fetchone()
                yield bool(row and row[0])

    async def _touch_thread(self, thread_id: str) -> None:
        if self.pool is None:
            return
        try:
            async with self.pool.connection() as conn:
                await conn.execute(
                    """
                    INSERT INTO rca_agent_thread (thread_id, updated_at)
                    VALUES (%s, now())
                    ON CONFLICT (thread_id) DO UPDATE SET updated_at = now()
                    """,
                    (thread_id,),
                )
        except Exception:
            logger.warning("更新 rca_agent_thread 时间失败 thread_id=%s", thread_id, exc_info=True)

    # ------------------------------------------------------------------ 调查主路径
    async def investigate(self, req: InvestigateRequest) -> InvestigateResponse:
        t0 = time.perf_counter()
        if self.saver is None:
            # 无 checkpoint 能力：保持旧行为（不能续跑/幂等）
            final_state = await asyncio.wait_for(
                self.workflow.ainvoke(fresh_input(req)), timeout=req.timeout_seconds
            )
            return response_from_state(
                final_state, fallback_duration_ms=int((time.perf_counter() - t0) * 1000)
            )

        thread_id = req.request_id
        config = {"configurable": {"thread_id": thread_id}}
        async with self._lock_factory(thread_id) as acquired:
            if not acquired:
                raise InvestigationBusy(thread_id)

            cfg = await self.read_runtime_config()
            snapshot = await self.workflow.aget_state(config)
            has_state = snapshot.created_at is not None and bool(snapshot.values)

            if has_state and not snapshot.next:
                logger.info("调查已完成，返回缓存结果 request_id=%s", thread_id)
                await self._touch_thread(thread_id)
                return response_from_state(snapshot.values)

            resume = False
            if has_state and snapshot.next:
                expired = checkpoint_expired(snapshot.created_at, cfg.resume_window_minutes)
                version_mismatch = str(snapshot.values.get("graph_version", "")) != GRAPH_VERSION
                if expired or version_mismatch:
                    logger.info(
                        "丢弃旧 checkpoint 从头重跑 request_id=%s expired=%s version_mismatch=%s",
                        thread_id,
                        expired,
                        version_mismatch,
                    )
                    await self.saver.adelete_thread(thread_id)
                else:
                    resume = True
                    logger.info(
                        "断点续跑 request_id=%s next=%s", thread_id, ",".join(snapshot.next)
                    )

            if resume:
                final_state = await asyncio.wait_for(
                    self.workflow.ainvoke(None, config), timeout=req.timeout_seconds
                )
            else:
                final_state = await asyncio.wait_for(
                    self.workflow.ainvoke(fresh_input(req), config), timeout=req.timeout_seconds
                )
            await self._touch_thread(thread_id)
            return response_from_state(
                final_state, fallback_duration_ms=int((time.perf_counter() - t0) * 1000)
            )

    # ------------------------------------------------------------------ TTL 清理
    async def _cleanup_loop(self) -> None:
        while True:
            try:
                deleted = await self.cleanup_expired()
                if deleted:
                    logger.info("checkpoint TTL 清理：删除 %d 个过期 thread", deleted)
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("checkpoint TTL 清理失败")
            await asyncio.sleep(max(30, settings.checkpoint_cleanup_interval_seconds))

    async def cleanup_expired(self) -> int:
        """删除超过 TTL 的 thread（checkpoints/blobs/writes 一并删）。

        过期判断用自有跟踪表 `rca_agent_thread.updated_at`（每次 investigate 刷新），
        不去解析 LangGraph 内部 checkpoint 表结构，升级插件不炸。
        """
        if self.pool is None or self.saver is None:
            return 0
        cfg = await self.read_runtime_config()
        ttl_hours = max(1, int(cfg.checkpoint_ttl_hours))
        async with self.pool.connection() as conn:
            cur = await conn.execute(
                """
                DELETE FROM rca_agent_thread
                WHERE updated_at < now() - make_interval(hours => %s)
                RETURNING thread_id
                """,
                (ttl_hours,),
            )
            rows = await cur.fetchall()
        deleted = 0
        for (thread_id,) in rows:
            try:
                await self.saver.adelete_thread(thread_id)
                deleted += 1
            except Exception:
                logger.warning("删除过期 checkpoint 失败 thread_id=%s", thread_id, exc_info=True)
        return deleted
