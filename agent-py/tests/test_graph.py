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
                                confidence=0.3,
                            ),
                        ],
                    )
                ],
                "CriticReview": [
                    CriticReview(
                        decisions=[
                            CriticDecision(index=0, keep=True),
                            CriticDecision(index=1, keep=True),  # LLM 想保留，但被确定性规则剔除
                            CriticDecision(index=2, keep=True),  # 置信度 < 0.5 被剔除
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
        # Critic 决策明细可诊断：命名建议被规则剔除、低置信度被阈值剔除
        outcomes = {d["title"]: d["outcome"] for d in state["critic_decisions"]}
        self.assertEqual(outcomes["硬编码密钥"], "kept")
        self.assertEqual(outcomes["变量命名建议"], "dropped_by_category")
        self.assertEqual(outcomes["无证据猜测"], "dropped_by_confidence")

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

    async def test_tool_output_redacts_disk_secrets_and_streams_steps(self) -> None:
        disk_secret = "sk-" + "DiskOnlySecret123456789"
        (self.ws / "app" / "config.py").write_text(
            f'import os\nSAFE = 1\nDISK_KEY = "{disk_secret}"\n'
        )
        diff = make_diff("app/config.py", [" import os", "+SAFE = 2"])
        llm = FakeLLM(
            {
                "ToolDecision": [
                    ToolDecision(
                        need_more=True,
                        tool_name="read_file_range",
                        arguments={"path": "app/config.py", "start_line": 1, "end_line": 3},
                    ),
                    ToolDecision(need_more=False),
                ],
                "DraftReview": [DraftReview(summary="", findings=[])],
            }
        )
        graph = build_review_graph(llm, max_tool_rounds=4)
        observed_nodes: list[str] = []
        final_state: dict = {}
        async for update in graph.astream(
            {
                "repo_full_name": "owner/repo",
                "pr_number": 9,
                "head_sha": "ccc",
                "workspace_path": str(self.ws),
                "diff_text": diff,
            },
            stream_mode="updates",
        ):
            for node_name, delta in update.items():
                observed_nodes.append(node_name)
                if isinstance(delta, dict):
                    final_state.update(delta)

        # 验证显式条件边节点顺序：单步决策 -> 工具执行 -> 再决策 -> Draft -> Critic
        self.assertEqual(
            observed_nodes,
            ["preprocess", "context_explorer", "tool_executor", "context_explorer", "draft_reviewer", "critic_filter"],
        )
        # 磁盘上未出现在 Diff 中的密钥通过工具读取后也必须被 DLP 脱敏，绝不进入状态或 Prompt
        self.assertNotIn(disk_secret, json.dumps(final_state, ensure_ascii=False))
        self.assertIn("[REDACTED_SECRET]", final_state["context"][0]["result"])
        for _, prompt in llm.calls:
            self.assertNotIn(disk_secret, prompt)

    async def test_pre_redacted_diff_keeps_security_findings(self) -> None:
        from app.secret_redactor import redact_diff

        secret = "sk-" + "LiveSecretKey9876543210"
        raw = make_diff("app/config.py", [f'+KEY = "{secret}"'])
        redaction = redact_diff(raw)
        security = [f.as_review_finding() for f in redaction.findings]
        llm = FakeLLM(
            {
                "ToolDecision": [ToolDecision(need_more=False)],
                "DraftReview": [DraftReview(summary="", findings=[])],
            }
        )
        graph = build_review_graph(llm)
        result = await graph.ainvoke(
            {
                "repo_full_name": "owner/repo",
                "pr_number": 11,
                "head_sha": "eee",
                "workspace_path": str(self.ws),
                "diff_text": redaction.redacted_text,
                "pre_redacted": True,
                "security_findings": security,
            }
        )
        self.assertNotIn(secret, json.dumps(result, ensure_ascii=False))
        self.assertEqual(len(result["final_findings"]), 1)
        self.assertEqual(result["final_findings"][0]["category"], "security")
        self.assertFalse(result["lgtm"])

    async def test_checkpoint_mid_flight_true_resume(self) -> None:
        from langgraph.checkpoint.memory import InMemorySaver

        diff = make_diff("app/main.py", ["+def run():", "+    return 1"])

        class CrashOnceLLM(FakeLLM):
            def __init__(self, queues: dict[str, list]) -> None:
                super().__init__(queues)
                self.crashed = False

            async def complete_json(self, system_prompt, user_prompt, schema, model=None, temperature=0.0):
                # 第 1 轮工具已执行落 Checkpoint 后，在第 2 次探索决策时模拟进程崩溃
                if schema.__name__ == "ToolDecision" and len(self.calls) == 1 and not self.crashed:
                    self.crashed = True
                    raise RuntimeError("simulated worker crash")
                return await super().complete_json(system_prompt, user_prompt, schema, model=model, temperature=temperature)

        llm = CrashOnceLLM(
            {
                "ToolDecision": [
                    ToolDecision(
                        need_more=True,
                        tool_name="read_file_range",
                        arguments={"path": "app/main.py", "start_line": 1, "end_line": 2},
                    ),
                    ToolDecision(need_more=False),
                ],
                "DraftReview": [DraftReview(summary="", findings=[])],
            }
        )
        saver = InMemorySaver()
        graph = build_review_graph(llm, checkpointer=saver, max_tool_rounds=4)
        config = {"configurable": {"thread_id": "task_resume_demo"}}

        with self.assertRaises(RuntimeError):
            await graph.ainvoke(
                {
                    "repo_full_name": "owner/repo",
                    "pr_number": 10,
                    "head_sha": "ddd",
                    "workspace_path": str(self.ws),
                    "diff_text": diff,
                },
                config,
            )

        snap = await graph.aget_state(config)
        self.assertEqual(snap.values["tool_rounds"], 1)
        self.assertEqual(snap.next, ("context_explorer",))

        # 断点续跑：传入 None 从中断节点继续执行，不重复跑 preprocess 和第 1 轮工具
        resumed = await graph.ainvoke(None, config)
        self.assertTrue(resumed["lgtm"])
        self.assertEqual(resumed["tool_rounds"], 1)
        self.assertEqual(len(llm.calls), 3)  # 第1轮决策 + 续跑后收口决策 + DraftReview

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
