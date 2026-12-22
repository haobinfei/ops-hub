"""神农 (shennong) —— 自愈开方师：仅对 real_incident 生成带前置检查与回滚的修复提案。"""

from app.config import settings
from app.llm.client import complete_structured
from app.schemas.contract import RemediationPlan
from app.schemas.state import InvestigateState

SYSTEM_PROMPT = """你是故障自愈规划师「神农」。仅当确认是真实故障（real_incident）时，从标准动作白名单中开出修复处方。
只输出 JSON：
{
  "eligible": true,
  "risk_level": "low | medium | high",
  "requires_approval": true,
  "summary": "一句话说明修复目标",
  "actions": [
    {
      "step": 1,
      "executor": "host_agent | tfrun | k8s_api",
      "action": "restart_unhealthy_pod | host_clean_disk_logs | service_drain_instance | scale_deployment_replicas | rollback_last_release",
      "target": "具体目标资产",
      "params": {},
      "precheck": "执行前必须满足的安全前置条件",
      "rollback": "若验收指标未恢复时的回滚步骤"
    }
  ]
}

安全铁律：
- 严禁编造动作名，action 必须在上述 5 个枚举内；
- 涉及扩缩容、摘流、版本回滚一律设为 medium/high 且 requires_approval=true；
- 若无把握或属于底层硬件/数据库故障，设 eligible=false、actions=[]。"""


async def run_shennong(state: InvestigateState) -> dict:
    req = state["request"]
    analysis = state.get("analysis")

    # 非真实故障（threshold / data_missing）或未开启自愈规划时直接跳过
    if (
        not settings.enable_remediation
        or not req.meta.enable_remediation
        or analysis is None
        or analysis.verdict != "real_incident"
    ):
        return {"remediation": None}

    user_prompt = (
        f"## 獬豸裁决结论\n{analysis.model_dump_json(indent=2)}\n\n"
        f"## 原始工单事实（含匹配的排障手册）\n{req.ask[:6000]}"
    )
    try:
        plan, tokens = await complete_structured(
            SYSTEM_PROMPT, user_prompt, RemediationPlan, model=req.model or None
        )
    except Exception:
        # 自愈提案是尽力而为：模型给出了合法根因结论，只是开方格式没通过校验时，
        # 应该交回「无提案」而不是把整次调查标成失败、丢掉刚裁定的结论。
        import logging
        logging.getLogger("rca-agent").exception("神农自愈提案生成/校验失败，按无提案处理")
        return {"remediation": None, "agents_invoked": ["shennong"]}
    # 服务端未开启全自动白名单时，强制要求人工审批
    if not (settings.auto_heal_allowed and req.meta.auto_heal_allowed and plan.risk_level == "low"):
        plan.requires_approval = True

    return {
        "remediation": plan,
        "agents_invoked": ["shennong"],
        "tokens_used": tokens,
    }
