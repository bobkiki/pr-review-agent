import contextlib
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from pydantic import BaseModel

from app.graph import DraftReview, ToolDecision, build_review_graph
from app.llm import LLMResult
from app.tracing import Tracer, TracedLLMClient, mask_text, sanitize


class FakeObs:
    def __init__(self, record):
        self.record = record

    def update(self, **kwargs):
        self.record["updates"].append(kwargs)

    def score_trace(self, **kwargs):
        self.record["scores"].append(kwargs)


class FakeLangfuseClient:
    def __init__(self):
        self.observations = []
        self.flushed = 0

    @contextlib.contextmanager
    def start_as_current_observation(self, **kwargs):
        record = {"kwargs": kwargs, "updates": [], "scores": []}
        self.observations.append(record)
        yield FakeObs(record)

    def flush(self):
        self.flushed += 1


class DummySchema(BaseModel):
    ok: bool = True


class FakeLLM:
    def __init__(self, responses=None, error=None):
        self.responses = list(responses or [])
        self.error = error
        self.model = "fake-model"

    async def complete_json(self, system_prompt, user_prompt, schema, model=None, temperature=0.0):
        if self.error:
            raise self.error
        data = self.responses.pop(0)
        return LLMResult(data=data, model=model or self.model, input_tokens=12, output_tokens=4)


@contextlib.contextmanager
def _noop_propagate(**kwargs):
    yield


class TracingTest(unittest.IsolatedAsyncioTestCase):
    def test_mask_and_sanitize(self):
        sk = "sk-" + "abcdefghijklmnop"
        ghp = "ghp_" + "A" * 20
        auth = "Authorization: Bearer " + "tok" + "en" + "1234567890"
        text = f"{sk} {ghp} {auth}"
        masked = mask_text(text)
        self.assertNotIn(sk, masked)
        self.assertNotIn(ghp, masked)
        self.assertNotIn("token1234567890", masked)
        self.assertIn("[REDACTED_SECRET]", masked)

        long_text = "x" * 20000
        self.assertIn("truncated", mask_text(long_text))

        sanitized = sanitize({"a": [sk], "b": {"c": ghp}, "n": 3})
        self.assertNotIn(sk, str(sanitized))
        self.assertNotIn(ghp, str(sanitized))
        self.assertEqual(sanitized["n"], 3)

    async def test_disabled_tracer_is_noop(self):
        tracer = Tracer()
        self.assertFalse(tracer.enabled)
        with tracer.trace("root") as root:
            with tracer.span("node") as span:
                span.update(output={"a": 1})
            with tracer.generation("llm", model="m") as gen:
                gen.update(output={"ok": True}, usage_details={"input": 1, "output": 1, "total": 2})
            root.update(output={"done": True})
            root.score("x", 1)
        tracer.flush()

        inner = FakeLLM(responses=[DummySchema()])
        wrapped = TracedLLMClient(inner, tracer)
        result = await wrapped.complete_json("sys", "user", DummySchema)
        self.assertTrue(result.data.ok)

    async def test_enabled_tracer_records_hierarchy_and_redacts(self):
        client = FakeLangfuseClient()
        tracer = Tracer(client=client, enabled=True)
        propagated = {}

        @contextlib.contextmanager
        def fake_propagate(**kwargs):
            propagated.update(kwargs)
            yield

        with mock.patch("app.tracing._propagate_attributes", fake_propagate):
            sk = "sk-" + "abcdefghijklmnop"
            with tracer.trace(
                "pr-review",
                input={"diff": sk},
                metadata={"repo": "owner/repo"},
                session_id="owner/repo#1",
                tags=["pr-review"],
            ) as root:
                with tracer.span("node.draft", input={"prompt": sk}) as span:
                    span.update(output={"findings": 1})
                with tracer.generation("llm.DraftReview", model="m", input={"user": sk}) as gen:
                    gen.update(
                        output={"summary": sk},
                        usage_details={"input": 10, "output": 5, "total": 15},
                        metadata={"latency_ms": 12.5},
                    )
                root.update(output={"ok": True})
                root.score("findings_count", 1)

        self.assertEqual(propagated["session_id"], "owner/repo#1")
        self.assertEqual(propagated["trace_name"], "pr-review")
        self.assertEqual(len(client.observations), 3)
        root_rec, span_rec, gen_rec = client.observations
        self.assertEqual(root_rec["kwargs"]["as_type"], "agent")
        self.assertNotIn(sk, str(root_rec["kwargs"]["input"]))
        self.assertEqual(root_rec["scores"][0]["name"], "findings_count")
        self.assertEqual(span_rec["kwargs"]["name"], "node.draft")
        self.assertNotIn(sk, str(span_rec["kwargs"]["input"]))
        self.assertEqual(gen_rec["kwargs"]["as_type"], "generation")
        self.assertEqual(gen_rec["kwargs"]["model"], "m")
        gen_update = gen_rec["updates"][0]
        self.assertEqual(gen_update["usage_details"]["total"], 15)
        self.assertNotIn(sk, str(gen_update["output"]))
        tracer.flush()
        self.assertEqual(client.flushed, 1)

    async def test_traced_llm_client_success_and_error(self):
        client = FakeLangfuseClient()
        tracer = Tracer(client=client, enabled=True)
        with mock.patch("app.tracing._propagate_attributes", _noop_propagate):
            with tracer.trace("root"):
                wrapped = TracedLLMClient(FakeLLM(responses=[DummySchema()]), tracer)
                result = await wrapped.complete_json("sys", "user", DummySchema, model="override")
        self.assertTrue(result.data.ok)
        gen_rec = client.observations[1]
        self.assertEqual(gen_rec["kwargs"]["name"], "llm.DummySchema")
        self.assertEqual(gen_rec["kwargs"]["model"], "override")
        update = gen_rec["updates"][0]
        self.assertEqual(update["usage_details"], {"input": 12, "output": 4, "total": 16})
        self.assertIn("latency_ms", update["metadata"])

        client2 = FakeLangfuseClient()
        tracer2 = Tracer(client=client2, enabled=True)
        with mock.patch("app.tracing._propagate_attributes", _noop_propagate):
            with tracer2.trace("root"):
                failing = TracedLLMClient(FakeLLM(error=RuntimeError("boom")), tracer2)
                with self.assertRaises(RuntimeError):
                    await failing.complete_json("sys", "user", DummySchema)
        gen_rec2 = client2.observations[1]
        self.assertEqual(gen_rec2["updates"][0]["level"], "ERROR")
        self.assertIn("boom", gen_rec2["updates"][0]["status_message"])

    async def test_graph_emits_node_and_tool_spans(self):
        client = FakeLangfuseClient()
        tracer = Tracer(client=client, enabled=True)
        with tempfile.TemporaryDirectory() as tmp:
            ws = Path(tmp)
            (ws / "app").mkdir()
            (ws / "app" / "main.py").write_text("def run():\n    return 1\n")
            diff = (
                "diff --git a/app/main.py b/app/main.py\n"
                "--- a/app/main.py\n"
                "+++ b/app/main.py\n"
                "@@ -1,1 +1,2 @@\n"
                " def run():\n"
                "+    return 1\n"
            )
            llm = FakeLLM(
                responses=[
                    ToolDecision(
                        need_more=True,
                        tool_name="read_file_range",
                        arguments={"path": "app/main.py", "start_line": 1, "end_line": 2},
                    ),
                    ToolDecision(need_more=False),
                    DraftReview(summary="", findings=[]),
                ]
            )
            with mock.patch("app.tracing._propagate_attributes", _noop_propagate):
                with tracer.trace("root"):
                    graph = build_review_graph(llm, tracer=tracer, max_tool_rounds=3)
                    await graph.ainvoke(
                        {
                            "repo_full_name": "owner/repo",
                            "pr_number": 1,
                            "head_sha": "abc",
                            "workspace_path": str(ws),
                            "diff_text": diff,
                        }
                    )
        names = [o["kwargs"]["name"] for o in client.observations]
        for expected in (
            "root",
            "node.preprocess",
            "node.context_explorer",
            "tool.read_file_range",
            "node.draft_reviewer",
            "node.critic_filter",
        ):
            self.assertIn(expected, names)
