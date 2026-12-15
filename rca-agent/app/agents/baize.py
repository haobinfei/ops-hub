"""白泽 (baize) —— 分诊调度官：辨明故障域，给烛阴/谛听/后土派发精准调查任务。"""

from pydantic import BaseModel, Field

from app.llm.client import complete_structured
from app.schemas.state import InvestigateState, TriagePlan

SYSTEM_PROMPT = """你是运维根因分析系统的分诊调度官「白泽」。
阅读输入的工单事实包（含异常起点、关联告警、拓扑预查、FaultTree 上游告警），输出 JSON 调查派单计划：
{
  "fault_domain": "app | middleware | infra | network | upstream_cascade",
  "hypothesis": "一句话初步假设",
  "dispatch_zhuyin": true,
  "dispatch_diting": true,
  "dispatch_houtu": true,
  "zhuyin_tasks": ["给指标侦探烛阴的 PromQL 方向（最多2条）"],
  "diting_tasks": ["给日志侦探谛听的 LogQL 方向（最多2条）"],
  "houtu_tasks": ["给基建侦探后土的拓扑/变更核查方向（最多2条）"]
}
只输出 JSON，不要有多余说明。"""


class _BaizeOutput(BaseModel):
    fault_domain: str = "app"
    hypothesis: str = ""
    dispatch_zhuyin: bool = True
    dispatch_diting: bool = True
    dispatch_houtu: bool = True
    zhuyin_tasks: list[str] = Field(default_factory=list)
    diting_tasks: list[str] = Field(default_factory=list)
    houtu_tasks: list[str] = Field(default_factory=list)


async def run_baize(state: InvestigateState) -> dict:
    req = state["request"]
    feedback = state.get("review_feedback", "")
    user_prompt = req.ask
    if feedback:
        user_prompt += f"\n\n## 审核官「獬豸」打回补充意见\n{feedback}"

    out, tokens = await complete_structured(SYSTEM_PROMPT, user_prompt, _BaizeOutput, model=req.model or None)
    plan: TriagePlan = {
        "fault_domain": out.fault_domain,
        "hypothesis": out.hypothesis,
        "dispatch_zhuyin": out.dispatch_zhuyin,
        "dispatch_diting": out.dispatch_diting,
        "dispatch_houtu": out.dispatch_houtu,
        "zhuyin_tasks": out.zhuyin_tasks[:2],
        "diting_tasks": out.diting_tasks[:2],
        "houtu_tasks": out.houtu_tasks[:2],
    }
    return {
        "triage": plan,
        "agents_invoked": ["baize"],
        "tokens_used": tokens,
        "findings": [f"[白泽分诊] 故障域={plan['fault_domain']}，初步假设：{plan['hypothesis']}"],
    }
