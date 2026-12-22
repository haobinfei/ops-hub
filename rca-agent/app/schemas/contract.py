"""rcad <-> rca-agent 通信契约定义（严格对齐 ops-hub internal/rca）。"""

from typing import Any, Literal
from pydantic import BaseModel, Field


# ---------------------------------------------------------------------------
# 1. 根因分析契约（POST /v1/investigate）
# ---------------------------------------------------------------------------

class InvestigateMeta(BaseModel):
    ticket_id: str = ""
    severity: str = "S2"
    team: str = ""
    window: str = ""
    trigger: Literal["auto", "manual"] = "auto"
    rerun_reason: str = ""
    enable_remediation: bool = True
    auto_heal_allowed: bool = False


class InvestigateRequest(BaseModel):
    request_id: str = Field(..., description="对应 ops-hub 的 rca_finding.id")
    ticket_id: str = Field(..., description="对应 core_tickets.id")
    model: str = Field(default="", description="可选覆盖模型名，留空走服务端 DEFAULT_MODEL")
    timeout_seconds: int = Field(default=180, ge=10, le=600)
    ask: str = Field(..., description="rcad.buildAsk 拼装的完整事实包")
    system_prompt: str = Field(default="", description="可选附加收口约束")
    meta: InvestigateMeta = Field(default_factory=InvestigateMeta)


class CandidateCause(BaseModel):
    # max_length 放宽到模型正常输出不会撞到的量级：这些是展示文本，
    # 长度超一点不该让整次调查失败（xiezhi 侧还有归一化截断）
    cause: str = Field(default="", max_length=400, description="候选根因（区分机制与现象）")
    evidence: str = Field(default="", max_length=4000, description="支撑证据（含具体指标名/数值/时间窗）")
    verify: str = Field(default="", max_length=400, description="如何排除或验证")


class StructuredAnalysis(BaseModel):
    """与 internal/rca/holmes.go 的 structuredAnalysis 100% 字段对齐。"""
    conclusion: str = Field(..., max_length=240, description="一句话结论，≤40字为佳")
    candidates: list[CandidateCause] = Field(default_factory=list)
    verdict: Literal["real_incident", "threshold", "data_missing"] = "data_missing"
    history_consistency: Literal["match", "conflict", "none"] = "none"
    verify_first: str = Field(default="", max_length=240)


class EvidenceResult(BaseModel):
    status: Literal["success", "error", "timeout"] = "success"
    elapsed_seconds: float = 0.0
    params: dict[str, Any] = Field(default_factory=dict)
    summary: str = Field(default="", description="截断后的结果摘要，供复盘查看")


class EvidenceItem(BaseModel):
    """对齐 internal/rca/rca.go Finding.EvidenceRows() 的结构。"""
    toolset_name: str = Field(..., description="数据源/神祇域，如 zhuyin/diting/houtu")
    tool_name: str
    description: str
    result: EvidenceResult = Field(default_factory=EvidenceResult)


# ---------------------------------------------------------------------------
# 2. 自愈提案契约（神农 shennong 产出，交由 ops-hub 闸门审批/执行）
# ---------------------------------------------------------------------------

ExecutorType = Literal["host_agent", "tfrun", "k8s_api"]
RiskLevel = Literal["low", "medium", "high"]

# 严格枚举动作白名单，严禁生成自由 Shell 命令
AllowedActionType = Literal[
    "restart_unhealthy_pod",
    "host_clean_disk_logs",
    "service_drain_instance",
    "scale_deployment_replicas",
    "rollback_last_release",
]


class RemediationAction(BaseModel):
    step: int = Field(..., ge=1)
    executor: ExecutorType
    action: AllowedActionType
    target: str = Field(..., description="目标资产标识，如 namespace/pod 或 host-id")
    params: dict[str, Any] = Field(default_factory=dict)
    precheck: str = Field(..., description="执行前 ops-hub 必须校验的前置条件")
    rollback: str = Field(..., description="验收不通过时的回滚动作说明")


class RemediationPlan(BaseModel):
    eligible: bool = False
    risk_level: RiskLevel = "medium"
    requires_approval: bool = True
    summary: str = ""
    actions: list[RemediationAction] = Field(default_factory=list)


class AgentTrace(BaseModel):
    agents_invoked: list[str] = Field(default_factory=list)
    review_rounds: int = 1
    total_tokens: int = 0
    duration_ms: int = 0


class InvestigateResponse(BaseModel):
    status: Literal["completed", "failed"] = "completed"
    analysis: StructuredAnalysis
    evidence: list[EvidenceItem] = Field(default_factory=list)
    remediation: RemediationPlan | None = None
    agent_trace: AgentTrace = Field(default_factory=AgentTrace)
    error: str = ""


# ---------------------------------------------------------------------------
# 3. 自愈后闭环验收契约（POST /v1/verify，司命 siming 执行）
# ---------------------------------------------------------------------------

class VerifyRequest(BaseModel):
    request_id: str
    ticket_id: str
    finding_id: str
    executed_actions: list[RemediationAction]
    original_ask: str
    wait_seconds: int = Field(default=60, ge=0, le=600)


class VerifyResponse(BaseModel):
    recovered: bool
    decision: Literal["close_ticket", "rollback", "escalate_s1"]
    summary: str
    evidence: list[EvidenceItem] = Field(default_factory=list)
