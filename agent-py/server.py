"""Python Agent gRPC Server（Server Streaming）。

- 未配置 LLM_API_KEY（或 PR_REVIEW_MOCK=1）时运行 M0.3 模拟模式；
- 配置 LLM 后接入 LangGraph 真实审查状态图，并可选挂载 Postgres Checkpoint。
"""

from __future__ import annotations

import argparse
import asyncio
import ipaddress
import json
import logging
import os
import time
import uuid
from pathlib import Path
from urllib.parse import urlparse

import grpc

from app.graph import build_review_graph, open_checkpointer
from app.llm import LLMClient
from app.secret_redactor import redact_diff, redact_text
from app.tracing import TracedLLMClient, get_tracer
from app.workspace import TempRepoWorkspace, WorkspaceConfig
from reviewer.v1 import reviewer_pb2, reviewer_pb2_grpc

logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
logger = logging.getLogger("reviewer.server")

_SEVERITY_MAP = {
    "INFO": reviewer_pb2.SEVERITY_INFO,
    "LOW": reviewer_pb2.SEVERITY_LOW,
    "MEDIUM": reviewer_pb2.SEVERITY_MEDIUM,
    "HIGH": reviewer_pb2.SEVERITY_HIGH,
    "CRITICAL": reviewer_pb2.SEVERITY_CRITICAL,
}


def _severity_value(name: str) -> int:
    return _SEVERITY_MAP.get((name or "").upper(), reviewer_pb2.SEVERITY_MEDIUM)


def prepare_redacted_diff(raw_diff: str) -> tuple[str, list[dict]]:
    """在 Diff 进入 LangGraph 状态图前完成 DLP 脱敏，防止原始密钥进入 Checkpoint。"""
    redaction = redact_diff(raw_diff)
    return redaction.redacted_text, [f.as_review_finding() for f in redaction.findings]


def validate_byok_base_url(raw_url: str) -> str:
    """二次校验 BYOK base_url，防止绕过网关直接调 gRPC 触发 SSRF。"""
    raw = (raw_url or "").strip()
    if not raw:
        return ""
    parsed = urlparse(raw)
    if (parsed.scheme or "").lower() != "https":
        raise ValueError("unsafe byok base_url: 仅允许 https:// 协议")
    if parsed.username or parsed.password:
        raise ValueError("unsafe byok base_url: 禁止内嵌认证信息")
    host = (parsed.hostname or "").strip().lower()
    if not host:
        raise ValueError("unsafe byok base_url: 缺少主机名")
    if host == "localhost" or host.endswith((".localhost", ".local", ".internal")):
        raise ValueError("unsafe byok base_url: 禁止访问本地或内网域名")
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        if "." not in host:
            raise ValueError("unsafe byok base_url: 主机名必须是合法公网域名") from None
        return raw
    if (
        ip.is_private
        or ip.is_loopback
        or ip.is_link_local
        or ip.is_multicast
        or ip.is_reserved
        or ip.is_unspecified
    ):
        raise ValueError("unsafe byok base_url: 禁止访问私网、环回或元数据 IP")
    return raw


class ReviewerServicer(reviewer_pb2_grpc.ReviewerServicer):
    def __init__(self, event_count: int = 5, interval: float = 0.3) -> None:
        self._event_count = event_count
        self._interval = interval
        self.active_handlers = 0
        self.cancelled_handlers = 0
        self._checkpointer = None
        self._ckpt_cm = None

    async def init_checkpointer(self) -> None:
        dsn = os.environ.get("POSTGRES_DSN", "")
        if not dsn:
            return
        try:
            self._ckpt_cm = open_checkpointer(dsn)
            self._checkpointer = await self._ckpt_cm.__aenter__()
            logger.info("Postgres Checkpoint 已启用")
        except Exception:
            logger.exception("初始化 Postgres Checkpoint 失败，将不启用断点持久化")
            self._checkpointer = None
            self._ckpt_cm = None

    async def close(self) -> None:
        if self._ckpt_cm is not None:
            await self._ckpt_cm.__aexit__(None, None, None)
            self._ckpt_cm = None

    async def StartReview(self, request, context):
        self.active_handlers += 1
        self._log_request(request)
        cancelled = False
        try:
            use_mock = os.environ.get("PR_REVIEW_MOCK") == "1" or (
                not os.environ.get("LLM_API_KEY") and not (request.HasField("byok") and request.byok.api_key)
            )
            if use_mock:
                async for ev in self._mock_stream(request, context):
                    yield ev
            else:
                async for ev in self._real_stream(request, context):
                    yield ev
        except asyncio.CancelledError:
            cancelled = True
            logger.warning("协程收到 CancelledError，任务终止（repo=%s pr=%s）", request.repo_full_name, request.pr_number)
            raise
        except Exception:
            cancelled = context.cancelled()
            logger.exception("审查执行失败（repo=%s pr=%s）", request.repo_full_name, request.pr_number)
            raise
        finally:
            self.active_handlers -= 1
            if cancelled or context.cancelled():
                self.cancelled_handlers += 1
            logger.info("handler 退出：active=%d cancelled=%d", self.active_handlers, self.cancelled_handlers)

    def _log_request(self, request) -> None:
        logger.info(
            "收到 StartReview：repo=%s pr=%s head=%s diff=%s workspace=%s model=%s byok=%s",
            request.repo_full_name,
            request.pr_number,
            request.head_sha,
            request.diff_path,
            request.workspace_path,
            request.model or "(default)",
            "yes" if request.HasField("byok") else "no",
        )

    async def _mock_stream(self, request, context):
        for i in range(1, self._event_count + 1):
            if context.cancelled():
                logger.warning("检测到客户端取消，任务终止（已发送=%d）", i - 1)
                return
            event = self._build_mock_event(request, i)
            logger.info("推送事件 #%d type=%s", i, event.WhichOneof("payload"))
            yield event
            await asyncio.sleep(self._interval)

    def _build_mock_event(self, request, seq: int) -> reviewer_pb2.ReviewEvent:
        now_ms = int(time.time() * 1000)
        if seq < self._event_count:
            return reviewer_pb2.ReviewEvent(
                event_id=f"{request.head_sha}-{seq}",
                ts_unix_ms=now_ms,
                thinking=reviewer_pb2.ThinkingStep(
                    stage="mock",
                    content=f"模拟推理步骤 {seq}/{self._event_count}：正在分析 {request.repo_full_name} PR #{request.pr_number}",
                ),
            )
        return reviewer_pb2.ReviewEvent(
            event_id=f"{request.head_sha}-{seq}",
            ts_unix_ms=now_ms,
            final_review=reviewer_pb2.FinalReview(
                summary="M0.3 模拟审查完成：链路连通。",
                lgtm=True,
            ),
        )

    async def _real_stream(self, request, context):
        seq = 0
        tracer = get_tracer()

        def make_event(payload_kwargs: dict) -> reviewer_pb2.ReviewEvent:
            nonlocal seq
            seq += 1
            return reviewer_pb2.ReviewEvent(
                event_id=f"{request.head_sha}-{seq}",
                ts_unix_ms=int(time.time() * 1000),
                **payload_kwargs,
            )

        # 1. 解析 LLM 配置（支持 BYOK 内存透传）
        env_base = os.environ.get("LLM_BASE_URL", "https://api.deepseek.com/v1")
        env_model = os.environ.get("LLM_MODEL", "deepseek-chat")
        fallback = os.environ.get("LLM_FALLBACK_MODEL") or None
        if request.HasField("byok") and request.byok.api_key:
            safe_byok_base = validate_byok_base_url(request.byok.base_url)
            llm = LLMClient(
                api_key=request.byok.api_key,
                base_url=safe_byok_base or env_base,
                model=request.model or env_model,
                fallback_model=fallback,
            )
        else:
            llm = LLMClient(
                api_key=os.environ.get("LLM_API_KEY", ""),
                base_url=env_base,
                model=request.model or env_model,
                fallback_model=fallback,
            )

        llm = TracedLLMClient(llm, tracer)

        # 2. 准备只读工作区（如上游未提供）与 Diff 文本
        ws_cm: TempRepoWorkspace | None = None
        workspace_path = request.workspace_path
        try:
            if not workspace_path and request.repo_full_name and request.head_sha:
                ws_cfg = WorkspaceConfig(
                    root=Path(os.environ.get("PR_REVIEW_WORKSPACE_ROOT", "/tmp/pr-review-workspaces")),
                    github_token=os.environ.get("GITHUB_TOKEN") or None,
                    repo_base_url=os.environ.get("GIT_REPO_BASE_URL") or None,
                )
                ws_cm = TempRepoWorkspace(
                    request.repo_full_name,
                    request.head_sha,
                    ws_cfg,
                    task_id=f"pr{request.pr_number}",
                    base_sha=request.base_sha,
                )
                workspace_path = str(await ws_cm.__aenter__())

            task_key = (getattr(request, "task_no", "") or "").strip() or (
                f"{request.repo_full_name}#{request.pr_number}#{request.head_sha}"
            )
            graph = build_review_graph(llm, checkpointer=self._checkpointer, tracer=tracer)
            config = {
                "configurable": {"thread_id": task_key},
                "recursion_limit": 50,
            }

            # 检查是否已有同 task_no 的 Checkpoint（用于 Worker 崩溃/重试后的真断点续跑）
            existing_state = None
            if self._checkpointer is not None:
                try:
                    snap = await graph.aget_state(config)
                    if snap is not None and snap.values:
                        existing_state = snap
                except Exception:  # noqa: BLE001
                    logger.warning("读取历史 Checkpoint 失败，将从头执行：thread_id=%s", task_key, exc_info=True)

            diff_text = ""
            security_findings: list[dict] = []
            if existing_state is None:
                raw_diff = await self._resolve_diff_text(request, workspace_path)
                if not raw_diff.strip():
                    msg = "未能获取到有效的 PR Diff 内容，拒绝在空变更上输出虚假 LGTM"
                    yield make_event(
                        {"error": reviewer_pb2.ReviewError(code="EMPTY_DIFF", message=msg, retryable=False)}
                    )
                    raise RuntimeError(msg)
                diff_text, security_findings = prepare_redacted_diff(raw_diff)
            else:
                diff_text = str(existing_state.values.get("diff_text", "") or "")
                security_findings = list(existing_state.values.get("security_findings", []) or [])

            sandbox_report = request.sandbox_report
            if sandbox_report:
                # 沙箱失败报告可能包含测试输出中的凭证，入图/入 Checkpoint 前同样脱敏
                sandbox_report = redact_text(sandbox_report).redacted_text

            initial_state = {
                "task_id": task_key,
                "repo_full_name": request.repo_full_name,
                "pr_number": request.pr_number,
                "head_sha": request.head_sha,
                "base_sha": request.base_sha,
                "diff_path": request.diff_path,
                "workspace_path": workspace_path,
                "model": request.model or None,
                "diff_text": diff_text,
                "security_findings": security_findings,
                "pre_redacted": True,
                "sandbox_report": sandbox_report,
            }

            started = time.perf_counter()
            with tracer.trace(
                name="pr-review",
                input={
                    "repo": request.repo_full_name,
                    "pr": request.pr_number,
                    "head_sha": request.head_sha,
                    "diff_chars": len(diff_text),
                    "sandbox_report": bool(request.sandbox_report),
                    "byok": bool(request.HasField("byok")),
                    "resumed": existing_state is not None,
                },
                metadata={
                    "task_id": initial_state["task_id"],
                    "repo": request.repo_full_name,
                    "pr_number": request.pr_number,
                    "head_sha": request.head_sha,
                    "model": request.model or env_model,
                },
                session_id=f"{request.repo_full_name}#{request.pr_number}",
                tags=["pr-review", "agent"],
            ) as root_span:
                try:
                    stream_input: dict | None = initial_state
                    if existing_state is not None:
                        state = dict(existing_state.values)
                        if existing_state.next:
                            if workspace_path and state.get("workspace_path") != workspace_path:
                                await graph.aupdate_state(config, {"workspace_path": workspace_path})
                                state["workspace_path"] = workspace_path
                            stream_input = None
                            next_nodes = ",".join(existing_state.next)
                            yield make_event(
                                {
                                    "thinking": reviewer_pb2.ThinkingStep(
                                        stage="checkpoint_resume",
                                        content=f"命中持久化断点（thread_id={task_key}），从节点 {next_nodes} 恢复续跑",
                                    )
                                }
                            )
                        else:
                            # 图已在前次尝试中执行到 END，直接回放最终结论，零重复 Token 消耗
                            yield make_event(
                                {
                                    "thinking": reviewer_pb2.ThinkingStep(
                                        stage="checkpoint_resume",
                                        content=f"命中已完成断点快照（thread_id={task_key}），直接回放审查结果",
                                    )
                                }
                            )
                            stream_input = {}
                    else:
                        state = dict(initial_state)

                    if stream_input != {}:
                        async for update in graph.astream(stream_input, config, stream_mode="updates"):
                            if context.cancelled():
                                raise asyncio.CancelledError()
                            for node, delta in update.items():
                                if not isinstance(delta, dict):
                                    continue
                                state.update(delta)
                                if node == "context_explorer":
                                    pt = delta.get("pending_tool")
                                    if isinstance(pt, dict) and pt.get("tool"):
                                        rd = pt.get("round", 0)
                                        reason = pt.get("reason") or f"准备调用 {pt.get('tool')}"
                                        yield make_event(
                                            {
                                                "thinking": reviewer_pb2.ThinkingStep(
                                                    stage="context_explorer",
                                                    content=f"第 {rd} 轮上下文探索：{reason}",
                                                )
                                            }
                                        )
                                        yield make_event(
                                            {
                                                "tool_call": reviewer_pb2.ToolCall(
                                                    call_id=f"round-{rd}",
                                                    tool_name=str(pt.get("tool", "")),
                                                    arguments_json=json.dumps(
                                                        pt.get("arguments", {}), ensure_ascii=False
                                                    ),
                                                )
                                            }
                                        )
                                    else:
                                        yield make_event(
                                            {
                                                "thinking": reviewer_pb2.ThinkingStep(
                                                    stage="context_explorer",
                                                    content=f"上下文探索完成，累计调用工具 {state.get('tool_rounds', 0)} 轮",
                                                )
                                            }
                                        )
                                elif node == "tool_executor":
                                    ctx_list = delta.get("context") or []
                                    if ctx_list:
                                        entry = ctx_list[-1]
                                        rd = entry.get("round", 0)
                                        res_payload = (
                                            entry.get("result")
                                            if "result" in entry
                                            else json.dumps(
                                                {"error": entry.get("error", "unknown")}, ensure_ascii=False
                                            )
                                        )
                                        is_err = bool(entry.get("error") or entry.get("is_error"))
                                        yield make_event(
                                            {
                                                "tool_result": reviewer_pb2.ToolResult(
                                                    call_id=f"round-{rd}",
                                                    tool_name=str(entry.get("tool", "")),
                                                    result_json=str(res_payload or ""),
                                                    is_error=is_err,
                                                )
                                            }
                                        )
                                else:
                                    content = self._node_summary(node, delta)
                                    yield make_event({"thinking": reviewer_pb2.ThinkingStep(stage=node, content=content)})

                    final_findings = state.get("final_findings", [])
                    findings_proto = [
                        reviewer_pb2.ReviewFinding(
                            file_path=f.get("file_path", ""),
                            line=int(f.get("line", 0)),
                            side=f.get("side", "RIGHT") or "RIGHT",
                            severity=_severity_value(f.get("severity", "")),
                            category=f.get("category", ""),
                            title=f.get("title", ""),
                            message=f.get("message", ""),
                            suggestion=f.get("suggestion", ""),
                            confidence=float(f.get("confidence", 0.0)),
                        )
                        for f in final_findings
                    ]
                    valid_lines_proto = {
                        path: reviewer_pb2.ValidLineSet(lines=[int(x) for x in lines])
                        for path, lines in (state.get("valid_right_lines") or {}).items()
                    }
                    usage = state.get("token_usage") or {}
                    root_span.update(
                        output={
                            "summary": state.get("summary", ""),
                            "lgtm": bool(state.get("lgtm", False)),
                            "findings_count": len(final_findings),
                            "token_usage": usage,
                        },
                        metadata={
                            "task_id": initial_state["task_id"],
                            "duration_ms": round((time.perf_counter() - started) * 1000, 1),
                        },
                    )
                    root_span.score("findings_count", len(final_findings))
                    yield make_event(
                        {
                            "final_review": reviewer_pb2.FinalReview(
                                summary=state.get("summary", ""),
                                findings=findings_proto,
                                lgtm=bool(state.get("lgtm", False)),
                                valid_right_lines=valid_lines_proto,
                            )
                        }
                    )
                    yield make_event(
                        {
                            "token_usage": reviewer_pb2.TokenUsage(
                                input_tokens=int(usage.get("input_tokens", 0)),
                                output_tokens=int(usage.get("output_tokens", 0)),
                                cost_cny=float(usage.get("cost_cny", 0.0)),
                                model=str(usage.get("model", request.model or env_model)),
                            )
                        }
                    )
                finally:
                    tracer.flush()
        finally:
            if ws_cm is not None:
                await ws_cm.__aexit__(None, None, None)

    @staticmethod
    async def _resolve_diff_text(request, workspace_path: str) -> str:
        raw_inline = getattr(request, "diff_text", "") or ""
        if raw_inline.strip():
            return raw_inline

        if request.diff_path:
            p = Path(request.diff_path)
            if p.is_file():
                text = p.read_text(encoding="utf-8", errors="replace")
                if text.strip():
                    return text
            else:
                logger.warning("diff_path 不存在（可能跨容器隔离）：%s，改用 Git 工作区提取 Diff", request.diff_path)

        if not workspace_path or not request.head_sha:
            return ""

        git_env = {**os.environ, "GIT_OPTIONAL_LOCKS": "0", "GIT_TERMINAL_PROMPT": "0"}
        candidates: list[list[str]] = []
        if request.base_sha:
            candidates.append(["diff", f"{request.base_sha}...{request.head_sha}"])
            candidates.append(["diff", f"{request.base_sha}..{request.head_sha}"])
        candidates.append(["show", "--format=", "--patch", "--unified=3", request.head_sha])

        for git_args in candidates:
            proc = await asyncio.create_subprocess_exec(
                "git",
                "-C",
                workspace_path,
                *git_args,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.PIPE,
                env=git_env,
            )
            stdout, _ = await proc.communicate()
            if proc.returncode == 0:
                text = stdout.decode("utf-8", errors="replace")
                if text.strip():
                    return text
        return ""

    @staticmethod
    def _node_summary(node: str, delta: dict) -> str:
        if node == "preprocess":
            return f"脱敏与裁剪完成，保留 {len(delta.get('valid_right_lines', {}))} 个文件"
        if node == "context_explorer":
            return f"上下文探索完成，工具轮数={delta.get('tool_rounds', 0)}"
        if node == "draft_reviewer":
            return f"生成候选问题 {len(delta.get('draft_findings', []))} 条"
        if node == "critic_filter":
            return f"反思过滤后保留 {len(delta.get('final_findings', []))} 条"
        return "节点完成"


async def serve(host: str, port: int, event_count: int, interval: float) -> None:
    server = grpc.aio.server()
    servicer = ReviewerServicer(event_count=event_count, interval=interval)
    await servicer.init_checkpointer()
    reviewer_pb2_grpc.add_ReviewerServicer_to_server(servicer, server)
    listen_addr = f"{host}:{port}"
    server.add_insecure_port(listen_addr)
    await server.start()
    logger.info("Python Agent gRPC Server 已启动：%s（事件数=%d，间隔=%.2fs）", listen_addr, event_count, interval)
    try:
        await server.wait_for_termination()
    except asyncio.CancelledError:
        pass
    finally:
        await server.stop(grace=1)
        await servicer.close()


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--host", default="0.0.0.0")
    parser.add_argument("--port", type=int, default=50051)
    parser.add_argument("--event-count", type=int, default=5)
    parser.add_argument("--interval", type=float, default=0.3)
    args = parser.parse_args()
    try:
        asyncio.run(serve(args.host, args.port, args.event_count, args.interval))
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
