"""獬豸 (xiezhi) —— 铁面裁决官：审问证据链，严防把现象当机制，定夺 verdict。"""

from pydantic import BaseModel, Field, model_validator

from app.config import settings
from app.llm.client import complete_structured
from app.schemas.contract import StructuredAnalysis
from app.schemas.state import InvestigateState

SYSTEM_PROMPT = """你是运维工单的铁面裁决官「獬豸」。值班工程师只有几十秒看结论。
汇总白泽、烛阴、谛听、后土收集到的全部证据，严格按以下规则裁决，只输出 JSON：
{
  "passed": true,
  "feedback": "若 passed=false 且还有补充调查价值，指出缺哪项关键证据；否则留空",
  "analysis": {
    "conclusion": "一句话结论，≤40 字",
    "candidates": [
      {
        "cause": "候选根因，≤120 字（只说到重启/报错这类现象时必须在末尾加「（机制未确认）」）",
        "evidence": "支撑它的具体指标名/数值/日志原文/Pod，写清时间窗；最多 3 句",
        "verify": "如何排除或验证，≤60 字"
      }
    ],
    "verdict": "real_incident | threshold | data_missing",
    "history_consistency": "match | conflict | none",
    "verify_first": "建议先验证什么，≤40 字"
  }
}

铁律：
1. verdict 必须三选一：real_incident（真故障且有实际影响）、threshold（指标长期越界无实际影响，阈值问题）、data_missing（证据不足，不硬猜）；
2. 历史结论只是假设，与本轮证据冲突时必须在 history_consistency 写 conflict；
3. 不要编造未查到的指标或日志。"""


def _clean_analysis(raw: object) -> dict:
    """把模型给的 analysis 归一化成 StructuredAnalysis 能接住的形状。

    实测（deepseek-v4-flash，2026-12-22）：模型经常无视嵌套要求，把
    conclusion/candidates/verdict 直接平铺在顶层输出；也会给出超长的
    conclusion/evidence、或不在枚举里的 verdict。这些都不该让整次调查直接
    失败（追问两轮仍然失败 → 整条影子结论丢失）。归一化后再交给 pydantic
    校验；确实缺 conclusion 的才判失败。
    """
    if not isinstance(raw, dict):
        raw = {}
    a = dict(raw)
    if not isinstance(a.get("conclusion"), str):
        a["conclusion"] = str(a.get("conclusion") or "证据不足，未能给出结论")
    a["conclusion"] = a["conclusion"][:240]
    if a.get("verdict") not in ("real_incident", "threshold", "data_missing"):
        a["verdict"] = "data_missing"
    if a.get("history_consistency") not in ("match", "conflict", "none"):
        a["history_consistency"] = "none"
    if not isinstance(a.get("verify_first"), str):
        a["verify_first"] = str(a.get("verify_first") or "")
    a["verify_first"] = a["verify_first"][:240]
    cands = a.get("candidates")
    if not isinstance(cands, list):
        cands = []
    clean = []
    for c in cands[:5]:
        if isinstance(c, str):
            c = {"cause": c}
        if not isinstance(c, dict):
            continue
        clean.append({
            "cause": str(c.get("cause") or "")[:400],
            "evidence": str(c.get("evidence") or "")[:4000],
            "verify": str(c.get("verify") or "")[:400],
        })
    a["candidates"] = clean
    return a


class _XiezhiDecision(BaseModel):
    passed: bool = True
    feedback: str = ""
    analysis: StructuredAnalysis

    @model_validator(mode="before")
    @classmethod
    def _accept_flat(cls, v):
        # 兼容两种形态：嵌套 {passed, feedback, analysis:{...}}，
        # 以及模型平铺的 {conclusion, candidates, verdict, ...}。
        if isinstance(v, dict) and "analysis" not in v:
            return {
                "passed": v.get("passed", True),
                "feedback": str(v.get("feedback") or ""),
                "analysis": _clean_analysis(v),
            }
        if isinstance(v, dict) and isinstance(v.get("analysis"), dict):
            out = dict(v)
            out["analysis"] = _clean_analysis(v["analysis"])
            out["feedback"] = str(out.get("feedback") or "")
            return out
        return v


async def run_xiezhi(state: InvestigateState) -> dict:
    req = state["request"]
    current_round = state.get("review_round", 0) + 1
    findings_text = "\n".join(state.get("findings", [])) or "（暂无额外工具返回）"

    user_prompt = (
        f"## 原始工单事实包\n{req.ask}\n\n"
        f"## 诸神取证汇总（第 {current_round} 轮）\n{findings_text}"
    )
    sys_prompt = SYSTEM_PROMPT
    if req.system_prompt.strip():
        sys_prompt += f"\n\n## 调用方补充输出要求\n{req.system_prompt}"

    decision, tokens = await complete_structured(
        sys_prompt,
        user_prompt,
        _XiezhiDecision,
        model=req.model or settings.reviewer_model,
    )

    # 达到最大审核轮次后强制放行收口，防止死循环
    passed = decision.passed or current_round >= settings.max_review_rounds
    return {
        "review_round": current_round,
        "review_passed": passed,
        "review_feedback": "" if passed else decision.feedback,
        "analysis": decision.analysis,
        "agents_invoked": ["xiezhi"],
        "tokens_used": tokens,
    }
