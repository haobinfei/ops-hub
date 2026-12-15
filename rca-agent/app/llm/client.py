"""基于 LiteLLM 的统一模型调用封装：解决 DeepSeek 方言漂移与强 JSON 校验。"""

import json
import logging
import re
from typing import TypeVar

import litellm
from pydantic import BaseModel, ValidationError

from app.config import settings

logger = logging.getLogger(__name__)
T = TypeVar("T", bound=BaseModel)

# 屏蔽 litellm 冗余日志
litellm.suppress_debug_info = True

_DSML_MARKERS = ("<｜DSML｜", "<|DSML|", "<function_calls>", "<invoke name=")


def _strip_code_fence(raw: str) -> str:
    text = raw.strip()
    if text.startswith("```"):
        lines = text.splitlines()
        if len(lines) >= 2:
            text = "\n".join(lines[1:])
        if text.endswith("```"):
            text = text[:-3]
    return text.strip()


def _contains_tool_markup(text: str) -> bool:
    return any(m in text for m in _DSML_MARKERS)


async def complete_structured(
    system_prompt: str,
    user_prompt: str,
    schema: type[T],
    model: str | None = None,
    temperature: float = 0.1,
) -> tuple[T, int]:
    """调用大模型并强制解析为 Pydantic 模型，遇到 DSML 方言或校验失败自动重试。"""
    target_model = model or settings.default_model
    messages = [
        {"role": "system", "content": system_prompt},
        {"role": "user", "content": user_prompt},
    ]
    total_tokens = 0
    last_err: Exception | None = None

    for attempt in range(settings.max_retries + 1):
        kwargs: dict = {
            "model": target_model,
            "messages": messages,
            "temperature": temperature,
            "timeout": settings.llm_timeout_seconds,
            "response_format": {"type": "json_object"},
        }
        if settings.litellm_api_base:
            kwargs["api_base"] = settings.litellm_api_base
        if settings.litellm_api_key:
            kwargs["api_key"] = settings.litellm_api_key

        resp = await litellm.acompletion(**kwargs)
        usage = getattr(resp, "usage", None)
        if usage:
            total_tokens += getattr(usage, "total_tokens", 0) or 0

        content = (resp.choices[0].message.content or "").strip()
        if not content or _contains_tool_markup(content):
            last_err = ValueError("模型返回空内容或原生工具调用标记(DSML)")
            logger.warning("LLM 输出异常 (attempt=%d): %s", attempt + 1, last_err)
            continue

        cleaned = _strip_code_fence(content)
        try:
            data = json.loads(cleaned)
            parsed = schema.model_validate(data)
            return parsed, total_tokens
        except (json.JSONDecodeError, ValidationError) as exc:
            last_err = exc
            logger.warning("JSON Schema 校验失败 (attempt=%d): %s", attempt + 1, exc)
            # 把校验错误回喂给模型做自我修正
            messages.append({"role": "assistant", "content": content})
            messages.append(
                {
                    "role": "user",
                    "content": f"输出未通过 JSON Schema 校验：{exc}。请严格按 JSON 结构重新输出，不要包含任何额外文字。",
                }
            )

    raise RuntimeError(f"模型结构化输出失败（重试 {settings.max_retries} 次后）: {last_err}")
