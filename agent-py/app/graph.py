"""M2.5 LangGraph 状态图编排与 Checkpoint 持久化。

状态图：Preprocess -> ContextExplorer -> DraftReviewer -> CriticFilter
"""

from __future__ import annotations

import asyncio
import json
import logging
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any, TypedDict

from langgraph.graph import END, START, StateGraph
from pydantic import BaseModel, Field

from app import code_tools
from app.tracing import Tracer, get_tracer

from app.diff_parser import parse_and_trim_diff
from app.llm import LLMClient, LLMResult
from app.secret_redactor import redact_diff

logger = logging.getLogger(__name__)

MAX_TOOL_ROUNDS = 6
MAX_TOOL_RESULT_CHARS = 4000
MAX_CONTEXT_ENTRY_CHARS = 1500
MAX_DIFF_PROMPT_CHARS = 12000

ALLOWED_TOOLS: dict[str, set[str]] = {
    "read_file_range": {"path", "start_line", "end_line"},
    "search_symbol_references": {"symbol", "max_results"},
    "get_symbol_definition": {"symbol", "path"},
    "get_git_history": {"path", "start_line", "end_line", "max_commits"},
}


class ReviewState(TypedDict, total=False):
    # 输入
    task_id: str
    repo_full_name: str
    pr_number: int
    head_sha: str
    base_sha: str
    diff_path: str
    workspace_path: str
    model: str
    sandbox_report: str
    # Preprocess 产物
    diff_text: str
    valid_right_lines: dict[str, list[int]]
    skipped_summary: str
    security_findings: list[dict[str, Any]]
    # ContextExplorer 产物
    context: list[dict[str, Any]]
    tool_rounds: int
    tool_cache: dict[str, str]
    # DraftReviewer 产物
    draft_summary: str
    draft_findings: list[dict[str, Any]]
    # CriticFilter 产物
    final_findings: list[dict[str, Any]]
    summary: str
    lgtm: bool
    token_usage: dict[str, Any]


# ---------- Pydantic 结构化输出模型 ----------


class ToolDecision(BaseModel):
    need_more: bool = False
    tool_name: str | None = None
    arguments: dict[str, Any] = Field(default_factory=dict)
    reason: str = ""


class DraftFinding(BaseModel):
    file_path: str
    line: int = 0
    side: str = "RIGHT"
    severity: str = "MEDIUM"
    category: str = "bug"
    title: str
    message: str
    suggestion: str = ""
    confidence: float = 0.0


class DraftReview(BaseModel):
    summary: str = ""
    findings: list[DraftFinding] = Field(default_factory=list)


class CriticDecision(BaseModel):
    index: int
    keep: bool
    reason: str = ""


class CriticReview(BaseModel):
    decisions: list[CriticDecision] = Field(default_factory=list)


# ---------- 工具函数 ----------


def _merge_usage(usage: dict[str, Any] | None, result: LLMResult) -> dict[str, Any]:
    out = dict(usage or {})
    out["input_tokens"] = int(out.get("input_tokens", 0)) + result.input_tokens
    out["output_tokens"] = int(out.get("output_tokens", 0)) + result.output_tokens
    out.setdefault("cost_cny", 0.0)
    out["model"] = result.model
    return out


def _build_prompt_diff(parsed_files) -> str:
    parts: list[str] = []
    for f in parsed_files:
        path = f.path
        old = f.old_path or path
        parts.append(f"diff --git a/{old} b/{path}\n--- a/{old}\n+++ b/{path}")
        for h in f.hunks:
            parts.append(h.to_unified())
    return "\n".join(parts)


def _execute_tool(workspace: str, tool_name: str, arguments: dict[str, Any]) -> str:
    allowed = ALLOWED_TOOLS.get(tool_name)
    if allowed is None:
        return json.dumps({"error": f"未知工具：{tool_name}"}, ensure_ascii=False)
    kwargs = {k: v for k, v in arguments.items() if k in allowed and v is not None}
    root = Path(workspace)
    if tool_name == "read_file_range":
        result = code_tools.read_file_range(root, **kwargs)
    elif tool_name == "search_symbol_references":
        result = code_tools.search_symbol_references(root, **kwargs)
    elif tool_name == "get_symbol_definition":
        result = code_tools.get_symbol_definition(root, **kwargs)
    else:
        result = code_tools.get_git_history(root, **kwargs)
    return json.dumps(result, ensure_ascii=False)


# ---------- 节点实现 ----------


def make_preprocess_node(max_files: int = 15):
    async def preprocess(state: ReviewState) -> dict[str, Any]:
        raw = state.get("diff_text") or ""
        if not raw and state.get("diff_path"):
            raw = Path(state["diff_path"]).read_text(encoding="utf-8", errors="replace")

        # 外发前先脱敏，再裁剪并生成合法行号映射
        redaction = redact_diff(raw)
        security_findings = [f.as_review_finding() for f in redaction.findings]
        parsed = parse_and_trim_diff(redaction.redacted_text, max_files=max_files)
        prompt_diff = _build_prompt_diff(parsed.files)
        valid_lines = {
            f.path: sorted(f.valid_right_lines) for f in parsed.files
        }
        return {
            "diff_text": prompt_diff[:MAX_DIFF_PROMPT_CHARS],
            "valid_right_lines": valid_lines,
            "skipped_summary": parsed.skipped_summary(),
            "security_findings": security_findings,
            "sandbox_report": state.get("sandbox_report", ""),
            "context": [],
            "tool_rounds": 0,
            "tool_cache": {},
        }

    return preprocess


def _explorer_prompt(state: ReviewState, context: list[dict[str, Any]]) -> str:
    ctx_lines: list[str] = []
    for entry in context[-6:]:
        text = json.dumps(entry, ensure_ascii=False)
        if len(text) > MAX_CONTEXT_ENTRY_CHARS:
            text = text[:MAX_CONTEXT_ENTRY_CHARS] + "...(truncated)"
        ctx_lines.append(text)
    ctx_text = "\n".join(ctx_lines) if ctx_lines else "（暂无）"
    sandbox_section = ""
    if state.get("sandbox_report"):
        sandbox_section = f"沙箱单测/Linter 失败报告：\n{state.get('sandbox_report')}\n\n"
    return (
        f"仓库：{state.get('repo_full_name', '')} PR #{state.get('pr_number', 0)}\n"
        f"待审查 Diff（已脱敏）：\n{state.get('diff_text', '')}\n\n"
        f"{sandbox_section}"
        f"已获取的上下文：\n{ctx_text}\n\n"
        "请判断是否还需要调用工具获取更多跨文件上下文。"
        "若信息已足够，返回 need_more=false。"
    )


EXPLORER_SYSTEM = (
    "你是一个代码审查上下文探索助手。你可以调用以下只读工具：\n"
    "- read_file_range(path, start_line, end_line)：读取文件指定行区间\n"
    "- search_symbol_references(symbol, max_results)：检索符号跨文件引用\n"
    "- get_symbol_definition(symbol, path)：提取 Go/Python 函数/结构体/类定义\n"
    "- get_git_history(path, start_line, end_line, max_commits)：查看近期提交\n"
    "请按需调用工具，避免重复调用相同工具与参数；最多 6 轮。"
    "只返回 JSON：{\"need_more\": bool, \"tool_name\": string|null, \"arguments\": {}, \"reason\": string}。"
)


def make_context_explorer_node(
    llm: LLMClient,
    max_tool_rounds: int = MAX_TOOL_ROUNDS,
    tracer: Tracer | None = None,
):
    async def context_explorer(state: ReviewState) -> dict[str, Any]:
        workspace = state.get("workspace_path", "")
        context: list[dict[str, Any]] = list(state.get("context", []))
        cache: dict[str, str] = dict(state.get("tool_cache", {}))
        rounds = int(state.get("tool_rounds", 0))
        usage: dict[str, Any] = dict(state.get("token_usage", {}))

        while rounds < max_tool_rounds:
            result = await llm.complete_json(
                EXPLORER_SYSTEM,
                _explorer_prompt(state, context),
                ToolDecision,
                model=state.get("model") or None,
            )
            usage = _merge_usage(usage, result)
            decision: ToolDecision = result.data  # type: ignore[assignment]
            if not decision.need_more or not decision.tool_name:
                break

            rounds += 1
            tool_name = decision.tool_name
            arguments = decision.arguments or {}
            if tool_name not in ALLOWED_TOOLS:
                context.append(
                    {"round": rounds, "tool": tool_name, "error": f"未知工具：{tool_name}", "reason": decision.reason}
                )
                continue

            cache_key = f"{tool_name}:{json.dumps(arguments, sort_keys=True, ensure_ascii=False)}"
            if cache_key in cache:
                context.append(
                    {
                        "round": rounds,
                        "tool": tool_name,
                        "arguments": arguments,
                        "cached": True,
                        "result": cache[cache_key],
                        "note": "重复调用，已直接返回缓存结果，请推进下一步",
                    }
                )
                continue

            if not workspace or not Path(workspace).is_dir():
                tool_result = json.dumps({"error": "工作区不可用"}, ensure_ascii=False)
            else:
                try:
                    active_tracer = tracer if tracer is not None else get_tracer()
                    with active_tracer.span(
                        f"tool.{tool_name}",
                        as_type="tool",
                        input=arguments,
                        metadata={"round": rounds, "tool": tool_name},
                    ) as tool_span:
                        tool_result = await asyncio.to_thread(_execute_tool, workspace, tool_name, arguments)
                        tool_span.update(
                            output=tool_result[:MAX_TOOL_RESULT_CHARS],
                            metadata={"round": rounds, "tool": tool_name},
                        )
                except Exception as exc:  # noqa: BLE001
                    tool_result = json.dumps({"error": str(exc)}, ensure_ascii=False)
            tool_result = tool_result[:MAX_TOOL_RESULT_CHARS]
            cache[cache_key] = tool_result
            context.append(
                {"round": rounds, "tool": tool_name, "arguments": arguments, "result": tool_result}
            )

        return {
            "context": context,
            "tool_rounds": rounds,
            "tool_cache": cache,
            "token_usage": usage,
        }

    return context_explorer


DRAFT_SYSTEM = (
    "你是一位资深代码审查专家。请仅基于提供的已脱敏 Diff 与上下文，找出高置信度的真实问题："
    "Bug、并发/资源泄漏隐患、安全漏洞、性能退化。不要挑剔变量命名、注释风格或纯格式问题。"
    "每条问题必须锚定到 Diff Hunk 内合法的右侧行号（参考 valid_right_lines）。"
    "若提供了沙箱单测/Linter 失败报告，请优先结合报错堆栈与 Diff 定位是哪一处变更破坏了测试，并给出修复建议。"
    "若没有实质缺陷，返回 findings 为空数组。"
    "只返回 JSON：{\"summary\": string, \"findings\": [{\"file_path\": string, \"line\": int, "
    "\"side\": \"RIGHT\"|\"LEFT\", \"severity\": \"LOW\"|\"MEDIUM\"|\"HIGH\"|\"CRITICAL\", "
    "\"category\": string, \"title\": string, \"message\": string, \"suggestion\": string, "
    "\"confidence\": float(0-1)}]}。"
)


def make_draft_reviewer_node(llm: LLMClient):
    async def draft_reviewer(state: ReviewState) -> dict[str, Any]:
        context_text = "\n".join(
            json.dumps(c, ensure_ascii=False)[:MAX_CONTEXT_ENTRY_CHARS]
            for c in state.get("context", [])[-6:]
        ) or "（暂无）"
        sandbox_section = ""
        if state.get("sandbox_report"):
            sandbox_section = f"沙箱单测/Linter 失败报告：\n{state.get('sandbox_report')}\n\n"
        user_prompt = (
            f"仓库：{state.get('repo_full_name', '')} PR #{state.get('pr_number', 0)}\n"
            f"合法右侧行号：{json.dumps(state.get('valid_right_lines', {}), ensure_ascii=False)}\n"
            f"跳过文件说明：{state.get('skipped_summary', '') or '（无）'}\n\n"
            f"{sandbox_section}"
            f"已脱敏 Diff：\n{state.get('diff_text', '')}\n\n"
            f"工具上下文：\n{context_text}\n"
        )
        result = await llm.complete_json(
            DRAFT_SYSTEM, user_prompt, DraftReview, model=state.get("model") or None
        )
        draft: DraftReview = result.data  # type: ignore[assignment]
        usage = _merge_usage(state.get("token_usage"), result)
        return {
            "draft_summary": draft.summary,
            "draft_findings": [f.model_dump() for f in draft.findings],
            "token_usage": usage,
        }

    return draft_reviewer


CRITIC_SYSTEM = (
    "你是代码审查质量把关者（Critic）。请逐条评估候选问题，剔除："
    "吹毛求疵的命名/风格/格式建议、缺乏证据的猜测、低价值评论。"
    "只返回 JSON：{\"decisions\": [{\"index\": int, \"keep\": bool, \"reason\": string}]}，"
    "index 对应候选列表下标。"
)

_DROP_CATEGORIES = {"style", "naming", "nitpick", "formatting", "format", "cosmetic"}


def make_critic_filter_node(llm: LLMClient, confidence_threshold: float = 0.75):
    async def critic_filter(state: ReviewState) -> dict[str, Any]:
        draft_findings: list[dict[str, Any]] = list(state.get("draft_findings", []))
        security_findings: list[dict[str, Any]] = list(state.get("security_findings", []))
        usage: dict[str, Any] = dict(state.get("token_usage", {}))
        decisions: dict[int, bool] = {}

        if draft_findings:
            candidates = [
                {
                    "index": i,
                    "file_path": f.get("file_path"),
                    "line": f.get("line"),
                    "category": f.get("category"),
                    "severity": f.get("severity"),
                    "title": f.get("title"),
                    "message": f.get("message"),
                    "confidence": f.get("confidence"),
                }
                for i, f in enumerate(draft_findings)
            ]
            user_prompt = (
                f"仓库：{state.get('repo_full_name', '')} PR #{state.get('pr_number', 0)}\n"
                f"候选问题列表：\n{json.dumps(candidates, ensure_ascii=False, indent=2)}"
            )
            result = await llm.complete_json(
                CRITIC_SYSTEM, user_prompt, CriticReview, model=state.get("model") or None
            )
            usage = _merge_usage(usage, result)
            critic: CriticReview = result.data  # type: ignore[assignment]
            decisions = {d.index: d.keep for d in critic.decisions}

        kept: list[dict[str, Any]] = []
        for i, f in enumerate(draft_findings):
            if not decisions.get(i, False):
                continue
            if float(f.get("confidence", 0.0)) < confidence_threshold:
                continue
            if str(f.get("category", "")).lower() in _DROP_CATEGORIES:
                continue
            kept.append(f)

        # 本地脱敏产生的 CRITICAL 安全告警始终保留
        final: list[dict[str, Any]] = []
        seen: set[tuple[Any, Any, str]] = set()
        for f in [*security_findings, *kept]:
            key = (f.get("file_path"), f.get("line"), str(f.get("title", "")))
            if key in seen:
                continue
            seen.add(key)
            final.append(f)

        lgtm = len(final) == 0
        if lgtm:
            summary = "LGTM"
        else:
            summary = state.get("draft_summary") or f"共发现 {len(final)} 个问题"
        return {
            "final_findings": final,
            "summary": summary,
            "lgtm": lgtm,
            "token_usage": usage,
        }

    return critic_filter


# ---------- 图构建与 Checkpoint ----------


def _node_trace_input(name: str, state: dict[str, Any]) -> dict[str, Any]:
    base: dict[str, Any] = {
        "repo": state.get("repo_full_name", ""),
        "pr": state.get("pr_number", 0),
        "head_sha": state.get("head_sha", ""),
    }
    if name == "preprocess":
        base["diff_chars"] = len(state.get("diff_text", "") or "")
    elif name == "context_explorer":
        base["context_entries"] = len(state.get("context", []) or [])
        base["tool_rounds"] = state.get("tool_rounds", 0)
    elif name == "draft_reviewer":
        base["files"] = len(state.get("valid_right_lines", {}) or {})
    elif name == "critic_filter":
        base["draft_findings"] = len(state.get("draft_findings", []) or [])
    return base


def _node_trace_output(name: str, out: dict[str, Any]) -> dict[str, Any]:
    if name == "preprocess":
        return {
            "files": len(out.get("valid_right_lines", {}) or {}),
            "security_findings": len(out.get("security_findings", []) or []),
            "skipped_summary": out.get("skipped_summary", ""),
        }
    if name == "context_explorer":
        return {
            "tool_rounds": out.get("tool_rounds", 0),
            "context_entries": len(out.get("context", []) or []),
            "token_usage": out.get("token_usage", {}),
        }
    if name == "draft_reviewer":
        return {
            "draft_findings": len(out.get("draft_findings", []) or []),
            "summary": out.get("draft_summary", ""),
        }
    if name == "critic_filter":
        return {
            "final_findings": len(out.get("final_findings", []) or []),
            "lgtm": out.get("lgtm"),
            "summary": out.get("summary", ""),
            "token_usage": out.get("token_usage", {}),
        }
    return {}


def build_review_graph(
    llm: LLMClient,
    checkpointer: Any | None = None,
    max_tool_rounds: int = MAX_TOOL_ROUNDS,
    max_files: int = 15,
    confidence_threshold: float = 0.75,
    tracer: Tracer | None = None,
):
    active_tracer = tracer if tracer is not None else get_tracer()

    def traced_node(name: str, fn: Any) -> Any:
        async def wrapped(state: ReviewState) -> dict[str, Any]:
            if not active_tracer.enabled:
                return await fn(state)
            with active_tracer.span(
                f"node.{name}",
                input=_node_trace_input(name, state),
                metadata={"node": name},
            ) as span:
                out = await fn(state)
                span.update(output=_node_trace_output(name, out), metadata={"node": name})
                return out

        return wrapped

    builder = StateGraph(ReviewState)
    builder.add_node("preprocess", traced_node("preprocess", make_preprocess_node(max_files=max_files)))
    builder.add_node(
        "context_explorer",
        traced_node(
            "context_explorer",
            make_context_explorer_node(llm, max_tool_rounds=max_tool_rounds, tracer=active_tracer),
        ),
    )
    builder.add_node("draft_reviewer", traced_node("draft_reviewer", make_draft_reviewer_node(llm)))
    builder.add_node("critic_filter", traced_node("critic_filter", make_critic_filter_node(llm, confidence_threshold=confidence_threshold)))

    builder.add_edge(START, "preprocess")
    builder.add_edge("preprocess", "context_explorer")
    builder.add_edge("context_explorer", "draft_reviewer")
    builder.add_edge("draft_reviewer", "critic_filter")
    builder.add_edge("critic_filter", END)
    return builder.compile(checkpointer=checkpointer)


@asynccontextmanager
async def open_checkpointer(dsn: str):
    """打开 PostgresSaver 并初始化其表结构。"""
    from langgraph.checkpoint.postgres.aio import AsyncPostgresSaver

    async with AsyncPostgresSaver.from_conn_string(dsn) as saver:
        await saver.setup()
        yield saver
