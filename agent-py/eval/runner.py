"""M4.1 自动化离线评测流水线：Baseline（裸塞 Diff） vs Full Agent（跨文件工具 + Critic）。"""

from __future__ import annotations

import argparse
import asyncio
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
from contextlib import contextmanager
from dataclasses import asdict, dataclass, field
from datetime import datetime
from pathlib import Path
from typing import Any, Callable, Iterator

from pydantic import BaseModel, Field

ROOT = Path(__file__).resolve().parents[1]
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

from app.graph import build_review_graph  # noqa: E402
from app.llm import LLMClient  # noqa: E402
from app.tracing import TracedLLMClient, get_tracer  # noqa: E402
from eval.metrics import SampleMetrics, evaluate_predictions, summarize  # noqa: E402

DEFAULT_DATASET = Path(__file__).resolve().parent / "dataset" / "samples.jsonl"
DEFAULT_CACHE_DIR = Path(__file__).resolve().parent / ".cache" / "repos"
DEFAULT_RESULTS_DIR = Path(__file__).resolve().parent / "results"


@dataclass
class EvalSample:
    id: str
    repo: str
    repo_url: str
    fix_commit: str
    base_commit: str
    fix_summary: str
    root_cause: str
    diff_text: str
    bug_files: list[str]
    bug_lines: dict[str, list[int]]
    fix_date: str = ""
    changed_files: list[str] = field(default_factory=list)

    @classmethod
    def from_dict(cls, data: dict[str, Any]) -> "EvalSample":
        return cls(
            id=str(data["id"]),
            repo=str(data["repo"]),
            repo_url=str(data.get("repo_url") or f"https://github.com/{data['repo']}.git"),
            fix_commit=str(data["fix_commit"]),
            base_commit=str(data["base_commit"]),
            fix_summary=str(data.get("fix_summary", "")),
            root_cause=str(data.get("root_cause", "")),
            diff_text=str(data["diff_text"]),
            bug_files=list(data.get("bug_files", [])),
            bug_lines={str(k): [int(x) for x in v] for k, v in data.get("bug_lines", {}).items()},
            fix_date=str(data.get("fix_date", "")),
            changed_files=list(data.get("changed_files", [])),
        )


def load_samples(path: Path | str = DEFAULT_DATASET) -> list[EvalSample]:
    samples: list[EvalSample] = []
    with Path(path).open("r", encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if line:
                samples.append(EvalSample.from_dict(json.loads(line)))
    return samples


# ---------- Baseline：单次裸塞 Diff ----------


class BaselineFinding(BaseModel):
    file_path: str
    line: int = 0
    severity: str = "MEDIUM"
    category: str = "bug"
    title: str
    message: str = ""
    suggestion: str = ""
    confidence: float = 0.5


class BaselineReview(BaseModel):
    summary: str = ""
    findings: list[BaselineFinding] = Field(default_factory=list)


BASELINE_SYSTEM = (
    "你是一位代码审查专家。请仅根据下面提供的 PR Diff 找出真实的 Bug、安全漏洞、并发或性能问题。"
    "不要提出命名/风格/格式建议；每条问题必须给出仓库相对文件路径与右侧新文件行号。"
    "只返回 JSON：{\"summary\": string, \"findings\": [{\"file_path\": string, \"line\": int, "
    "\"severity\": \"LOW\"|\"MEDIUM\"|\"HIGH\"|\"CRITICAL\", \"category\": string, "
    "\"title\": string, \"message\": string, \"suggestion\": string, \"confidence\": float(0-1)}]}。"
)


async def run_baseline(
    sample: EvalSample,
    llm: LLMClient,
    model: str | None = None,
) -> tuple[list[dict[str, Any]], int, int]:
    user_prompt = (
        f"仓库：{sample.repo}\n"
        f"PR Diff（Unified Diff）：\n{sample.diff_text}\n"
    )
    result = await llm.complete_json(BASELINE_SYSTEM, user_prompt, BaselineReview, model=model)
    review: BaselineReview = result.data  # type: ignore[assignment]
    predictions = [f.model_dump() for f in review.findings]
    return predictions, int(result.input_tokens or 0), int(result.output_tokens or 0)


# ---------- Full Agent：跨文件工具 + Critic 反思 ----------


class GitWorkspaceProvider:
    """从本地缓存仓库按 base_commit 检出只读快照（git worktree）。"""

    def __init__(self, cache_dir: Path | str = DEFAULT_CACHE_DIR, timeout: float = 180.0) -> None:
        self.cache_dir = Path(cache_dir)
        self.timeout = timeout

    def _run(self, args: list[str], cwd: Path | None = None) -> str:
        env = os.environ.copy()
        env.update({"GIT_TERMINAL_PROMPT": "0", "GIT_ASKPASS": "true"})
        proc = subprocess.run(
            ["git", *args],
            cwd=str(cwd) if cwd else None,
            capture_output=True,
            text=True,
            errors="replace",
            timeout=self.timeout,
            env=env,
        )
        if proc.returncode != 0:
            raise RuntimeError(f"git {' '.join(args[:4])} 失败: {proc.stderr.strip()[:300]}")
        return proc.stdout

    def ensure_repo(self, sample: EvalSample) -> Path:
        repo_dir = self.cache_dir / sample.repo.replace("/", "__")
        if not repo_dir.exists():
            self.cache_dir.mkdir(parents=True, exist_ok=True)
            self._run(["clone", "--quiet", sample.repo_url, str(repo_dir)])
        try:
            self._run(["-C", str(repo_dir), "cat-file", "-e", f"{sample.base_commit}^{{commit}}"])
        except RuntimeError:
            self._run(["-C", str(repo_dir), "fetch", "--quiet", "origin", sample.base_commit])
        return repo_dir

    @contextmanager
    def checkout(self, sample: EvalSample) -> Iterator[Path]:
        repo_dir = self.ensure_repo(sample)
        tmp_root = Path(tempfile.mkdtemp(prefix="pr-review-eval-"))
        worktree = tmp_root / "repo"
        try:
            self._run(
                ["-C", str(repo_dir), "worktree", "add", "--detach", "--quiet", str(worktree), sample.base_commit]
            )
            yield worktree
        finally:
            try:
                self._run(["-C", str(repo_dir), "worktree", "remove", "--force", str(worktree)])
            except Exception:  # noqa: BLE001
                pass
            shutil.rmtree(tmp_root, ignore_errors=True)


async def run_full_agent(
    sample: EvalSample,
    llm: LLMClient,
    workspace_path: Path | str,
    model: str | None = None,
    max_tool_rounds: int = 4,
) -> tuple[list[dict[str, Any]], int, int, dict[str, Any]]:
    graph = build_review_graph(llm, max_tool_rounds=max_tool_rounds)
    state = await graph.ainvoke(
        {
            "repo_full_name": sample.repo,
            "pr_number": 0,
            "head_sha": sample.base_commit,
            "workspace_path": str(workspace_path),
            "diff_text": sample.diff_text,
            "model": model or "",
        }
    )
    findings = list(state.get("final_findings", []))
    usage = state.get("token_usage", {}) or {}
    diagnostics = {
        "draft_findings": list(state.get("draft_findings", []) or []),
        "critic_decisions": list(state.get("critic_decisions", []) or []),
        "security_findings_count": len(state.get("security_findings", []) or []),
        "tool_rounds": int(state.get("tool_rounds", 0) or 0),
        "context_entries": len(state.get("context", []) or []),
    }
    return (
        findings,
        int(usage.get("input_tokens", 0) or 0),
        int(usage.get("output_tokens", 0) or 0),
        diagnostics,
    )


def compute_cost_cny(
    input_tokens: int,
    output_tokens: int,
    input_price_per_million: float = 2.0,
    output_price_per_million: float = 8.0,
) -> float:
    return (input_tokens * input_price_per_million + output_tokens * output_price_per_million) / 1_000_000.0


@dataclass
class EvalConfig:
    mode: str = "both"  # both | baseline | full
    model: str | None = None
    limit: int = 0
    line_tolerance: int = 3
    max_tool_rounds: int = 4
    input_price_per_million: float = 2.0
    output_price_per_million: float = 8.0
    # 单次评测调用的硬超时（秒），0 表示不限制；超时按样本错误记录并继续下一条
    sample_timeout_sec: float = 120.0


@dataclass
class EvalResult:
    generated_at: str
    config: dict[str, Any]
    summary: dict[str, Any]
    samples: list[dict[str, Any]]

    def to_dict(self) -> dict[str, Any]:
        return asdict(self)


async def run_eval(
    samples: list[EvalSample],
    llm: LLMClient,
    workspace_provider: Any,
    config: EvalConfig | None = None,
    progress: Callable[[str], None] | None = None,
) -> EvalResult:
    cfg = config or EvalConfig()
    if cfg.limit and cfg.limit > 0:
        samples = samples[: cfg.limit]
    tracer = get_tracer()
    traced_llm: Any = TracedLLMClient(llm, tracer) if tracer.enabled else llm

    baseline_records: list[SampleMetrics] = []
    full_records: list[SampleMetrics] = []
    sample_results: list[dict[str, Any]] = []

    async def call_with_timeout(coro):
        if cfg.sample_timeout_sec and cfg.sample_timeout_sec > 0:
            return await asyncio.wait_for(coro, timeout=cfg.sample_timeout_sec)
        return await coro

    for idx, sample in enumerate(samples, 1):
        if progress:
            progress(f"[{idx}/{len(samples)}] {sample.id} ({sample.repo})", flush=True)
        entry: dict[str, Any] = {"id": sample.id, "repo": sample.repo, "fix_summary": sample.fix_summary}

        if cfg.mode in ("both", "baseline"):
            t0 = time.perf_counter()
            err: str | None = None
            preds: list[dict[str, Any]] = []
            in_tok = out_tok = 0
            try:
                with tracer.trace(
                    name="eval.baseline",
                    input={"sample_id": sample.id, "repo": sample.repo},
                    metadata={"mode": "baseline", "model": cfg.model or ""},
                    session_id=sample.id,
                    tags=["eval", "baseline"],
                ):
                    preds, in_tok, out_tok = await call_with_timeout(
                        run_baseline(sample, traced_llm, model=cfg.model)
                    )
            except Exception as exc:  # noqa: BLE001
                err = f"{type(exc).__name__}: {exc}"
            elapsed = time.perf_counter() - t0
            rec = evaluate_predictions(sample.id, preds, sample.bug_lines, tolerance=cfg.line_tolerance)
            rec.duration_sec = elapsed
            rec.input_tokens = in_tok
            rec.output_tokens = out_tok
            rec.cost_cny = compute_cost_cny(
                in_tok, out_tok, cfg.input_price_per_million, cfg.output_price_per_million
            )
            rec.error = err
            baseline_records.append(rec)
            entry["baseline"] = rec.to_dict()

        if cfg.mode in ("both", "full"):
            t0 = time.perf_counter()
            err = None
            preds = []
            diagnostics: dict[str, Any] = {}
            in_tok = out_tok = 0
            try:
                with tracer.trace(
                    name="eval.full_agent",
                    input={"sample_id": sample.id, "repo": sample.repo},
                    metadata={"mode": "full", "model": cfg.model or ""},
                    session_id=sample.id,
                    tags=["eval", "full_agent"],
                ):
                    with workspace_provider.checkout(sample) as ws:
                        preds, in_tok, out_tok, diagnostics = await call_with_timeout(
                            run_full_agent(
                                sample, traced_llm, ws, model=cfg.model, max_tool_rounds=cfg.max_tool_rounds
                            )
                        )
            except Exception as exc:  # noqa: BLE001
                err = f"{type(exc).__name__}: {exc}"
            elapsed = time.perf_counter() - t0
            rec = evaluate_predictions(sample.id, preds, sample.bug_lines, tolerance=cfg.line_tolerance)
            rec.duration_sec = elapsed
            rec.input_tokens = in_tok
            rec.output_tokens = out_tok
            rec.cost_cny = compute_cost_cny(
                in_tok, out_tok, cfg.input_price_per_million, cfg.output_price_per_million
            )
            rec.error = err
            full_records.append(rec)
            entry["full"] = rec.to_dict()
            entry["full_diagnostics"] = diagnostics

        sample_results.append(entry)

    summary: dict[str, Any] = {}
    if cfg.mode in ("both", "baseline"):
        summary["baseline"] = summarize(baseline_records)
    if cfg.mode in ("both", "full"):
        summary["full"] = summarize(full_records)

    if tracer.enabled:
        tracer.flush()

    return EvalResult(
        generated_at=datetime.now().isoformat(timespec="seconds"),
        config=asdict(cfg),
        summary=summary,
        samples=sample_results,
    )


def _fmt_pct(v: float) -> str:
    return f"{v * 100:.1f}%"


def render_markdown_report(result: EvalResult) -> str:
    cfg = result.config
    lines = [
        "# PR Review Agent 离线评测报告",
        "",
        f"- 生成时间：{result.generated_at}",
        f"- 模型：{cfg.get('model') or '环境变量默认'}",
        f"- 评测模式：{cfg.get('mode')}，样本数：{len(result.samples)}",
        f"- 行号匹配容差：±{cfg.get('line_tolerance')} 行",
        f"- 成本估算单价：输入 ¥{cfg.get('input_price_per_million')}/M tokens，输出 ¥{cfg.get('output_price_per_million')}/M tokens",
        "",
        "## 指标对比",
        "",
        "| 指标 | Baseline（单次裸塞 Diff） | Full Agent（跨文件工具 + Critic） | 变化 |",
        "| --- | --- | --- | --- |",
    ]
    b = result.summary.get("baseline")
    f = result.summary.get("full")

    def row(label: str, key: str, formatter: Callable[[Any], str], delta_formatter: Callable[[Any, Any], str]) -> str:
        if b is not None and f is not None:
            return f"| {label} | {formatter(b[key])} | {formatter(f[key])} | {delta_formatter(b[key], f[key])} |"
        if b is not None:
            return f"| {label} | {formatter(b[key])} | - | - |"
        if f is not None:
            return f"| {label} | - | {formatter(f[key])} | - |"
        return f"| {label} | - | - | - |"

    def pct(v: Any) -> str:
        return _fmt_pct(float(v))

    def num(v: Any) -> str:
        return f"{v:.4f}" if isinstance(v, float) and v < 100 else f"{v:,.2f}"

    def intfmt(v: Any) -> str:
        return f"{int(v):,}"

    def pp_delta(a: Any, b_: Any) -> str:
        d = (float(b_) - float(a)) * 100
        return f"{d:+.1f}pp"

    def pct_change(a: Any, b_: Any) -> str:
        if float(a) == 0:
            return "-"
        d = (float(b_) - float(a)) / float(a) * 100
        return f"{d:+.1f}%"

    def plain_delta(a: Any, b_: Any) -> str:
        d = float(b_) - float(a)
        return f"{d:+.4f}"

    lines.append(row("样本数", "samples", intfmt, lambda a, b_: f"{int(b_) - int(a):+d}"))
    lines.append(
        row(
            "检出率 Recall（命中样本 / 总样本）",
            "recall",
            lambda v: pct(v),
            pp_delta,
        )
    )
    lines.append(
        row(
            "有效率 Precision（命中预测 / 总预测）",
            "precision",
            lambda v: pct(v),
            pp_delta,
        )
    )
    lines.append(row("命中样本数", "hits", intfmt, lambda a, b_: f"{int(b_) - int(a):+d}"))
    lines.append(row("命中预测数 / 总预测数", "matched_findings", intfmt, lambda a, b_: f"{int(b_) - int(a):+d}"))
    lines.append(row("平均耗时（秒）", "avg_duration_sec", num, pct_change))
    lines.append(row("平均输入 Tokens", "avg_input_tokens", lambda v: f"{float(v):,.0f}", pct_change))
    lines.append(row("平均输出 Tokens", "avg_output_tokens", lambda v: f"{float(v):,.0f}", pct_change))
    lines.append(row("单次平均成本（¥）", "avg_cost_cny", lambda v: f"¥{float(v):.6f}", pct_change))
    lines.append(row("错误数", "errors", intfmt, lambda a, b_: f"{int(b_) - int(a):+d}"))
    lines.extend(
        [
            "",
            "> 指标定义：",
            "> - **Recall（检出率）**：至少有一条预测命中 Ground Truth（同文件且行号在容差内）的样本占比。",
            "> - **Precision（有效率）**：所有预测中命中 Ground Truth 的预测占比（微平均）。",
            "> - Baseline 为单次将 Diff 裸塞给 LLM；Full Agent 启用脱敏、跨文件 MCP 工具探索、Draft + Critic 反思与过滤。",
            "",
            "## 明细",
            "",
            "| 样本 | 仓库 | Baseline 命中 | Full 命中 | Baseline 预测/命中 | Full 预测/命中 |",
            "| --- | --- | --- | --- | --- | --- |",
        ]
    )
    for entry in result.samples:
        b_rec = entry.get("baseline") or {}
        f_rec = entry.get("full") or {}

        def hit_mark(rec: dict[str, Any]) -> str:
            if not rec:
                return "-"
            if rec.get("error"):
                return "ERR"
            return "✅" if rec.get("hit") else "❌"

        lines.append(
            "| {id} | {repo} | {bh} | {fh} | {bp}/{bm} | {fp}/{fm} |".format(
                id=entry["id"],
                repo=entry["repo"],
                bh=hit_mark(b_rec),
                fh=hit_mark(f_rec),
                bp=b_rec.get("total_predictions", "-") if b_rec else "-",
                bm=b_rec.get("matched", "-") if b_rec else "-",
                fp=f_rec.get("total_predictions", "-") if f_rec else "-",
                fm=f_rec.get("matched", "-") if f_rec else "-",
            )
        )
    lines.append("")
    return "\n".join(lines)


def write_reports(result: EvalResult, output_dir: Path | str, tag: str = "") -> tuple[Path, Path]:
    out = Path(output_dir)
    out.mkdir(parents=True, exist_ok=True)
    suffix = f"-{tag}" if tag else ""
    stem = f"eval-{datetime.now().strftime('%Y%m%d-%H%M%S')}{suffix}"
    json_path = out / f"{stem}.json"
    md_path = out / f"{stem}.md"
    json_path.write_text(json.dumps(result.to_dict(), ensure_ascii=False, indent=2), encoding="utf-8")
    md_path.write_text(render_markdown_report(result), encoding="utf-8")
    return json_path, md_path


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="PR Review Agent 离线 Eval")
    parser.add_argument("--dataset", default=str(DEFAULT_DATASET))
    parser.add_argument("--output-dir", default=str(DEFAULT_RESULTS_DIR))
    parser.add_argument("--cache-dir", default=str(DEFAULT_CACHE_DIR))
    parser.add_argument("--mode", choices=["both", "baseline", "full"], default="both")
    parser.add_argument("--limit", type=int, default=0, help="仅评测前 N 条（0 表示全部）")
    parser.add_argument("--model", default=os.environ.get("LLM_MODEL", "deepseek-chat"))
    parser.add_argument("--line-tolerance", type=int, default=3)
    parser.add_argument("--max-tool-rounds", type=int, default=4)
    parser.add_argument("--input-price-per-million", type=float, default=2.0)
    parser.add_argument("--output-price-per-million", type=float, default=8.0)
    parser.add_argument("--tag", default="")
    parser.add_argument("--max-retries", type=int, default=1, help="单次 LLM 调用最大尝试次数（Eval 默认 1，失败快速跳过）")
    parser.add_argument("--timeout-seconds", type=float, default=60.0, help="单次 LLM HTTP 超时（秒）")
    parser.add_argument("--sample-timeout-seconds", type=float, default=120.0, help="单样本单模式硬超时（秒，0 表示不限制）")
    args = parser.parse_args(argv)

    samples = load_samples(args.dataset)
    if not samples:
        print(f"数据集为空: {args.dataset}", file=sys.stderr)
        return 1

    try:
        llm = LLMClient.from_env(max_retries=args.max_retries, timeout=args.timeout_seconds)
    except Exception as exc:  # noqa: BLE001
        print(f"初始化 LLM 失败：{exc}", file=sys.stderr)
        return 2

    cfg = EvalConfig(
        mode=args.mode,
        model=args.model,
        limit=args.limit,
        line_tolerance=args.line_tolerance,
        max_tool_rounds=args.max_tool_rounds,
        input_price_per_million=args.input_price_per_million,
        output_price_per_million=args.output_price_per_million,
        sample_timeout_sec=args.sample_timeout_seconds,
    )
    provider = GitWorkspaceProvider(args.cache_dir)
    result = asyncio.run(run_eval(samples, llm, provider, cfg, progress=print))
    json_path, md_path = write_reports(result, args.output_dir, tag=args.tag)
    print()
    print(render_markdown_report(result))
    print(f"\n报告已写入：{md_path} / {json_path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
