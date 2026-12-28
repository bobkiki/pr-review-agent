"""M2.4 基于 MCP 协议封装代码上下文探索工具（核心实现）。

所有工具只读，路径被限制在工作区根目录内。
"""

from __future__ import annotations

import json
import os
import subprocess
from pathlib import Path

from app import secret_redactor
from tree_sitter import Language, Parser
import tree_sitter_go
import tree_sitter_python

DEFAULT_MAX_LINES = 200
MAX_MAX_LINES = 500
MAX_FILE_BYTES = 2 * 1024 * 1024

_GO_LANGUAGE = Language(tree_sitter_go.language())
_PY_LANGUAGE = Language(tree_sitter_python.language())

_RG_GLOBS = [
    "--glob", "!**/.git/**",
    "--glob", "!**/vendor/**",
    "--glob", "!**/node_modules/**",
    "--glob", "!**/*.pb.go",
]


def _resolve_workspace_path(root: Path | str, rel_path: str) -> Path:
    root_resolved = Path(root).resolve()
    p = Path(rel_path)
    candidate = (root_resolved / p).resolve() if not p.is_absolute() else p.resolve()
    if not candidate.is_relative_to(root_resolved):
        raise ValueError(f"路径越界，禁止访问工作区外文件：{rel_path}")
    return candidate


def _rel(root: Path, path: Path) -> str:
    try:
        return str(path.resolve().relative_to(Path(root).resolve()))
    except ValueError:
        return str(path)


def read_file_range(
    root: Path | str,
    path: str,
    start_line: int = 1,
    end_line: int | None = None,
    max_lines: int = DEFAULT_MAX_LINES,
) -> dict:
    """读取工作区内指定文件的指定行区间（单次行数有硬上限）。"""
    if start_line < 1:
        raise ValueError("start_line 必须 >= 1")
    max_lines = max(1, min(int(max_lines), MAX_MAX_LINES))

    file_path = _resolve_workspace_path(root, path)
    if not file_path.is_file():
        raise FileNotFoundError(f"文件不存在：{path}")
    if file_path.stat().st_size > MAX_FILE_BYTES:
        raise ValueError(f"文件过大（>{MAX_FILE_BYTES} 字节）：{path}")
    raw = file_path.read_bytes()
    if b"\x00" in raw:
        raise ValueError(f"二进制文件不支持读取：{path}")
    lines = raw.decode("utf-8", errors="replace").splitlines()
    total = len(lines)

    if start_line > total:
        return {
            "path": path,
            "start_line": start_line,
            "end_line": start_line - 1,
            "total_lines": total,
            "truncated": False,
            "content": "",
        }

    requested_end = end_line if end_line is not None else total
    if requested_end < start_line:
        raise ValueError("end_line 不能小于 start_line")
    end = min(requested_end, total, start_line + max_lines - 1)
    truncated = end < min(requested_end, total)
    numbered = "\n".join(f"{i}: {lines[i - 1]}" for i in range(start_line, end + 1))
    content = secret_redactor.redact_text(numbered, file_path=path).redacted_text
    return {
        "path": path,
        "start_line": start_line,
        "end_line": end,
        "total_lines": total,
        "truncated": truncated,
        "content": content,
    }


def _run_rg(root: Path, args: list[str], timeout: float = 15.0) -> subprocess.CompletedProcess[str]:
    env = os.environ.copy()
    env["GIT_TERMINAL_PROMPT"] = "0"
    return subprocess.run(
        ["rg", "--no-heading", "--color", "never", *_RG_GLOBS, *args, str(root)],
        capture_output=True,
        text=True,
        timeout=timeout,
        env=env,
    )


def search_symbol_references(
    root: Path | str,
    symbol: str,
    max_results: int = 50,
) -> dict:
    """用 ripgrep 检索符号在全仓库的跨文件引用位置。"""
    if not symbol or not all(c.isalnum() or c == "_" for c in symbol):
        raise ValueError("symbol 必须是合法标识符")
    max_results = max(1, min(int(max_results), 200))
    root_path = Path(root).resolve()

    proc = _run_rg(root_path, ["-n", "-w", "--", symbol])
    if proc.returncode not in (0, 1):
        raise RuntimeError(f"ripgrep 执行失败：{proc.stderr.strip()}")

    results: list[dict] = []
    for line in proc.stdout.splitlines():
        parts = line.split(":", 2)
        if len(parts) != 3:
            continue
        file_abs, lineno, text = parts
        try:
            file_abs_path = Path(file_abs).resolve()
            if not file_abs_path.is_relative_to(root_path):
                continue
            rel = str(file_abs_path.relative_to(root_path))
        except ValueError:
            continue
        safe_text = secret_redactor.redact_text(text.strip(), file_path=rel).redacted_text
        results.append({"path": rel, "line": int(lineno), "text": safe_text})
        if len(results) >= max_results:
            break
    return {"symbol": symbol, "count": len(results), "results": results}


def _extract_definitions(file_path: Path, source: bytes, symbol: str) -> list[dict]:
    suffix = file_path.suffix.lower()
    if suffix == ".go":
        lang = _GO_LANGUAGE
    elif suffix == ".py":
        lang = _PY_LANGUAGE
    else:
        return []

    parser = Parser(lang)
    tree = parser.parse(source)
    out: list[dict] = []

    def node_name(node) -> str | None:
        name_node = node.child_by_field_name("name")
        if name_node is None:
            return None
        return source[name_node.start_byte:name_node.end_byte].decode("utf-8", errors="replace")

    def add(node, kind: str) -> None:
        start_node = node
        # Python 装饰器属于定义的一部分
        if node.parent is not None and node.parent.type == "decorated_definition":
            start_node = node.parent
        # Go 的 type 声明：type_spec 不包含 `type` 关键字，需要带上父节点
        if node.parent is not None and node.parent.type == "type_declaration":
            start_node = node.parent
        raw_text = source[start_node.start_byte:node.end_byte].decode("utf-8", errors="replace")
        text = secret_redactor.redact_text(raw_text, file_path=str(file_path)).redacted_text
        out.append(
            {
                "path": _rel(Path.cwd(), file_path),  # 占位，调用方会覆盖
                "kind": kind,
                "name": symbol,
                "start_line": start_node.start_point[0] + 1,
                "end_line": node.end_point[0] + 1,
                "text": text,
            }
        )

    def walk(node) -> None:
        t = node.type
        if t == "function_declaration":
            if node_name(node) == symbol:
                add(node, "function")
        elif t == "method_declaration":
            if node_name(node) == symbol:
                add(node, "method")
        elif t == "type_spec":
            if node_name(node) == symbol:
                type_node = node.child_by_field_name("type")
                kind = "struct" if type_node is not None and type_node.type == "struct_type" else "type"
                add(node, kind)
        elif t == "function_definition":
            if node_name(node) == symbol:
                add(node, "function")
        elif t == "class_definition":
            if node_name(node) == symbol:
                add(node, "class")

        for child in node.children:
            walk(child)

    walk(tree.root_node)
    return out


def get_symbol_definition(
    root: Path | str,
    symbol: str,
    path: str | None = None,
) -> dict:
    """基于 tree-sitter 提取 Go/Python 函数、方法、结构体/类的完整定义。"""
    if not symbol or not all(c.isalnum() or c == "_" for c in symbol):
        raise ValueError("symbol 必须是合法标识符")
    root_path = Path(root).resolve()

    candidate_files: list[Path] = []
    if path:
        fp = _resolve_workspace_path(root_path, path)
        if not fp.is_file():
            raise FileNotFoundError(f"文件不存在：{path}")
        candidate_files = [fp]
    else:
        proc = _run_rg(root_path, ["-l", "-w", "--glob", "*.go", "--glob", "*.py", "--", symbol])
        if proc.returncode not in (0, 1):
            raise RuntimeError(f"ripgrep 执行失败：{proc.stderr.strip()}")
        for line in proc.stdout.splitlines():
            fp = Path(line).resolve()
            if fp.is_relative_to(root_path) and fp.is_file():
                candidate_files.append(fp)

    definitions: list[dict] = []
    for fp in candidate_files:
        if fp.suffix.lower() not in (".go", ".py"):
            continue
        source = fp.read_bytes()
        for item in _extract_definitions(fp, source, symbol):
            item["path"] = str(fp.relative_to(root_path))
            definitions.append(item)
        if definitions:
            break
    return {"symbol": symbol, "count": len(definitions), "definitions": definitions}


def _git_env() -> dict[str, str]:
    env = os.environ.copy()
    env["GIT_TERMINAL_PROMPT"] = "0"
    env["GIT_OPTIONAL_LOCKS"] = "0"
    return env


def _run_git(root: Path, args: list[str], timeout: float = 15.0) -> str:
    proc = subprocess.run(
        ["git", "-C", str(root), *args],
        capture_output=True,
        text=True,
        timeout=timeout,
        env=_git_env(),
    )
    if proc.returncode != 0:
        raise RuntimeError(f"git {' '.join(args)} 失败：{proc.stderr.strip()}")
    return proc.stdout


def get_git_history(
    root: Path | str,
    path: str | None = None,
    start_line: int | None = None,
    end_line: int | None = None,
    max_commits: int = 5,
) -> dict:
    """查看目标文件/代码块近期提交说明，辅助理解历史修改意图。"""
    root_path = Path(root).resolve()
    max_commits = max(1, min(int(max_commits), 20))
    rel_path = None
    if path:
        fp = _resolve_workspace_path(root_path, path)
        if not fp.exists():
            raise FileNotFoundError(f"文件不存在：{path}")
        rel_path = str(fp.relative_to(root_path))

    commits: list[dict] = []
    fmt = "%H%x1f%an%x1f%ad%x1f%s"

    def parse_commit_line(line: str) -> dict:
        sha, author, date, subject = line.split("\x1f", 3)
        safe_subject = secret_redactor.redact_text(subject).redacted_text
        return {"sha": sha, "author": author, "date": date, "subject": safe_subject}

    if rel_path and start_line and end_line:
        if start_line < 1 or end_line < start_line:
            raise ValueError("行号范围非法")
        blame = _run_git(
            root_path,
            ["blame", "--line-porcelain", "-L", f"{start_line},{end_line}", "--", rel_path],
        )
        seen: list[str] = []
        for line in blame.splitlines():
            parts = line.split(" ", 1)
            sha = parts[0]
            if len(sha) == 40 and all(c in "0123456789abcdef" for c in sha) and sha not in seen:
                seen.append(sha)
            if len(seen) >= max_commits:
                break
        for sha in seen:
            out = _run_git(root_path, ["show", "-s", f"--format={fmt}", "--date=iso-strict", sha]).strip()
            if out:
                commits.append(parse_commit_line(out.splitlines()[0]))
    else:
        args = ["log", "--no-color", f"--format={fmt}", "--date=iso-strict", "-n", str(max_commits)]
        if rel_path:
            args += ["--", rel_path]
        out = _run_git(root_path, args)
        for line in out.splitlines():
            if line.strip():
                commits.append(parse_commit_line(line))

    return {"path": rel_path, "commits": commits}


def to_json(data: dict) -> str:
    return json.dumps(data, ensure_ascii=False, indent=2)
