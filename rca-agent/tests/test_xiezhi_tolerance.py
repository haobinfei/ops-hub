"""獬豸输出的容错回归测试（2026-12-22 影子实测抓到）。

deepseek-v4-flash 会把 StructuredAnalysis 平铺输出（不带 analysis 嵌套），
也会给出超长字段或不在枚举里的 verdict；归一化后应能通过校验而不是让
整次影子调查失败。
"""
from app.agents.xiezhi import _XiezhiDecision


def test_flat_output_is_accepted():
    d = _XiezhiDecision.model_validate({
        "passed": True,
        "conclusion": "QPS 归零，疑似流量源停止（机制未确认）",
        "candidates": [{"cause": "压测停止", "evidence": "06:46 起 QPS=0"}],
        "verdict": "real_incident",
        "history_consistency": "none",
        "verify_first": "确认压测任务状态",
    })
    assert d.passed is True
    assert d.analysis.verdict == "real_incident"
    assert len(d.analysis.candidates) == 1


def test_nested_output_is_accepted():
    d = _XiezhiDecision.model_validate({
        "passed": False,
        "feedback": "缺指标证据",
        "analysis": {"conclusion": "证据不足", "candidates": [], "verdict": "data_missing"},
    })
    assert d.passed is False
    assert d.analysis.conclusion == "证据不足"


def test_overlong_and_invalid_enums_are_normalized():
    d = _XiezhiDecision.model_validate({
        "conclusion": "x" * 300,
        "candidates": [{"cause": "a" * 500, "evidence": "b" * 5000}],
        "verdict": "broken",
        "history_consistency": "weird",
        "verify_first": "c" * 300,
    })
    assert len(d.analysis.conclusion) == 240
    assert d.analysis.verdict == "data_missing"
    assert d.analysis.history_consistency == "none"
    assert d.analysis.candidates[0].verify == ""
