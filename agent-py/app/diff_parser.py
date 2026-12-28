"""M2.2 Diff 三级裁剪与合法行号映射解析器。"""

from __future__ import annotations

import re
from dataclasses import dataclass, field
from pathlib import Path

_HUNK_RE = re.compile(r"^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(.*)$")
_DIFF_GIT_RE = re.compile(r"^diff --git a/(.+) b/(.+)$")

# 常见锁文件
_LOCK_BASENAMES = {
    "package-lock.json",
    "pnpm-lock.yaml",
    "yarn.lock",
    "Cargo.lock",
    "poetry.lock",
    "composer.lock",
}

# 源码后缀（用于风险权重排序）
_SOURCE_EXTENSIONS = {
    ".go", ".py", ".java", ".kt", ".ts", ".tsx", ".js", ".jsx",
    ".rs", ".c", ".cc", ".cpp", ".h", ".hpp", ".cs", ".rb", ".php",
    ".swift", ".scala", ".sql", ".sh",
}

# 高风险路径关键词
_RISK_KEYWORDS = ("auth", "security", "payment", "crypto", "concurrent", "lock", "token", "secret")


@dataclass
class DiffLine:
    kind: str  # " " | "+" | "-"
    old_lineno: int | None
    new_lineno: int | None
    content: str


@dataclass
class Hunk:
    old_start: int
    old_count: int
    new_start: int
    new_count: int
    header: str
    lines: list[DiffLine] = field(default_factory=list)

    @property
    def added_lines(self) -> list[int]:
        return [ln.new_lineno for ln in self.lines if ln.kind == "+" and ln.new_lineno is not None]

    @property
    def right_lines(self) -> set[int]:
        """GitHub 允许挂行级评论的右侧（新文件）行号：新增行 + Hunk 内上下文行。"""
        return {ln.new_lineno for ln in self.lines if ln.kind in ("+", " ") and ln.new_lineno is not None}

    def to_unified(self) -> str:
        out = [f"@@ -{self.old_start},{self.old_count} +{self.new_start},{self.new_count} @@{self.header}"]
        for ln in self.lines:
            out.append(f"{ln.kind}{ln.content}")
        return "\n".join(out)


@dataclass
class DiffFile:
    old_path: str
    new_path: str
    status: str = "modified"  # added / modified / deleted / renamed / binary
    is_binary: bool = False
    hunks: list[Hunk] = field(default_factory=list)
    additions: int = 0
    deletions: int = 0
    priority: float = 0.0

    @property
    def path(self) -> str:
        return self.new_path or self.old_path

    @property
    def valid_right_lines(self) -> set[int]:
        lines: set[int] = set()
        for h in self.hunks:
            lines |= h.right_lines
        return lines

    @property
    def is_whitespace_only(self) -> bool:
        if not self.hunks:
            return False
        old_parts: list[str] = []
        new_parts: list[str] = []
        for h in self.hunks:
            for ln in h.lines:
                if ln.kind in (" ", "-"):
                    old_parts.append(ln.content)
                if ln.kind in (" ", "+"):
                    new_parts.append(ln.content)
        old_text = "".join(old_parts)
        new_text = "".join(new_parts)
        return "".join(old_text.split()) == "".join(new_text.split())

    @property
    def has_changes(self) -> bool:
        return self.additions + self.deletions > 0


@dataclass
class SkippedFile:
    path: str
    reason: str


@dataclass
class ParsedDiff:
    files: list[DiffFile]
    skipped: list[SkippedFile]

    def valid_right_lines_map(self) -> dict[str, set[int]]:
        return {f.path: f.valid_right_lines for f in self.files}

    def skipped_summary(self) -> str:
        if not self.skipped:
            return ""
        return "\n".join(f"- {s.path}：{s.reason}" for s in self.skipped)


def _strip_diff_prefix(path: str, prefix: str) -> str:
    path = path.strip()
    if path == "/dev/null":
        return ""
    if path.startswith(prefix):
        return path[len(prefix):]
    return path


def _parse_hunk_header(line: str) -> tuple[int, int, int, int, str] | None:
    m = _HUNK_RE.match(line)
    if not m:
        return None
    old_start = int(m.group(1))
    old_count = int(m.group(2)) if m.group(2) is not None else 1
    new_start = int(m.group(3))
    new_count = int(m.group(4)) if m.group(4) is not None else 1
    return old_start, old_count, new_start, new_count, m.group(5) or ""


def parse_diff(diff_text: str) -> list[DiffFile]:
    """解析 Unified Diff（git diff 格式），不做裁剪。"""
    lines = diff_text.splitlines()
    files: list[DiffFile] = []
    i = 0
    current: DiffFile | None = None
    hunk: Hunk | None = None
    old_lineno = 0
    new_lineno = 0

    def flush_hunk() -> None:
        nonlocal hunk
        if current is not None and hunk is not None:
            current.hunks.append(hunk)
        hunk = None

    while i < len(lines):
        line = lines[i]
        if line.startswith("diff --git "):
            flush_hunk()
            m = _DIFF_GIT_RE.match(line)
            old_path = m.group(1) if m else ""
            new_path = m.group(2) if m else ""
            current = DiffFile(old_path=old_path, new_path=new_path)
            files.append(current)
            i += 1
            continue

        if current is None:
            i += 1
            continue

        if hunk is not None:
            if line.startswith("@@ "):
                flush_hunk()
                # 继续交给下方 Hunk 头解析
            elif line.startswith("\\"):
                # "\ No newline at end of file"
                i += 1
                continue
            elif line.startswith("+") and not line.startswith("+++"):
                hunk.lines.append(DiffLine("+", None, new_lineno, line[1:]))
                new_lineno += 1
                current.additions += 1
                i += 1
                continue
            elif line.startswith("-") and not line.startswith("---"):
                hunk.lines.append(DiffLine("-", old_lineno, None, line[1:]))
                old_lineno += 1
                current.deletions += 1
                i += 1
                continue
            elif line.startswith(" "):
                hunk.lines.append(DiffLine(" ", old_lineno, new_lineno, line[1:]))
                old_lineno += 1
                new_lineno += 1
                i += 1
                continue
            elif line == "":
                # 空上下文行（部分工具会省略前导空格）
                hunk.lines.append(DiffLine(" ", old_lineno, new_lineno, ""))
                old_lineno += 1
                new_lineno += 1
                i += 1
                continue
            else:
                # 遇到下一个文件或其他头部信息，结束当前 Hunk
                flush_hunk()

        if line.startswith("@@"):
            parsed = _parse_hunk_header(line)
            if parsed is not None:
                old_start, old_count, new_start, new_count, header = parsed
                hunk = Hunk(old_start, old_count, new_start, new_count, header)
                old_lineno = old_start
                new_lineno = new_start
                i += 1
                continue

        # 文件头信息
        if line.startswith("new file mode"):
            current.status = "added"
        elif line.startswith("deleted file mode"):
            current.status = "deleted"
        elif line.startswith("rename from "):
            current.status = "renamed"
            current.old_path = line[len("rename from "):].strip()
        elif line.startswith("rename to "):
            current.status = "renamed"
            current.new_path = line[len("rename to "):].strip()
        elif line.startswith("Binary files ") or line.startswith("GIT binary patch"):
            current.is_binary = True
            current.status = "binary"
        elif line.startswith("--- "):
            current.old_path = _strip_diff_prefix(line[4:], "a/")
        elif line.startswith("+++ "):
            current.new_path = _strip_diff_prefix(line[4:], "b/")
        elif line.startswith("similarity index 100%"):
            current.status = "renamed"
        i += 1

    flush_hunk()
    return files


def _classify_skip(f: DiffFile) -> str | None:
    path = f.path
    if f.is_binary or f.status == "binary":
        return "二进制文件"
    if f.status == "deleted":
        return "纯删除文件"
    if f.status == "renamed" and not f.has_changes:
        return "纯重命名文件"

    basename = Path(path).name
    if basename == "go.sum":
        return "锁文件（go.sum）"
    if basename.endswith(".lock") or basename in _LOCK_BASENAMES:
        return "锁文件"
    if path.endswith(".pb.go"):
        return "生成代码（*.pb.go）"
    if "vendor" in Path(path).parts:
        return "vendor 依赖目录"
    if not f.hunks:
        return "无内容变更"
    if f.is_whitespace_only:
        return "纯空白/格式化变更"
    if not f.has_changes:
        return "无内容变更"
    return None


def score_file(f: DiffFile) -> float:
    """按源码权重计算文件审查优先级。"""
    base = float(f.additions + f.deletions)
    if base <= 0:
        return 0.0

    path_lower = f.path.lower()
    ext = Path(path_lower).suffix
    weight = 1.0
    if ext in _SOURCE_EXTENSIONS:
        weight = 2.0
    if "test" in path_lower:
        weight *= 0.5
    if any(k in path_lower for k in _RISK_KEYWORDS):
        weight *= 1.5
    return base * weight


def parse_and_trim_diff(diff_text: str, max_files: int = 15) -> ParsedDiff:
    """解析并三级裁剪 Diff：黑名单过滤 → 风险排序 → 截断前 max_files 个文件。"""
    all_files = parse_diff(diff_text)
    kept: list[DiffFile] = []
    skipped: list[SkippedFile] = []

    # 一级：静态黑名单 + 纯空白/纯重命名/纯删除等过滤
    for f in all_files:
        reason = _classify_skip(f)
        if reason is not None:
            skipped.append(SkippedFile(path=f.path, reason=reason))
            continue
        f.priority = score_file(f)
        kept.append(f)

    # 二级：按风险权重排序
    kept.sort(key=lambda f: (-f.priority, f.path))

    # 三级：超大 PR 截断，记录跳过清单
    if max_files >= 0 and len(kept) > max_files:
        for f in kept[max_files:]:
            skipped.append(SkippedFile(path=f.path, reason=f"超出单次审查文件上限（{max_files}）"))
        kept = kept[:max_files]

    return ParsedDiff(files=kept, skipped=skipped)
