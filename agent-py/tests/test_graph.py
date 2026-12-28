import json
import os
import tempfile
import unittest
import uuid
from pathlib import Path

from app.graph import (
    CriticDecision,
    CriticReview,
    DraftFinding,
    DraftReview,
    ToolDecision,
    build_review_graph,
    open_checkpointer,
)
from app.llm import LLMResult


class FakeLLM:
    def __init__(self, queues: dict[str, list]) -> None:
        self.queues = {k: list(v) for k, v in queues.items()}
        self.calls: list[tuple[str, str]] = []

    async def complete_json(self, system_prompt, user_prompt, schema, model=None, temperature=0.0):
        self.calls.append((schema.__name__, user_prompt))
        q = self.queues.get(schema.__name__)
        if not q:
            raise AssertionError(f"FakeLLM 没有为 {schema.__name__} 准备响应")
        item = q.pop(0)
        return LLMResult(data=item, model=model or "fake-model", input_tokens=10, output_tokens=5)


def make_diff(path: str, lines: list[str]) -> str:
    body = "\n".join(lines)
    return (
        f"diff --git a/{path} b/{path}\n"
        f"--- a/{path}\n"
        f"+++ b/{path}\n"
        f"@@ -1,1 +1,{max(1, len(lines))} @@\n"
        f"{body}\n"
    )


class ReviewGraphTest(unittest.IsolatedAsyncioTestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory(prefix="graph-ws-")
        self.ws = Path(self.tmp.name)
        (self.ws / "app").mkdir()
        (self.ws / "app" / "config.py").write_text("import os\nAPI_KEY = 'x'\ndef load():\n    pass\n")
        (self.ws / "app" / "main.py").write_text("def run():\n    return 1\n")

    def tearDown(self) -> None:
        self.tmp.cleanup()

    async def test_full_flow_redaction_cache_and_critic(self) -> None:
        secret = "sk-" + "AbCdEfGh12345678"
        diff = make_diff(
            "app/config.py",
            [
                " import os",
                f'+API_KEY = "{secret}"',
                " def load():",
            ],
        ) + make_diff("app/main.py", ["+def run():", "+    return 1"])

        llm = FakeLLM(
            {
                "ToolDecision": [
                    ToolDecision(
                        need_more=True,
                        tool_name="read_file_range",
                        arguments={"path": "app/config.py", "start_line": 1, "end_line": 2},
                        reason="查看完整上下文",
                    ),
                    # 重复调用相同工具+参数：应命中缓存，不再执行
                    ToolDecision(
                        need_more=True,
                        tool_name="read_file_range",
                        arguments={"path": "app/config.py", "start_line": 1, "end_line": 2},
                        reason="再次查看",
                    ),
                    ToolDecision(need_more=False, reason="信息足够"),
                ],
                "DraftReview": [
                    DraftReview(
                        summary="发现硬编码密钥等问题",
                        findings=[
                            DraftFinding(
                                file_path="app/config.py",
                                line=2,
                                category="security",
                                severity="HIGH",
                                title="硬编码密钥",
                                message="不应硬编码 API Key",
                                confidence=0.9,
                            ),
                            DraftFinding(
                                file_path="app/main.py",
                                line=1,
                                category="naming",
                                severity="LOW",
                                title="变量命名建议",
                                message="建议改名",
                                confidence=0.95,
                            ),
                            DraftFinding(
                                file_path="app/main.py",
                                line=1,
                                category="bug",
                                severity="MEDIUM",
                                title="无证据猜测",
                                message="可能有问题",
                                confidence=0.6,
                            ),
                        ],
                    )
                ],
                "CriticReview": [
                    CriticReview(
                        decisions=[
                            CriticDecision(index=0, keep=True),
                            CriticDecision(index=1, keep=True),  # LLM 想保留，但被确定性规则剔除
                            CriticDecision(index=2, keep=True),  # 置信度 < 0.75 被剔除
                        ]
                    )
                ],
            }
        )
        graph = build_review_graph(llm, max_tool_rounds=6)
        state = await graph.ainvoke(
            {
                "repo_full_name": "owner/repo",
                "pr_number": 1,
                "head_sha": "abc123",
                "workspace_path": str(self.ws),
                "diff_text": diff,
            }
        )

        # Preprocess：脱敏 + 合法行号映射
        self.assertNotIn(secret, state["diff_text"])
        self.assertIn("[REDACTED_SECRET]", state["diff_text"])
        self.assertIn("app/config.py", state["valid_right_lines"])
        self.assertIn(2, state["valid_right_lines"]["app/config.py"])
        self.assertTrue(any(f["severity"] == "CRITICAL" for f in state["security_findings"]))

        # ContextExplorer：重复调用命中缓存，硬上限内结束
        self.assertEqual(state["tool_rounds"], 2)
        self.assertEqual(len(state["context"]), 2)
        self.assertTrue(state["context"][1].get("cached"))
        self.assertEqual(len(state["tool_cache"]), 1)
        self.assertIn("app/config.py", state["context"][0]["result"])

        # CriticFilter：剔除命名建议与低置信度猜测，保留真实问题 + 本地安全告警
        titles = [f["title"] for f in state["final_findings"]]
        self.assertIn("硬编码密钥", titles)
        self.assertNotIn("变量命名建议", titles)
        self.assertNotIn("无证据猜测", titles)
        self.assertTrue(any(f["severity"] == "CRITICAL" for f in state["final_findings"]))
        self.assertFalse(state["lgtm"])
        self.assertTrue(state["summary"])

        # Token 用量累计：explorer 3 次 + draft 1 次 + critic 1 次
        self.assertEqual(state["token_usage"]["input_tokens"], 50)
        self.assertEqual(state["token_usage"]["output_tokens"], 25)

    async def test_tool_rounds_hard_limit_and_lgtm(self) -> None:
        diff = make_diff("app/main.py", ["+def run():", "+    return 1"])
        tool_decisions = [
            ToolDecision(
                need_more=True,
                tool_name="read_file_range",
                arguments={"path": "app/main.py", "start_line": 1, "end_line": i + 1},
            )
            for i in range(10)
        ]
        llm = FakeLLM(
            {
                "ToolDecision": tool_decisions,
                "DraftReview": [DraftReview(summary="", findings=[])],
            }
        )
        graph = build_review_graph(llm, max_tool_rounds=6)
        state = await graph.ainvoke(
            {
                "repo_full_name": "owner/repo",
                "pr_number": 2,
                "head_sha": "def456",
                "workspace_path": str(self.ws),
                "diff_text": diff,
            }
        )
        self.assertEqual(state["tool_rounds"], 6)
        self.assertEqual(len(state["context"]), 6)
        explorer_calls = [c for c in llm.calls if c[0] == "ToolDecision"]
        self.assertEqual(len(explorer_calls), 6)
        self.assertTrue(state["lgtm"])
        self.assertEqual(state["summary"], "LGTM")
        self.assertEqual(state["final_findings"], [])
        # draft findings 为空时不调用 Critic
        self.assertFalse(any(c[0] == "CriticReview" for c in llm.calls))

    async def test_security_findings_keep_lgtm_false(self) -> None:
        secret = "sk-" + "AbCdEfGh12345678"
        diff = make_diff("app/config.py", [f'+KEY = "{secret}"'])
        llm = FakeLLM(
            {
                "ToolDecision": [ToolDecision(need_more=False)],
                "DraftReview": [DraftReview(summary="", findings=[])],
            }
        )
        graph = build_review_graph(llm)
        state = await graph.ainvoke(
            {
                "repo_full_name": "owner/repo",
                "pr_number": 3,
                "head_sha": "aaa",
                "workspace_path": str(self.ws),
                "diff_text": diff,
            }
        )
        self.assertFalse(state["lgtm"])
        self.assertTrue(any(f["severity"] == "CRITICAL" for f in state["final_findings"]))

    async def test_sandbox_report_injected_into_prompts(self) -> None:
        diff = make_diff("app/main.py", ["+def run():", "+    return 1"])
        llm = FakeLLM(
            {
                "ToolDecision": [ToolDecision(need_more=False)],
                "DraftReview": [DraftReview(summary="测试失败根因", findings=[])],
            }
        )
        graph = build_review_graph(llm)
        report = "退出码：1\n--- FAIL: TestRun\npanic: boom"
        state = await graph.ainvoke(
            {
                "repo_full_name": "owner/repo",
                "pr_number": 4,
                "head_sha": "bbb",
                "workspace_path": str(self.ws),
                "diff_text": diff,
                "sandbox_report": report,
            }
        )
        self.assertEqual(state["sandbox_report"], report)
        prompts = [user for _, user in llm.calls]
        self.assertTrue(all("沙箱单测/Linter 失败报告" in p and "TestRun" in p for p in prompts))

    async def test_postgres_checkpoint_persistence(self) -> None:
        dsn = os.environ.get(
            "POSTGRES_DSN",
            "postgres://pr_review:pr_review@localhost:5432/pr_review?sslmode=disable",
        )
        try:
            import psycopg

            with psycopg.connect(dsn, connect_timeout=3):
                pass
        except Exception as exc:  # noqa: BLE001
            self.skipTest(f"PostgreSQL 不可用：{exc}")

        diff = make_diff("app/main.py", ["+def run():", "+    return 1"])
        llm = FakeLLM(
            {
                "ToolDecision": [ToolDecision(need_more=False)],
                "DraftReview": [DraftReview(summary="", findings=[])],
            }
        )
        thread_id = f"test-{uuid.uuid4()}"
        config = {"configurable": {"thread_id": thread_id}}
        async with open_checkpointer(dsn) as saver:
            graph = build_review_graph(llm, checkpointer=saver)
            result = await graph.ainvoke(
                {
                    "repo_full_name": "owner/repo",
                    "pr_number": 4,
                    "head_sha": "bbb",
                    "workspace_path": str(self.ws),
                    "diff_text": diff,
                },
                config,
            )
            self.assertTrue(result["lgtm"])

            snapshot = await graph.aget_state(config)
            self.assertEqual(snapshot.values["summary"], "LGTM")
            self.assertEqual(snapshot.values["head_sha"], "bbb")
            tup = await saver.aget_tuple(config)
            self.assertIsNotNone(tup)


if __name__ == "__main__":
    unittest.main()
