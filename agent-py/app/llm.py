"""M2.5 LLM 调用封装：结构化输出校验、指数退避重试与备用模型 Fallback。"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import re
from dataclasses import dataclass
from typing import TypeVar

from openai import (
    APIConnectionError,
    APIStatusError,
    APITimeoutError,
    AsyncOpenAI,
    RateLimitError,
)
from pydantic import BaseModel, ValidationError

logger = logging.getLogger(__name__)

T = TypeVar("T", bound=BaseModel)

_CODE_FENCE_RE = re.compile(r"^```(?:json)?\s*|\s*```$", re.IGNORECASE)


class LLMError(RuntimeError):
    """LLM 调用最终失败。"""


@dataclass
class LLMResult:
    data: BaseModel
    model: str
    input_tokens: int = 0
    output_tokens: int = 0


def _strip_fences(text: str) -> str:
    text = text.strip()
    if text.startswith("```"):
        text = _CODE_FENCE_RE.sub("", text).strip()
    return text


def _is_retryable(exc: Exception) -> bool:
    if isinstance(exc, (RateLimitError, APITimeoutError, APIConnectionError)):
        return True
    status = getattr(exc, "status_code", None)
    if isinstance(exc, APIStatusError):
        status = exc.status_code
    return status in (429, 500, 502, 503, 504)


class LLMClient:
    """OpenAI 兼容协议客户端，带重试、格式修复与备用模型 Fallback。"""

    def __init__(
        self,
        api_key: str,
        base_url: str = "https://api.deepseek.com/v1",
        model: str = "deepseek-chat",
        fallback_model: str | None = None,
        timeout: float = 60.0,
        max_retries: int = 3,
        backoff_base: float = 0.5,
        client: AsyncOpenAI | None = None,
    ) -> None:
        self.model = model
        self.fallback_model = fallback_model
        self.max_retries = max(1, max_retries)
        self.backoff_base = backoff_base
        self.reasoning_effort = os.environ.get("LLM_REASONING_EFFORT") or None
        self.client = client or AsyncOpenAI(api_key=api_key, base_url=base_url, timeout=timeout, max_retries=0)

    @classmethod
    def from_env(
        cls,
        max_retries: int | None = None,
        timeout: float | None = None,
    ) -> "LLMClient":
        api_key = os.environ.get("LLM_API_KEY", "")
        if not api_key:
            raise LLMError("未设置 LLM_API_KEY")
        return cls(
            api_key=api_key,
            base_url=os.environ.get("LLM_BASE_URL", "https://api.deepseek.com/v1"),
            model=os.environ.get("LLM_MODEL", "deepseek-chat"),
            fallback_model=os.environ.get("LLM_FALLBACK_MODEL") or None,
            timeout=timeout if timeout is not None else float(os.environ.get("LLM_TIMEOUT_SECONDS", "60")),
            max_retries=max_retries if max_retries is not None else int(os.environ.get("LLM_MAX_RETRIES", "3")),
        )

    async def _chat_with_retry(self, model: str, messages: list[dict[str, str]], temperature: float):
        last_exc: Exception | None = None
        for attempt in range(self.max_retries):
            try:
                kwargs = {
                    "model": model,
                    "messages": messages,
                    "temperature": temperature,
                    "response_format": {"type": "json_object"},
                }
                if self.reasoning_effort:
                    kwargs["reasoning_effort"] = self.reasoning_effort
                return await self.client.chat.completions.create(**kwargs)
            except Exception as exc:  # noqa: BLE001
                last_exc = exc
                if not _is_retryable(exc) or attempt == self.max_retries - 1:
                    raise
                delay = self.backoff_base * (2 ** attempt)
                logger.warning(
                    "LLM 调用失败，%.2fs 后重试（model=%s attempt=%d/%d）：%s",
                    delay, model, attempt + 1, self.max_retries, exc,
                )
                await asyncio.sleep(delay)
        raise LLMError(f"LLM 调用失败：{last_exc}")

    async def _call_model(
        self,
        model: str,
        system_prompt: str,
        user_prompt: str,
        schema: type[T],
        temperature: float,
    ) -> LLMResult:
        messages: list[dict[str, str]] = [
            {"role": "system", "content": system_prompt},
            {"role": "user", "content": user_prompt},
        ]
        resp = await self._chat_with_retry(model, messages, temperature)
        input_tokens = getattr(resp.usage, "prompt_tokens", 0) or 0
        output_tokens = getattr(resp.usage, "completion_tokens", 0) or 0
        content = resp.choices[0].message.content or ""

        try:
            data = schema.model_validate_json(_strip_fences(content))
        except ValidationError as exc:
            # 解析/校验失败：附带校验错误自动触发 1 次格式修复重试
            logger.warning("LLM 输出校验失败，触发格式修复重试：%s", exc)
            repair_messages = [
                *messages,
                {"role": "assistant", "content": content},
                {
                    "role": "user",
                    "content": (
                        f"上次输出未通过 JSON Schema 校验：{exc}\n"
                        "请只返回符合该 schema 的合法 JSON 对象，不要包含 markdown 代码块或额外解释。"
                    ),
                },
            ]
            resp2 = await self._chat_with_retry(model, repair_messages, temperature)
            input_tokens += getattr(resp2.usage, "prompt_tokens", 0) or 0
            output_tokens += getattr(resp2.usage, "completion_tokens", 0) or 0
            content2 = resp2.choices[0].message.content or ""
            try:
                data = schema.model_validate_json(_strip_fences(content2))
            except ValidationError as exc2:
                raise LLMError(f"LLM 输出 JSON 校验失败（重试后仍失败）：{exc2}") from exc2

        return LLMResult(data=data, model=model, input_tokens=input_tokens, output_tokens=output_tokens)

    async def complete_json(
        self,
        system_prompt: str,
        user_prompt: str,
        schema: type[T],
        model: str | None = None,
        temperature: float = 0.0,
    ) -> LLMResult:
        primary = model or self.model
        models = [primary]
        if self.fallback_model and self.fallback_model != primary:
            models.append(self.fallback_model)

        last_exc: Exception | None = None
        for idx, candidate in enumerate(models):
            try:
                return await self._call_model(candidate, system_prompt, user_prompt, schema, temperature)
            except Exception as exc:  # noqa: BLE001
                last_exc = exc
                if idx + 1 < len(models):
                    logger.warning("模型 %s 调用失败，尝试下一个模型：%s", candidate, exc)
                else:
                    logger.warning("模型 %s 调用失败：%s", candidate, exc)
        raise LLMError(f"所有模型调用均失败：{last_exc}") from last_exc
