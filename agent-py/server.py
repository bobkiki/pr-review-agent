"""M0.3 最小链路验证：Python Async gRPC Server（Server Streaming）。"""

from __future__ import annotations

import argparse
import asyncio
import logging
import time

import grpc

from reviewer.v1 import reviewer_pb2, reviewer_pb2_grpc

logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
logger = logging.getLogger("reviewer.server")


class ReviewerServicer(reviewer_pb2_grpc.ReviewerServicer):
    def __init__(self, event_count: int = 5, interval: float = 0.3) -> None:
        self._event_count = event_count
        self._interval = interval
        self.active_handlers = 0
        self.cancelled_handlers = 0

    async def StartReview(self, request, context):
        self.active_handlers += 1
        self._log_request(request)
        cancelled = False
        try:
            for i in range(1, self._event_count + 1):
                if context.cancelled():
                    cancelled = True
                    logger.warning(
                        "检测到客户端取消，任务终止（repo=%s pr=%s 已发送=%d）",
                        request.repo_full_name, request.pr_number, i - 1,
                    )
                    return
                event = self._build_event(request, i)
                logger.info(
                    "推送事件 #%d type=%s（repo=%s pr=%s）",
                    i, event.WhichOneof("payload"), request.repo_full_name, request.pr_number,
                )
                yield event
                await asyncio.sleep(self._interval)
        except asyncio.CancelledError:
            cancelled = True
            logger.warning("协程收到 CancelledError，任务终止（repo=%s pr=%s）", request.repo_full_name, request.pr_number)
            raise
        finally:
            self.active_handlers -= 1
            if cancelled:
                self.cancelled_handlers += 1
            logger.info("handler 退出：active=%d cancelled=%d", self.active_handlers, self.cancelled_handlers)

    def _log_request(self, request) -> None:
        # 注意：绝不打印 byok.api_key 明文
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

    def _build_event(self, request, seq: int) -> reviewer_pb2.ReviewEvent:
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


async def serve(host: str, port: int, event_count: int, interval: float) -> None:
    server = grpc.aio.server()
    reviewer_pb2_grpc.add_ReviewerServicer_to_server(
        ReviewerServicer(event_count=event_count, interval=interval), server
    )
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
