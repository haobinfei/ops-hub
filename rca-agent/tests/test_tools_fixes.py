"""证据工具修复的回归测试：谛听 LogQL/时间窗、后土不再发 404 请求。"""

import asyncio

import app.agents.houtu as houtu_mod
import app.tools.loki as loki_mod
from app.config import settings
from app.schemas.contract import InvestigateRequest


def test_normalize_logql_fixes_or_operator():
    assert (
        loki_mod.normalize_logql('{namespace="serving"} |= "circuit open" or |= "fast fail"')
        == '{namespace="serving"} |= "circuit open" or "fast fail"'
    )
    # 正常语句原样保留
    q = '{namespace="serving"} |~ "error|exception"'
    assert loki_mod.normalize_logql(q) == q


def test_query_logs_sends_time_window_and_limit(monkeypatch):
    captured = {}

    class FakeResp:
        status_code = 200
        text = "{}"

        def json(self):
            return {"data": {"result": []}}

    class FakeClient:
        def __init__(self, *a, **kw):
            pass

        async def __aenter__(self):
            return self

        async def __aexit__(self, *a):
            return False

        async def get(self, url, params=None):
            captured["url"] = url
            captured["params"] = params
            return FakeResp()

    monkeypatch.setattr(settings, "loki_url", "http://loki.logging.svc:3100")
    monkeypatch.setattr(loki_mod.httpx, "AsyncClient", FakeClient)

    summary, item = asyncio.run(
        loki_mod.query_logs('{namespace="serving"} |= "a" or |= "b"', description="查错误")
    )
    assert item.result.status == "success"
    assert captured["url"].endswith("/loki/api/v1/query_range")
    p = captured["params"]
    assert p["query"] == '{namespace="serving"} |= "a" or "b"'
    assert int(p["start"]) < int(p["end"])
    assert int(p["end"]) - int(p["start"]) == loki_mod.DEFAULT_WINDOW_SECONDS * 10**9
    assert p["limit"] == 30


def test_query_logs_surfaces_loki_error_body(monkeypatch):
    class FakeResp:
        status_code = 400
        text = 'parse error: unexpected token'

    class FakeClient:
        def __init__(self, *a, **kw):
            pass

        async def __aenter__(self):
            return self

        async def __aexit__(self, *a):
            return False

        async def get(self, url, params=None):
            return FakeResp()

    monkeypatch.setattr(settings, "loki_url", "http://loki.logging.svc:3100")
    monkeypatch.setattr(loki_mod.httpx, "AsyncClient", FakeClient)

    summary, item = asyncio.run(loki_mod.query_logs('{namespace="a"} |= "x"'))
    assert item.result.status == "error"
    assert "400" in summary and "parse error" in summary


def test_houtu_archives_fact_pack_without_http():
    req = InvestigateRequest(request_id="r", ticket_id="t-1", ask="事实包")
    update = asyncio.run(
        houtu_mod.run_houtu(
            {
                "request": req,
                "triage": {
                    "dispatch_zhuyin": False,
                    "dispatch_diting": False,
                    "dispatch_houtu": True,
                },
            }
        )
    )
    assert update["agents_invoked"] == ["houtu"]
    assert len(update["evidence"]) == 1
    item = update["evidence"][0]
    assert item.result.status == "success"
    assert item.tool_name == "fact_pack_context"
