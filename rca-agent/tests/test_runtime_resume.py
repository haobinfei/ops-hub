"""断点续跑/幂等/降级/并发锁的行为测试（issue #2 接缝 ③）。

用 InMemorySaver + 假 LLM + 假工具跑真实图编排，不依赖数据库与真实模型。
"""

import asyncio
from contextlib import asynccontextmanager

import pytest
from langgraph.checkpoint.memory import InMemorySaver

import app.agents.baize as baize_mod
import app.agents.diting as diting_mod
import app.agents.shennong as shennong_mod
import app.agents.xiezhi as xiezhi_mod
import app.agents.zhuyin as zhuyin_mod
from app.graph.workflow import GRAPH_VERSION, build_rca_graph
from app.runtime import (
    InvestigationBusy,
    InvestigationRuntime,
    RuntimeConfig,
    build_serde,
    checkpoint_expired,
    fresh_input,
)
from app.schemas.contract import (
    CandidateCause,
    EvidenceItem,
    EvidenceResult,
    InvestigateRequest,
    StructuredAnalysis,
)


def _req(rid="r-1"):
    return InvestigateRequest(
        request_id=rid,
        ticket_id="t-1",
        timeout_seconds=60,
        ask="故障事实包：serving QPS 归零，14 个 pod 均 Running。",
        meta={"severity": "S1", "trigger": "manual"},
    )


def _patch_fakes(monkeypatch, counters: dict):
    async def fake_baize(system_prompt, user_prompt, schema, model=None, temperature=0.1):
        counters["baize"] += 1
        return baize_mod._BaizeOutput(
            fault_domain="app",
            hypothesis="流量源停止",
            dispatch_zhuyin=True,
            dispatch_diting=True,
            dispatch_houtu=True,
            zhuyin_tasks=["查 QPS"],
            diting_tasks=["查日志"],
            houtu_tasks=["查拓扑"],
        ), 11

    async def fake_zhuyin(system_prompt, user_prompt, schema, model=None, temperature=0.1):
        counters["zhuyin"] += 1
        return zhuyin_mod._ZhuyinPlan(
            queries=[zhuyin_mod._QueryItem(promql="up", description="存活")]
        ), 12

    async def fake_diting(system_prompt, user_prompt, schema, model=None, temperature=0.1):
        counters["diting"] += 1
        return diting_mod._DitingPlan(
            queries=[diting_mod._LogQueryItem(logql='{namespace="serving"} |~ "error"', description="错误")]
        ), 13

    async def fake_xiezhi(system_prompt, user_prompt, schema, model=None, temperature=0.1):
        counters["xiezhi"] += 1
        if counters.get("fail_xiezhi", 0) > 0:
            counters["fail_xiezhi"] -= 1
            raise RuntimeError("模拟獬豸调用中断")
        return xiezhi_mod._XiezhiDecision(
            passed=True,
            feedback="",
            analysis=StructuredAnalysis(
                conclusion="流量源停止（机制未确认）",
                candidates=[CandidateCause(cause="压测停止", evidence="QPS=0", verify="查压测任务")],
                verdict="data_missing",
                history_consistency="none",
                verify_first="查流量源",
            ),
        ), 14

    async def fake_zhuyin_tool(promql, description=""):
        counters["zhuyin_tool"] += 1
        item = EvidenceItem(
            toolset_name="zhuyin",
            tool_name="vm_query_instant",
            description=description,
            result=EvidenceResult(status="success", params={"query": promql}, summary="命中 1 条"),
        )
        return "命中 1 条", item

    async def fake_diting_tool(logql, limit=30, description="", window_seconds=3600):
        counters["diting_tool"] += 1
        item = EvidenceItem(
            toolset_name="diting",
            tool_name="loki_query_range",
            description=description,
            result=EvidenceResult(
                status="error", params={"query": logql}, summary="应失败的噪声查询（行为测试不关心）"
            ),
        )
        return "[日志查询失败]", item

    async def fake_shennong(system_prompt, user_prompt, schema, model=None, temperature=0.1):
        counters["shennong"] += 1
        return shennong_mod.RemediationPlan(), 5

    monkeypatch.setattr(baize_mod, "complete_structured", fake_baize)
    monkeypatch.setattr(zhuyin_mod, "complete_structured", fake_zhuyin)
    monkeypatch.setattr(diting_mod, "complete_structured", fake_diting)
    monkeypatch.setattr(xiezhi_mod, "complete_structured", fake_xiezhi)
    monkeypatch.setattr(shennong_mod, "complete_structured", fake_shennong)
    monkeypatch.setattr(zhuyin_mod, "query_instant", fake_zhuyin_tool)
    monkeypatch.setattr(diting_mod, "query_logs", fake_diting_tool)


@asynccontextmanager
async def _ok_lock(thread_id):
    yield True


@asynccontextmanager
async def _busy_lock(thread_id):
    yield False


def _make_runtime(lock_factory=_ok_lock, cfg_loader=None):
    saver = InMemorySaver(serde=build_serde())
    wf = build_rca_graph(saver)

    async def default_cfg():
        return RuntimeConfig()

    return InvestigationRuntime(
        workflow=wf,
        saver=saver,
        lock_factory=lock_factory,
        runtime_config_loader=cfg_loader or default_cfg,
    )


def test_resume_skips_finished_nodes(monkeypatch):
    """打到獬豸时中断 → 再次请求从獬豸继续，白泽/三侦探不重跑。"""
    counters = {"baize": 0, "zhuyin": 0, "diting": 0, "xiezhi": 0, "zhuyin_tool": 0, "diting_tool": 0, "fail_xiezhi": 1}
    _patch_fakes(monkeypatch, counters)
    rt = _make_runtime()

    async def scenario():
        with pytest.raises(RuntimeError):
            await rt.investigate(_req())
        assert counters == {
            "baize": 1, "zhuyin": 1, "diting": 1, "xiezhi": 1,
            "zhuyin_tool": 1, "diting_tool": 1, "fail_xiezhi": 0,
        }
        resp = await rt.investigate(_req())
        # 续跑：前三步计数不变，只有獬豸又跑了一次
        assert counters["baize"] == 1
        assert counters["zhuyin"] == 1
        assert counters["diting"] == 1
        assert counters["zhuyin_tool"] == 1
        assert counters["diting_tool"] == 1
        assert counters["xiezhi"] == 2
        assert resp.status == "completed"
        assert resp.analysis.conclusion == "流量源停止（机制未确认）"
        assert resp.agent_trace.total_tokens > 0
        return resp

    resp = asyncio.run(scenario())
    assert "baize" in resp.agent_trace.agents_invoked


def test_completed_thread_is_idempotent(monkeypatch):
    """已完成 thread 重复请求直接返回缓存，不再调模型。"""
    counters = {"baize": 0, "zhuyin": 0, "diting": 0, "xiezhi": 0, "zhuyin_tool": 0, "diting_tool": 0}
    _patch_fakes(monkeypatch, counters)
    rt = _make_runtime()

    async def scenario():
        first = await rt.investigate(_req())
        calls_after_first = dict(counters)
        second = await rt.investigate(_req())
        assert counters == calls_after_first  # 幂等：一次模型/工具都没多调
        assert second.analysis.conclusion == first.analysis.conclusion
        assert second.agent_trace.agents_invoked == first.agent_trace.agents_invoked
        assert second.agent_trace.total_tokens == first.agent_trace.total_tokens
        return second

    asyncio.run(scenario())


def test_expired_checkpoint_restarts_fresh(monkeypatch):
    """checkpoint 超过续跑窗口 → 删旧 thread 从头跑（三步重新计数）。"""
    counters = {"baize": 0, "zhuyin": 0, "diting": 0, "xiezhi": 0, "zhuyin_tool": 0, "diting_tool": 0, "fail_xiezhi": 1}
    _patch_fakes(monkeypatch, counters)
    expired = {"flag": False}

    async def cfg_loader():
        return RuntimeConfig(resume_window_minutes=0 if expired["flag"] else 30)

    rt = _make_runtime(cfg_loader=cfg_loader)

    async def scenario():
        with pytest.raises(RuntimeError):
            await rt.investigate(_req())
        expired["flag"] = True
        resp = await rt.investigate(_req())
        assert resp.status == "completed"
        assert counters["baize"] == 2
        assert counters["zhuyin"] == 2
        assert counters["xiezhi"] == 2

    asyncio.run(scenario())


def test_graph_version_mismatch_restarts_fresh(monkeypatch):
    """旧图版本留下的 checkpoint 不能盲目续跑 → 丢弃重来。"""
    counters = {"baize": 0, "zhuyin": 0, "diting": 0, "xiezhi": 0, "zhuyin_tool": 0, "diting_tool": 0, "fail_xiezhi": 0}
    _patch_fakes(monkeypatch, counters)
    rt = _make_runtime()

    async def scenario():
        # 手工用旧版本号造一个中断在獬豸的 checkpoint
        initial = fresh_input(_req())
        initial["graph_version"] = "0-old"
        counters["fail_xiezhi"] = 1
        with pytest.raises(RuntimeError):
            await rt.workflow.ainvoke(
                initial, {"configurable": {"thread_id": "r-1"}}
            )
        assert counters["baize"] == 1
        resp = await rt.investigate(_req())
        assert resp.status == "completed"
        assert counters["baize"] == 2  # 版本不匹配 → 从头跑，白泽重新调用
        assert counters["xiezhi"] == 2  # 旧图失败 1 次 + 新图成功 1 次

    asyncio.run(scenario())


def test_busy_thread_is_rejected(monkeypatch):
    counters = {"baize": 0, "zhuyin": 0, "diting": 0, "xiezhi": 0, "zhuyin_tool": 0, "diting_tool": 0}
    _patch_fakes(monkeypatch, counters)
    rt = _make_runtime(lock_factory=_busy_lock)

    async def scenario():
        with pytest.raises(InvestigationBusy):
            await rt.investigate(_req())
        assert counters["baize"] == 0

    asyncio.run(scenario())


def test_checkpoint_expired_helper():
    from datetime import datetime, timedelta, timezone

    now = datetime.now(timezone.utc)
    assert checkpoint_expired((now - timedelta(minutes=31)).isoformat(), 30) is True
    assert checkpoint_expired((now - timedelta(minutes=5)).isoformat(), 30) is False
    assert checkpoint_expired(None, 30) is True
    assert checkpoint_expired("not-a-time", 30) is True
    assert checkpoint_expired(now.isoformat(), 0) is True


def test_graph_version_constant_used():
    assert GRAPH_VERSION
