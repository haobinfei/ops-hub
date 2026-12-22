"""LangGraph 状态机编排：白泽 -> (烛阴 || 谛听 || 后土) -> 獬豸 -> [打回重查 | 神农] -> finalize"""

import time

from langgraph.checkpoint.base import BaseCheckpointSaver
from langgraph.graph import END, START, StateGraph

from app.agents.baize import run_baize
from app.agents.diting import run_diting
from app.agents.houtu import run_houtu
from app.agents.shennong import run_shennong
from app.agents.xiezhi import run_xiezhi
from app.agents.zhuyin import run_zhuyin
from app.schemas.state import InvestigateState

# 图结构/语义版本：改 prompt、加删节点或改 state 形状时递增。
# 断点续跑前比对 state["graph_version"]，不匹配就丢弃旧 checkpoint 从头跑。
GRAPH_VERSION = "1"


def _route_after_xiezhi(state: InvestigateState) -> str:
    """獬豸裁决后的路由：证据不足则打回白泽补查，通过则交给神农评估自愈。"""
    if not state.get("review_passed", True):
        return "baize"
    return "shennong"


def run_finalize(state: InvestigateState) -> dict:
    """收尾节点：把耗时写进 state，完成后的 checkpoint 才能幂等重放同一份 trace。"""
    started = state.get("started_at") or time.time()
    return {"duration_ms": max(0, int((time.time() - started) * 1000))}


def build_rca_graph(checkpointer: BaseCheckpointSaver | None = None):
    graph = StateGraph(InvestigateState)

    graph.add_node("baize", run_baize)
    graph.add_node("zhuyin", run_zhuyin)
    graph.add_node("diting", run_diting)
    graph.add_node("houtu", run_houtu)
    graph.add_node("xiezhi", run_xiezhi)
    graph.add_node("shennong", run_shennong)
    graph.add_node("finalize", run_finalize)

    # 1. 白泽分诊后，并行派发烛阴、谛听、后土三路取证
    graph.add_edge(START, "baize")
    graph.add_edge("baize", "zhuyin")
    graph.add_edge("baize", "diting")
    graph.add_edge("baize", "houtu")

    # 2. 三路取证结果全部汇聚到獬豸进行铁面审核
    graph.add_edge(["zhuyin", "diting", "houtu"], "xiezhi")

    # 3. 獬豸打回重查或放行给神农开方
    graph.add_conditional_edges(
        "xiezhi",
        _route_after_xiezhi,
        {
            "baize": "baize",
            "shennong": "shennong",
        },
    )
    graph.add_edge("shennong", "finalize")
    graph.add_edge("finalize", END)

    return graph.compile(checkpointer=checkpointer)


# 无 checkpointer 的内存图（测试/无 DATABASE_URL 的本地降级用）
rca_workflow = build_rca_graph()
