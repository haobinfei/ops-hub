"""LangGraph 全局编排状态定义。"""

from operator import add
from typing import Annotated, TypedDict

from app.schemas.contract import (
    EvidenceItem,
    InvestigateRequest,
    RemediationPlan,
    StructuredAnalysis,
)


class TriagePlan(TypedDict):
    fault_domain: str                  # app | middleware | infra | network | upstream_cascade
    hypothesis: str                    # 初步假设
    dispatch_zhuyin: bool              # 是否派发烛阴（指标）
    dispatch_diting: bool              # 是否派发谛听（日志）
    dispatch_houtu: bool               # 是否派发后土（基建/变更）
    zhuyin_tasks: list[str]            # 给烛阴的具体查数任务
    diting_tasks: list[str]            # 给谛听的具体查日志任务
    houtu_tasks: list[str]             # 给后土的具体查变更/拓扑任务


class InvestigateState(TypedDict, total=False):
    request: InvestigateRequest
    triage: TriagePlan

    # 并行节点（烛阴/谛听/后土）通过 operator.add 自动归并发现与证据
    findings: Annotated[list[str], add]
    evidence: Annotated[list[EvidenceItem], add]
    agents_invoked: Annotated[list[str], add]
    tokens_used: Annotated[int, add]

    # 獬豸审核状态
    review_round: int
    review_passed: bool
    review_feedback: str
    analysis: StructuredAnalysis

    # 神农自愈方案
    remediation: RemediationPlan | None

    # 图结构版本：改 prompt/节点后递增；恢复旧 checkpoint 时版本不匹配就丢弃重跑
    graph_version: str
    # 首次开始时间（epoch 秒），finalize 节点据此算 duration_ms 并写入 state
    started_at: float
    duration_ms: int
