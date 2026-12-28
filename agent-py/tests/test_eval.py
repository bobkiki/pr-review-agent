import json
import tempfile
import unittest
from contextlib import contextmanager
from pathlib import Path

from app.graph import CriticDecision, CriticReview, DraftFinding, DraftReview, ToolDecision
from app.llm import LLMResult
from eval.metrics import evaluate_predictions, is_finding_match, summarize
from eval.runner import (
    BaselineFinding,
    BaselineReview,
    EvalConfig,
    EvalSample,
    load_samples,
    render_markdown_report,
    run_eval,
    write_reports,
)


class FakeEvalLLM:
    """根据 schema 返回固定结果，并记录调用次数与 token 用量。"""

    def __init__(self) -> None:
        self.calls: list[str] = []

    async def complete_json(self, system_prompt, user_prompt, schema, model=None, temperature=0.0):
        self.calls.append(schema.__name__)
        if schema is BaselineReview:
            data = BaselineReview(
                summary="baseline",
                findings=[
                    BaselineFinding(
                        file_path="app/main.py", line=99, title="误报", message="位置不对", confidence=0.9
                    )
                ],
            )
        elif schema is ToolDecision:
            data = ToolDecision(need_more=False, reason="信息足够")
        elif schema is DraftReview:
            data = DraftReview(
                summary="发现两个问题",
                findings=[
                    DraftFinding(
                        file_path="app/main.py", line=2, category="bug", severity="HIGH",
                        title="除零风险", message="return 1 / 0", confidence=0.95,
                    ),
                    DraftFinding(
                        file_path="app/other.py", line=5, category="bug", severity="MEDIUM",
                        title="无关猜测", message="猜测", confidence=0.9,
                    ),
                ],
            )
        elif schema is CriticReview:
            data = CriticReview(
                decisions=[
                    CriticDecision(index=0, keep=True),
                    CriticDecision(index=1, keep=True),
                ]
            )
        else:
            raise AssertionError(f"unexpected schema {schema.__name__}")
        return LLMResult(data=data, model=model or "fake", input_tokens=100, output_tokens=20)


class FakeWorkspaceProvider:
    def __init__(self, path: Path) -> None:
        self.path = path

    @contextmanager
    def checkout(self, sample):
        yield self.path


def fixture_sample() -> EvalSample:
    diff = (
        "diff --git a/app/main.py b/app/main.py\n"
        "--- a/app/main.py\n"
        "+++ b/app/main.py\n"
        "@@ -1,1 +1,2 @@\n"
        " def run():\n"
        "+    return 1 / 0\n"
    )
    return EvalSample(
        id="fixture-1",
        repo="demo/repo",
        repo_url="https://example.com/demo/repo.git",
        fix_commit="fixsha",
        base_commit="basesha",
        fix_summary="fix division by zero",
        root_cause="return 1 / 0",
        diff_text=diff,
        bug_files=["app/main.py"],
        bug_lines={"app/main.py": [2]},
    )


class EvalMetricsTest(unittest.TestCase):
    def test_finding_match_path_and_tolerance(self) -> None:
        bug_lines = {"src/a.py": [10, 11]}
        self.assertTrue(is_finding_match({"file_path": "src/a.py", "line": 13}, bug_lines, tolerance=3))
        self.assertTrue(is_finding_match({"file_path": "./src/a.py", "line": 10}, bug_lines, tolerance=3))
        self.assertTrue(is_finding_match({"file_path": "b/src/a.py", "line": 8}, bug_lines, tolerance=3))
        self.assertFalse(is_finding_match({"file_path": "src/a.py", "line": 15}, bug_lines, tolerance=3))
        self.assertFalse(is_finding_match({"file_path": "src/a.py", "line": 0}, bug_lines, tolerance=3))
        self.assertFalse(is_finding_match({"file_path": "src/b.py", "line": 10}, bug_lines, tolerance=3))

    def test_evaluate_and_summarize(self) -> None:
        preds = [
            {"file_path": "src/a.py", "line": 10},
            {"file_path": "src/a.py", "line": 50},
            {"file_path": "src/b.py", "line": 1},
        ]
        rec = evaluate_predictions("s1", preds, {"src/a.py": [10]}, tolerance=3)
        self.assertTrue(rec.hit)
        self.assertEqual(rec.matched, 1)
        self.assertEqual(rec.total_predictions, 3)
        rec.duration_sec = 2.0
        rec.input_tokens = 100
        rec.output_tokens = 50
        rec.cost_cny = 0.01
        rec2 = evaluate_predictions("s2", [], {"src/a.py": [10]}, tolerance=3)
        rec2.duration_sec = 4.0
        rec2.error = "boom"
        summary = summarize([rec, rec2])
        self.assertEqual(summary["samples"], 2)
        self.assertAlmostEqual(summary["recall"], 0.5)
        self.assertAlmostEqual(summary["precision"], 1 / 3)
        self.assertAlmostEqual(summary["avg_duration_sec"], 3.0)
        self.assertAlmostEqual(summary["avg_cost_cny"], 0.005)
        self.assertEqual(summary["errors"], 1)

    def test_dataset_integrity(self) -> None:
        samples = load_samples()
        self.assertGreaterEqual(len(samples), 30)
        self.assertLessEqual(len(samples), 50)
        ids = [s.id for s in samples]
        self.assertEqual(len(ids), len(set(ids)))
        for s in samples:
            self.assertIn("@@", s.diff_text)
            self.assertTrue(s.bug_files)
            self.assertTrue(s.bug_lines)
            self.assertEqual(len(s.base_commit), 40)
            self.assertEqual(len(s.fix_commit), 40)
            self.assertTrue(s.root_cause.strip())
            for path in s.bug_files:
                self.assertIn(path, s.bug_lines)
                self.assertTrue(s.bug_lines[path])


class EvalRunnerTest(unittest.IsolatedAsyncioTestCase):
    async def test_run_eval_baseline_vs_full_and_report(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ws = Path(tmp) / "ws"
            (ws / "app").mkdir(parents=True)
            (ws / "app" / "main.py").write_text("def run():\n    return 1 / 0\n")
            (ws / "app" / "other.py").write_text("x = 1\n")

            sample = fixture_sample()
            llm = FakeEvalLLM()
            provider = FakeWorkspaceProvider(ws)
            cfg = EvalConfig(mode="both", model="fake", line_tolerance=3)
            result = await run_eval([sample], llm, provider, cfg)

            b = result.summary["baseline"]
            f = result.summary["full"]
            self.assertEqual(b["samples"], 1)
            self.assertEqual(b["hits"], 0)
            self.assertEqual(b["recall"], 0.0)
            self.assertEqual(b["precision"], 0.0)
            self.assertEqual(b["total_input_tokens"], 100)
            self.assertAlmostEqual(b["avg_cost_cny"], (100 * 2 + 20 * 8) / 1_000_000)

            self.assertEqual(f["samples"], 1)
            self.assertEqual(f["hits"], 1)
            self.assertEqual(f["recall"], 1.0)
            self.assertEqual(f["total_findings"], 2)
            self.assertEqual(f["matched_findings"], 1)
            self.assertAlmostEqual(f["precision"], 0.5)
            self.assertEqual(f["total_input_tokens"], 300)
            self.assertEqual(f["total_output_tokens"], 60)
            self.assertAlmostEqual(f["avg_cost_cny"], 3 * (100 * 2 + 20 * 8) / 1_000_000)

            # 调用链：baseline 1 次 + full (ToolDecision + DraftReview + CriticReview)
            self.assertEqual(llm.calls.count("BaselineReview"), 1)
            self.assertEqual(llm.calls.count("ToolDecision"), 1)
            self.assertEqual(llm.calls.count("DraftReview"), 1)
            self.assertEqual(llm.calls.count("CriticReview"), 1)

            md = render_markdown_report(result)
            self.assertIn("Baseline", md)
            self.assertIn("Full Agent", md)
            self.assertIn("100.0%", md)
            self.assertIn("50.0%", md)

            json_path, md_path = write_reports(result, Path(tmp) / "out", tag="unit")
            self.assertTrue(json_path.exists() and md_path.exists())
            saved = json.loads(json_path.read_text(encoding="utf-8"))
            self.assertEqual(saved["summary"]["full"]["recall"], 1.0)
            self.assertEqual(saved["summary"]["baseline"]["recall"], 0.0)
            self.assertIn("fixture-1", md_path.read_text(encoding="utf-8"))

    async def test_run_eval_records_errors(self) -> None:
        class BrokenLLM:
            async def complete_json(self, *args, **kwargs):
                raise RuntimeError("llm down")

        with tempfile.TemporaryDirectory() as tmp:
            sample = fixture_sample()
            provider = FakeWorkspaceProvider(Path(tmp))
            cfg = EvalConfig(mode="both", model="fake")
            result = await run_eval([sample], BrokenLLM(), provider, cfg)
            for mode in ("baseline", "full"):
                s = result.summary[mode]
                self.assertEqual(s["errors"], 1)
                self.assertEqual(s["hits"], 0)
                self.assertEqual(s["recall"], 0.0)
