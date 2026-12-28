"""离线评测指标：缺陷位置匹配、Recall / Precision 与耗时成本汇总。"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Iterable


def normalize_path(path: str) -> str:
    p = (path or "").strip().replace("\\", "/")
    while p.startswith("./"):
        p = p[2:]
    if p.startswith(("a/", "b/")):
        p = p[2:]
    return p


@dataclass
class SampleMetrics:
    sample_id: str
    hit: bool = False
    matched: int = 0
    total_predictions: int = 0
    duration_sec: float = 0.0
    input_tokens: int = 0
    output_tokens: int = 0
    cost_cny: float = 0.0
    error: str | None = None
    predictions: list[dict[str, Any]] = field(default_factory=list)

    def to_dict(self) -> dict[str, Any]:
        return {
            "sample_id": self.sample_id,
            "hit": self.hit,
            "matched": self.matched,
            "total_predictions": self.total_predictions,
            "duration_sec": round(self.duration_sec, 4),
            "input_tokens": self.input_tokens,
            "output_tokens": self.output_tokens,
            "cost_cny": round(self.cost_cny, 6),
            "error": self.error,
            "predictions": self.predictions,
        }


def is_finding_match(
    prediction: dict[str, Any],
    bug_lines: dict[str, list[int]],
    tolerance: int = 3,
) -> bool:
    """判断单条预测是否命中 Ground Truth：文件一致且行号在容差内。"""
    path = normalize_path(str(prediction.get("file_path", "")))
    if path not in bug_lines:
        return False
    try:
        line = int(prediction.get("line", 0) or 0)
    except (TypeError, ValueError):
        return False
    if line <= 0:
        return False
    return any(abs(line - int(gt)) <= tolerance for gt in bug_lines[path])


def evaluate_predictions(
    sample_id: str,
    predictions: Iterable[dict[str, Any]],
    bug_lines: dict[str, list[int]],
    tolerance: int = 3,
) -> SampleMetrics:
    preds = list(predictions)
    matched = sum(1 for p in preds if is_finding_match(p, bug_lines, tolerance=tolerance))
    return SampleMetrics(
        sample_id=sample_id,
        hit=matched > 0,
        matched=matched,
        total_predictions=len(preds),
        predictions=preds,
    )


def summarize(records: list[SampleMetrics]) -> dict[str, Any]:
    """汇总一个模式（Baseline / Full Agent）的指标。"""
    n = len(records)
    hits = sum(1 for r in records if r.hit)
    matched = sum(r.matched for r in records)
    total_pred = sum(r.total_predictions for r in records)
    total_in = sum(r.input_tokens for r in records)
    total_out = sum(r.output_tokens for r in records)
    total_cost = sum(r.cost_cny for r in records)
    total_duration = sum(r.duration_sec for r in records)
    errors = sum(1 for r in records if r.error)
    return {
        "samples": n,
        "hits": hits,
        "recall": (hits / n) if n else 0.0,
        "matched_findings": matched,
        "total_findings": total_pred,
        "precision": (matched / total_pred) if total_pred else 0.0,
        "avg_duration_sec": (total_duration / n) if n else 0.0,
        "total_duration_sec": total_duration,
        "total_input_tokens": total_in,
        "total_output_tokens": total_out,
        "avg_input_tokens": (total_in / n) if n else 0.0,
        "avg_output_tokens": (total_out / n) if n else 0.0,
        "total_cost_cny": total_cost,
        "avg_cost_cny": (total_cost / n) if n else 0.0,
        "errors": errors,
    }
