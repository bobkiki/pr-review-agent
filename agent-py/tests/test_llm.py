import asyncio
import os
import unittest
from types import SimpleNamespace
from unittest import mock

from pydantic import BaseModel

from app.llm import LLMClient, LLMError


class RetryableError(Exception):
    def __init__(self, status_code: int = 429) -> None:
        super().__init__(f"status {status_code}")
        self.status_code = status_code


class Out(BaseModel):
    ok: bool
    value: str = ""


def _resp(content: str, prompt_tokens: int = 10, completion_tokens: int = 5):
    return SimpleNamespace(
        choices=[SimpleNamespace(message=SimpleNamespace(content=content))],
        usage=SimpleNamespace(prompt_tokens=prompt_tokens, completion_tokens=completion_tokens),
    )


class FakeCompletions:
    def __init__(self, responses) -> None:
        self.responses = list(responses)
        self.calls: list[dict] = []

    async def create(self, **kwargs):
        self.calls.append(kwargs)
        item = self.responses.pop(0)
        if isinstance(item, Exception):
            raise item
        return item


class FakeOpenAI:
    def __init__(self, responses) -> None:
        self.chat = SimpleNamespace(completions=FakeCompletions(responses))


class LLMClientTest(unittest.IsolatedAsyncioTestCase):
    async def test_retry_with_exponential_backoff(self) -> None:
        fake = FakeOpenAI([RetryableError(429), _resp('{"ok": true, "value": "yes"}')])
        client = LLMClient(
            api_key="x", model="primary", max_retries=3, backoff_base=0.01, client=fake
        )
        result = await client.complete_json("sys", "user", Out)
        self.assertTrue(result.data.ok)
        self.assertEqual(result.data.value, "yes")
        self.assertEqual(result.model, "primary")
        self.assertEqual(len(fake.chat.completions.calls), 2)
        self.assertEqual(result.input_tokens, 10)

    async def test_fallback_model(self) -> None:
        fake = FakeOpenAI(
            [
                RetryableError(503),
                RetryableError(503),
                _resp('{"ok": true, "value": "fallback"}'),
            ]
        )
        client = LLMClient(
            api_key="x",
            model="primary",
            fallback_model="backup",
            max_retries=2,
            backoff_base=0.01,
            client=fake,
        )
        result = await client.complete_json("sys", "user", Out)
        self.assertEqual(result.model, "backup")
        self.assertEqual(result.data.value, "fallback")
        models = [c["model"] for c in fake.chat.completions.calls]
        self.assertEqual(models, ["primary", "primary", "backup"])

    async def test_json_repair_retry(self) -> None:
        fake = FakeOpenAI([_resp("not json at all"), _resp('{"ok": true, "value": "fixed"}')])
        client = LLMClient(api_key="x", model="primary", backoff_base=0.01, client=fake)
        result = await client.complete_json("sys", "user", Out)
        self.assertEqual(result.data.value, "fixed")
        calls = fake.chat.completions.calls
        self.assertEqual(len(calls), 2)
        self.assertIn("JSON Schema", calls[1]["messages"][-1]["content"])
        self.assertEqual(result.input_tokens, 20)
        self.assertEqual(result.output_tokens, 10)

    async def test_schema_validation_error_repair_then_fail(self) -> None:
        fake = FakeOpenAI([_resp('{"value": "missing ok"}'), _resp('{"value": "still missing"}')])
        client = LLMClient(api_key="x", model="primary", backoff_base=0.01, client=fake)
        with self.assertRaises(LLMError):
            await client.complete_json("sys", "user", Out)

    async def test_markdown_fence_stripped(self) -> None:
        fake = FakeOpenAI([_resp('```json\n{"ok": true, "value": "fenced"}\n```')])
        client = LLMClient(api_key="x", model="primary", backoff_base=0.01, client=fake)
        result = await client.complete_json("sys", "user", Out)
        self.assertEqual(result.data.value, "fenced")

    async def test_reasoning_effort_passthrough(self) -> None:
        fake = FakeOpenAI([_resp('{"ok": true, "value": "low"}')])
        with mock.patch.dict(os.environ, {"LLM_REASONING_EFFORT": "low"}):
            client = LLMClient(api_key="x", model="primary", client=fake)
            result = await client.complete_json("sys", "user", Out)
        self.assertEqual(result.data.value, "low")
        self.assertEqual(fake.chat.completions.calls[0].get("reasoning_effort"), "low")

        fake2 = FakeOpenAI([_resp('{"ok": true}')])
        with mock.patch.dict(os.environ, {}, clear=False):
            os.environ.pop("LLM_REASONING_EFFORT", None)
            client2 = LLMClient(api_key="x", model="primary", client=fake2)
            await client2.complete_json("sys", "user", Out)
        self.assertNotIn("reasoning_effort", fake2.chat.completions.calls[0])

    async def test_all_models_fail(self) -> None:
        fake = FakeOpenAI([RetryableError(500), RetryableError(500)])
        client = LLMClient(
            api_key="x", model="primary", fallback_model="backup", max_retries=1, backoff_base=0.01, client=fake
        )
        with self.assertRaises(LLMError):
            await client.complete_json("sys", "user", Out)


if __name__ == "__main__":
    unittest.main()
