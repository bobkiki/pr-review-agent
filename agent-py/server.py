"""Python Agent gRPC Server（Server Streaming）。

- 未配置 LLM_API_KEY（或 PR_REVIEW_MOCK=1）时运行 M0.3 模拟模式；
- 配置 LLM 后接入 LangGraph 真实审查状态图，并可选挂载 Postgres Checkpoint。
"""

from __future__ import annotations

import argparse
import asyncio
import json
import logging
import os
import time
import uuid
from pathlib import Path

import grpc

from app.graph import build_review_graph, open_checkpointer
from app.llm import LLMClient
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
            llm = LLMClient(
                api_key=request.byok.api_key,
                base_url=request.byok.base_url or env_base,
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
                )
                workspace_path = str(await ws_cm.__aenter__())

            diff_text = ""
            if request.diff_path:
                diff_text = Path(request.diff_path).read_text(encoding="utf-8", errors="replace")
            elif workspace_path and request.base_sha and request.head_sha:
                proc = await asyncio.create_subprocess_exec(
                    "git", "-C", workspace_path, "diff", f"{request.base_sha}...{request.head_sha}",
                    stdout=asyncio.subprocess.PIPE,
                    stderr=asyncio.subprocess.PIPE,
                    env={**os.environ, "GIT_OPTIONAL_LOCKS": "0", "GIT_TERMINAL_PROMPT": "0"},
                )
                stdout, _ = await proc.communicate()
                if proc.returncode == 0:
                    diff_text = stdout.decode("utf-8", errors="replace")

            initial_state = {
                "task_id": f"pr-{request.pr_number}-{request.head_sha[:12]}",
                "repo_full_name": request.repo_full_name,
                "pr_number": request.pr_number,
                "head_sha": request.head_sha,
                "base_sha": request.base_sha,
                "diff_path": request.diff_path,
                "workspace_path": workspace_path,
                "model": request.model or None,
                "diff_text": diff_text,
                "sandbox_report": request.sandbox_report,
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
                    graph = build_review_graph(llm, checkpointer=self._checkpointer, tracer=tracer)
                    thread_id = f"{request.repo_full_name}#{request.pr_number}#{request.head_sha}#{uuid.uuid4().hex[:8]}"
                    config = {"configurable": {"thread_id": thread_id}}

                    state: dict = dict(initial_state)
                    async for update in graph.astream(initial_state, config, stream_mode="updates"):
                        if context.cancelled():
                            raise asyncio.CancelledError()
                        for node, delta in update.items():
                            if not isinstance(delta, dict):
                                continue
                            state.update(delta)
                            content = self._node_summary(node, delta)
                            yield make_event({"thinking": reviewer_pb2.ThinkingStep(stage=node, content=content)})
                            if node == "context_explorer":
                                for entry in delta.get("context", []):
                                    yield make_event(
                                        {
                                            "tool_call": reviewer_pb2.ToolCall(
                                                call_id=f"round-{entry.get('round', 0)}",
                                                tool_name=str(entry.get("tool", "")),
                                                arguments_json=json.dumps(entry.get("arguments", {}), ensure_ascii=False),
                                            )
                                        }
                                    )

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
