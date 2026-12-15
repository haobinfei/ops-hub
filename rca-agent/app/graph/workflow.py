"""LangGraph 状态机编排：白泽 -> (烛阴 || 谛听 || 后土) -> 獬豸 -> [打回重查 | 神农]。"""

from langgraph.graph import END, START, StateGraph

from app.agents.baize import run_baize
from app.agents.diting import run_diting
from app.agents.houtu import run_houtu
from app.agents.shennong import run_shennong
from app.agents.xiezhi import run_xiezhi
from app.agents.zhuyin import run_zhuyin
from app.schemas.state import InvestigateState


def _route_after_xiezhi(state: InvestigateState) -> str:
    """獬豸裁决后的路由：证据不足则打回白泽补查，通过则交给神农评估自愈。"""
    if not state.get("review_passed", True):
        return "baize"
    return "shennong"


def build_rca_graph():
    graph = StateGraph(InvestigateState)

    graph.add_node("baize", run_baize)
    graph.add_node("zhuyin", run_zhuyin)
    graph.add_node("diting", run_diting)
    graph.add_node("houtu", run_houtu)
    graph.add_node("xiezhi", run_xiezhi)
    graph.add_node("shennong", run_shennong)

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
    graph.add_edge("shennong", END)

    return graph.compile()


rca_workflow = build_rca_graph()
