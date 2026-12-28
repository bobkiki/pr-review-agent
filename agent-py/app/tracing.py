"""M4.2 Langfuse 可观测 Trace 封装。

- 未配置 LANGFUSE_PUBLIC_KEY / LANGFUSE_SECRET_KEY 时自动降级为 No-op，零依赖、零开销。
- 记录完整推理调用链：根 Trace（仓库/PR/Commit 元数据）-> 图节点 Span -> LLM Generation / 工具调用 Span。
- 所有写入 Langfuse 的文本统一脱敏（sk-*、ghp_*、Authorization 等）并截断，避免密钥或超大载荷上报。
"""

from __future__ import annotations

import contextlib
import logging
import os
import re
import time
from typing import Any, Iterator

logger = logging.getLogger(__name__)

_MAX_TEXT = 12000

_MASK_PATTERNS = [
    (re.compile(r"(?i)(authorization\s*[:=]\s*)(?:bearer\s+)?[A-Za-z0-9._\-]{8,}"), r"\1[REDACTED]"),
    (re.compile(r"\bsk-[A-Za-z0-9_\-]{8,}\b"), "[REDACTED_SECRET]"),
    (re.compile(r"\bgh[pousr]_[A-Za-z0-9]{16,}\b"), "[REDACTED_SECRET]"),
    (re.compile(r"\bAKIA[0-9A-Z]{16}\b"), "[REDACTED_SECRET]"),
    (re.compile(r"\bLTAI[0-9A-Za-z]{12,}\b"), "[REDACTED_SECRET]"),
]


def mask_text(text: str) -> str:
    out = text
    for pattern, repl in _MASK_PATTERNS:
        out = pattern.sub(repl, out)
    if len(out) > _MAX_TEXT:
        out = out[:_MAX_TEXT] + "\n...(truncated)"
    return out


def sanitize(value: Any) -> Any:
    """递归脱敏并截断要上报到 Langfuse 的数据。"""
    if isinstance(value, str):
        return mask_text(value)
    if isinstance(value, dict):
        return {str(k): sanitize(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [sanitize(v) for v in value]
    if isinstance(value, (int, float, bool)) or value is None:
        return value
    if hasattr(value, "model_dump"):
        try:
            return sanitize(value.model_dump())
        except Exception:  # noqa: BLE001
            pass
    return mask_text(str(value))


@contextlib.contextmanager
def _propagate_attributes(**kwargs: Any) -> Iterator[None]:
    """隔离 Langfuse 的 trace 级属性传播，便于测试替换。"""
    try:
        from langfuse import propagate_attributes

        with propagate_attributes(**kwargs):
            yield
    except Exception:  # noqa: BLE001
        # Langfuse 属性传播失败不应影响主流程
        yield


class ObservationWrapper:
    """包装 Langfuse observation，统一做脱敏与异常保护。"""

    def __init__(self, obs: Any = None) -> None:
        self._obs = obs

    def update(
        self,
        *,
        output: Any = None,
        input: Any = None,
        metadata: Any = None,
        usage_details: dict[str, int] | None = None,
        level: str | None = None,
        status_message: str | None = None,
        model: str | None = None,
    ) -> None:
        if self._obs is None:
            return
        kwargs: dict[str, Any] = {}
        if output is not None:
            kwargs["output"] = sanitize(output)
        if input is not None:
            kwargs["input"] = sanitize(input)
        if metadata is not None:
            kwargs["metadata"] = sanitize(metadata)
        if usage_details is not None:
            kwargs["usage_details"] = usage_details
        if level is not None:
            kwargs["level"] = level
        if status_message is not None:
            kwargs["status_message"] = mask_text(status_message)[:1000]
        if model is not None:
            kwargs["model"] = model
        try:
            self._obs.update(**kwargs)
        except Exception:  # noqa: BLE001
            logger.debug("更新 Langfuse observation 失败", exc_info=True)


class TraceHandle(ObservationWrapper):
    def score(self, name: str, value: float | str, comment: str | None = None) -> None:
        if self._obs is None:
            return
        try:
            self._obs.score_trace(name=name, value=value, comment=comment)
        except Exception:  # noqa: BLE001
            logger.debug("写入 Langfuse score 失败", exc_info=True)


class Tracer:
    """Langfuse 客户端封装；enabled=False 时全部为空操作。"""

    def __init__(self, client: Any = None, enabled: bool = False) -> None:
        self.client = client
        self.enabled = bool(enabled and client is not None)

    @classmethod
    def from_env(cls) -> "Tracer":
        public_key = os.environ.get("LANGFUSE_PUBLIC_KEY", "").strip()
        secret_key = os.environ.get("LANGFUSE_SECRET_KEY", "").strip()
        if os.environ.get("LANGFUSE_ENABLED", "").strip().lower() in ("0", "false", "no", "off"):
            return cls()
        if not public_key or not secret_key:
            return cls()
        host = (
            os.environ.get("LANGFUSE_HOST", "").strip()
            or os.environ.get("LANGFUSE_BASE_URL", "").strip()
            or "https://cloud.langfuse.com"
        )
        try:
            from langfuse import Langfuse

            client = Langfuse(
                public_key=public_key,
                secret_key=secret_key,
                host=host,
                environment=os.environ.get("LANGFUSE_ENVIRONMENT") or "local",
                release=os.environ.get("LANGFUSE_RELEASE") or None,
            )
            logger.info("Langfuse Trace 已启用：host=%s", host)
            return cls(client=client, enabled=True)
        except Exception:  # noqa: BLE001
            logger.warning("初始化 Langfuse 失败，Trace 已降级为 No-op", exc_info=True)
            return cls()

    @contextlib.contextmanager
    def trace(
        self,
        name: str,
        *,
        input: Any = None,
        metadata: dict[str, Any] | None = None,
        session_id: str | None = None,
        user_id: str | None = None,
        tags: list[str] | None = None,
    ) -> Iterator[TraceHandle]:
        if not self.enabled:
            yield TraceHandle(None)
            return
        clean_meta = sanitize(metadata or {})
        try:
            with _propagate_attributes(
                session_id=session_id,
                user_id=user_id,
                metadata=clean_meta,
                tags=tags,
                trace_name=name,
            ):
                with self.client.start_as_current_observation(
                    name=name,
                    as_type="agent",
                    input=sanitize(input),
                    metadata=clean_meta,
                ) as obs:
                    handle = TraceHandle(obs)
                    try:
                        yield handle
                    except Exception as exc:  # noqa: BLE001
                        handle.update(level="ERROR", status_message=f"{type(exc).__name__}: {exc}")
                        raise
        except Exception:
            raise

    @contextlib.contextmanager
    def span(
        self,
        name: str,
        *,
        as_type: str = "span",
        input: Any = None,
        metadata: dict[str, Any] | None = None,
    ) -> Iterator[ObservationWrapper]:
        if not self.enabled:
            yield ObservationWrapper(None)
            return
        with self.client.start_as_current_observation(
            name=name,
            as_type=as_type,
            input=sanitize(input) if input is not None else None,
            metadata=sanitize(metadata or {}),
        ) as obs:
            wrapper = ObservationWrapper(obs)
            try:
                yield wrapper
            except Exception as exc:  # noqa: BLE001
                wrapper.update(level="ERROR", status_message=f"{type(exc).__name__}: {exc}")
                raise

    @contextlib.contextmanager
    def generation(
        self,
        name: str,
        *,
        model: str | None = None,
        input: Any = None,
        metadata: dict[str, Any] | None = None,
    ) -> Iterator[ObservationWrapper]:
        if not self.enabled:
            yield ObservationWrapper(None)
            return
        with self.client.start_as_current_observation(
            name=name,
            as_type="generation",
            model=model,
            input=sanitize(input) if input is not None else None,
            metadata=sanitize(metadata or {}),
        ) as obs:
            wrapper = ObservationWrapper(obs)
            try:
                yield wrapper
            except Exception as exc:  # noqa: BLE001
                wrapper.update(level="ERROR", status_message=f"{type(exc).__name__}: {exc}")
                raise

    def flush(self) -> None:
        if not self.enabled:
            return
        try:
            self.client.flush()
        except Exception:  # noqa: BLE001
            logger.debug("刷新 Langfuse 失败", exc_info=True)


class TracedLLMClient:
    """包装 LLMClient，为每次结构化调用记录 Langfuse Generation 与 Token 用量。"""

    def __init__(self, inner: Any, tracer: Tracer | None = None) -> None:
        self.inner = inner
        self.tracer = tracer if tracer is not None else get_tracer()

    def __getattr__(self, item: str) -> Any:
        return getattr(self.inner, item)

    async def complete_json(
        self,
        system_prompt: str,
        user_prompt: str,
        schema: Any,
        model: str | None = None,
        temperature: float = 0.0,
    ) -> Any:
        if not self.tracer.enabled:
            return await self.inner.complete_json(
                system_prompt, user_prompt, schema, model=model, temperature=temperature
            )
        started = time.perf_counter()
        with self.tracer.generation(
            name=f"llm.{getattr(schema, '__name__', 'call')}",
            model=model or getattr(self.inner, "model", None),
            input={"system_prompt": system_prompt, "user_prompt": user_prompt},
            metadata={"schema": getattr(schema, "__name__", ""), "temperature": temperature},
        ) as gen:
            try:
                result = await self.inner.complete_json(
                    system_prompt, user_prompt, schema, model=model, temperature=temperature
                )
            except Exception as exc:  # noqa: BLE001
                gen.update(level="ERROR", status_message=f"{type(exc).__name__}: {exc}")
                raise
            latency_ms = round((time.perf_counter() - started) * 1000, 1)
            data = result.data
            output = data.model_dump() if hasattr(data, "model_dump") else data
            in_tok = int(result.input_tokens or 0)
            out_tok = int(result.output_tokens or 0)
            gen.update(
                output=output,
                usage_details={"input": in_tok, "output": out_tok, "total": in_tok + out_tok},
                metadata={
                    "schema": getattr(schema, "__name__", ""),
                    "model": result.model,
                    "latency_ms": latency_ms,
                },
            )
            return result


_TRACER: Tracer | None = None


def get_tracer() -> Tracer:
    global _TRACER
    if _TRACER is None:
        _TRACER = Tracer.from_env()
    return _TRACER


def set_tracer(tracer: Tracer | None) -> None:
    """测试或启动阶段注入/重置全局 Tracer。"""
    global _TRACER
    _TRACER = tracer
