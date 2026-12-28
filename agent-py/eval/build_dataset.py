"""M4.1 离线评测数据集构建脚本。

从公开开源仓库的真实历史 Bug 修复 Commit 中提取评测样本：
- 输入：将修复 Commit 的 Diff 反向（fix -> parent），得到「会引入该 Bug 的 PR Diff」，
  并记录修复 Commit 的父提交作为仓库快照（base_commit）。
- Ground Truth：修复 Commit 修改的源码文件，以及反向 Diff 中新增（即修复前含 Bug）的行号；
  根因描述来自真实修复 Commit Message。

用法：
    python eval/build_dataset.py --cache-dir eval/.cache/repos --output eval/dataset/samples.jsonl
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

from app.secret_redactor import redact_diff  # noqa: E402

# 目标仓库与每个仓库最多抽取的样本数（合计约 40 条）
REPO_QUOTAS: list[tuple[str, int]] = [
    ("pallets/click", 16),
    ("psf/requests", 12),
    ("pallets/werkzeug", 10),
    ("pallets/itsdangerous", 8),
    ("pallets/markupsafe", 4),
]

FIX_SUBJECT_RE = re.compile(r"\bfix(?:es|ed|ing)?\b", re.IGNORECASE)
EXCLUDE_SUBJECT_RE = re.compile(
    r"\b(typo|typos|typing|mypy|pyright|flake8|ruff|lint|docs?|docstring|changelog|"
    r"release|version|style|format|annotation|annotations|type\s*hint|types|cosmetic|"
    r"comments?|examples?|tests?|assertRaises|documentation|linting|pep8|grammar|wording|"
    r"messages?|type_checking)\b|__version__",
    re.IGNORECASE,
)
TEST_PATH_RE = re.compile(r"(^|/)(tests?|testing)(/|$)|(^|/)test_[^/]+\.py$|(^|/)conftest\.py$")


def run_git(repo_dir: Path, args: list[str], timeout: float = 60.0) -> str:
    env = os.environ.copy()
    env.update({"GIT_TERMINAL_PROMPT": "0", "GIT_ASKPASS": "true"})
    proc = subprocess.run(
        ["git", "-C", str(repo_dir), *args],
        capture_output=True,
        text=True,
        errors="replace",
        timeout=timeout,
        env=env,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"git {' '.join(args)} 失败: {proc.stderr.strip()[:300]}")
    return proc.stdout


def ensure_repo(cache_dir: Path, repo_full_name: str) -> Path:
    repo_dir = cache_dir / repo_full_name.replace("/", "__")
    if repo_dir.exists():
        return repo_dir
    cache_dir.mkdir(parents=True, exist_ok=True)
    url = f"https://github.com/{repo_full_name}.git"
    print(f"[clone] {url} -> {repo_dir}")
    proc = subprocess.run(
        ["git", "clone", "--quiet", url, str(repo_dir)],
        capture_output=True,
        text=True,
        timeout=180,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"克隆 {url} 失败: {proc.stderr.strip()[:300]}")
    return repo_dir


def is_source_file(path: str) -> bool:
    if not path.endswith(".py"):
        return False
    if path.startswith(("docs/", "examples/", "benchmarks/", "scripts/")):
        return False
    if Path(path).name in ("setup.py", "conftest.py", "tests.py", "test.py"):
        return False
    if TEST_PATH_RE.search(path):
        return False
    return True


def is_meaningful_code_line(line: str) -> bool:
    stripped = line.strip()
    if not stripped:
        return False
    if stripped.startswith("#"):
        return False
    if stripped.startswith(("import ", "from ")):
        return False
    return True


def parse_reverse_diff_added_lines(diff_text: str) -> dict[str, list[int]]:
    """解析反向 Diff（base 为右侧新文件），返回每个文件新增行号（即修复前的 Bug 行）。"""
    result: dict[str, list[int]] = {}
    current_file: str | None = None
    right_line = 0
    for raw in diff_text.splitlines():
        if raw.startswith("+++ b/"):
            current_file = raw[6:].strip()
            result.setdefault(current_file, [])
            continue
        if raw.startswith("@@ "):
            m = re.match(r"^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@", raw)
            if m:
                right_line = int(m.group(1))
            continue
        if current_file is None:
            continue
        if raw.startswith("+") and not raw.startswith("+++"):
            result[current_file].append(right_line)
            right_line += 1
        elif raw.startswith("-") and not raw.startswith("---"):
            continue
        elif raw.startswith(" "):
            right_line += 1
    return {path: lines for path, lines in result.items() if lines}


def collect_repo_samples(repo_full_name: str, repo_dir: Path, quota: int) -> list[dict]:
    log_out = run_git(
        repo_dir,
        ["log", "--no-merges", "--format=%H%x09%s", "-n", "800"],
    )
    samples: list[dict] = []
    seen_diffs: set[str] = set()
    for line in log_out.splitlines():
        if len(samples) >= quota:
            break
        if "\t" not in line:
            continue
        sha, subject = line.split("\t", 1)
        if not FIX_SUBJECT_RE.search(subject):
            continue
        if EXCLUDE_SUBJECT_RE.search(subject):
            continue
        # 排除 root commit 与 merge commit
        parent_line = run_git(repo_dir, ["rev-list", "--parents", "-n", "1", sha]).strip()
        parts = parent_line.split()
        if len(parts) < 2:
            continue
        parent = parts[1]

        changed = [p for p in run_git(repo_dir, ["diff-tree", "--no-commit-id", "--name-only", "-r", sha]).splitlines() if p]
        src_files = [p for p in changed if is_source_file(p)]
        if not src_files or len(src_files) > 3:
            continue

        fix_diff = run_git(
            repo_dir,
            ["diff", "--unified=3", parent, sha, "--", *src_files],
        )
        removed_lines = [
            l[1:] for l in fix_diff.splitlines()
            if l.startswith("-") and not l.startswith("---")
        ]
        added_lines = [
            l[1:] for l in fix_diff.splitlines()
            if l.startswith("+") and not l.startswith("+++")
        ]
        if not removed_lines or not added_lines:
            continue
        if not any(is_meaningful_code_line(l) for l in removed_lines):
            continue
        if len(removed_lines) + len(added_lines) > 90 or len(fix_diff) > 15000:
            continue

        # 反向 Diff：fix -> parent，表示一个会引入 Bug 的 PR
        reverse_diff = run_git(
            repo_dir,
            ["diff", "--unified=3", sha, parent, "--", *src_files],
        )
        bug_lines = parse_reverse_diff_added_lines(reverse_diff)
        if not bug_lines or sum(len(v) for v in bug_lines.values()) > 25:
            continue
        diff_key = f"{repo_full_name}:{reverse_diff}"
        if diff_key in seen_diffs:
            continue
        seen_diffs.add(diff_key)
        # 脱敏（保持行号不变）
        reverse_diff = redact_diff(reverse_diff).redacted_text

        message = run_git(repo_dir, ["log", "-1", "--format=%B", sha]).strip()
        date = run_git(repo_dir, ["log", "-1", "--format=%cI", sha]).strip()
        sample = {
            "id": f"{repo_full_name.replace('/', '-')}-{sha[:8]}",
            "repo": repo_full_name,
            "repo_url": f"https://github.com/{repo_full_name}.git",
            "fix_commit": sha,
            "base_commit": parent,
            "fix_date": date,
            "fix_summary": subject,
            "root_cause": message[:1200],
            "diff_text": reverse_diff,
            "bug_files": sorted(bug_lines.keys()),
            "bug_lines": bug_lines,
            "changed_files": src_files,
        }
        samples.append(sample)
    return samples


def main() -> None:
    parser = argparse.ArgumentParser(description="构建离线 Eval 数据集")
    parser.add_argument("--cache-dir", default=str(Path(__file__).resolve().parent / ".cache" / "repos"))
    parser.add_argument("--output", default=str(Path(__file__).resolve().parent / "dataset" / "samples.jsonl"))
    args = parser.parse_args()

    cache_dir = Path(args.cache_dir)
    all_samples: list[dict] = []
    for repo_full_name, quota in REPO_QUOTAS:
        repo_dir = ensure_repo(cache_dir, repo_full_name)
        repo_samples = collect_repo_samples(repo_full_name, repo_dir, quota)
        print(f"[collect] {repo_full_name}: {len(repo_samples)}/{quota}")
        all_samples.extend(repo_samples)

    out_path = Path(args.output)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    with out_path.open("w", encoding="utf-8") as f:
        for sample in all_samples:
            f.write(json.dumps(sample, ensure_ascii=False) + "\n")
    print(f"[done] 写入 {len(all_samples)} 条样本 -> {out_path}")


if __name__ == "__main__":
    main()
