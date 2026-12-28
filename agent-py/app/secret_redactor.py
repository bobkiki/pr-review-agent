"""M2.3 外发前本地敏感信息预脱敏（Secret Redactor / DLP）。

在任何代码文本进入 LLM Prompt 前执行本地扫描：
- 正则规则：私钥头、云厂商 AK/SK、常见 API Key、JWT、带凭证的连接串、硬编码口令
- 信息熵扫描：捕获高熵随机 Token（Base64/混合大小写随机串）
命中后原文原地替换为 `[REDACTED_SECRET]`，并生成本地 CRITICAL 安全告警。
"""

from __future__ import annotations

import math
import re
from dataclasses import dataclass, field
from typing import Callable, Iterable

REDACTED = "[REDACTED_SECRET]"

_HUNK_RE = re.compile(r"^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@")

# 常见占位符/环境变量引用，不视为真实密钥
_PLACEHOLDER_VALUES = {
    "", "changeme", "change-me", "example", "example123", "placeholder", "dummy",
    "test", "secret", "password", "your_password", "your_secret", "your_token",
    "redacted", "[redacted_secret]", "****", "xxxx", "null", "none", "true", "false",
}


@dataclass
class SecretFinding:
    """一条本地安全告警（不保存原始密钥明文）。"""

    rule: str
    kind: str
    file_path: str
    line: int | None
    side: str = "RIGHT"
    severity: str = "CRITICAL"
    category: str = "security"
    title: str = ""
    message: str = ""
    confidence: float = 1.0

    def as_review_finding(self) -> dict:
        """转换为与 ReviewFinding / proto 对齐的字典，供本地直接生成 CRITICAL 评论。"""
        return {
            "file_path": self.file_path,
            "line": self.line or 0,
            "side": self.side,
            "severity": self.severity,
            "category": self.category,
            "title": self.title,
            "message": self.message,
            "suggestion": "",
            "confidence": self.confidence,
        }


@dataclass
class Rule:
    name: str
    kind: str
    pattern: re.Pattern[str]
    title: str
    replace_group: int = 0

    def message(self) -> str:
        return f"检测到疑似 {self.kind}（规则：{self.name}），已自动替换为 {REDACTED}，请确认并移出仓库历史。"


def _is_placeholder(value: str) -> bool:
    v = value.strip().strip("\"'").lower()
    if v in _PLACEHOLDER_VALUES:
        return True
    if v.startswith(("$", "{", "<", "your_", "xxx", "***", "os.environ", "process.env", "getenv")):
        return True
    if REDACTED.lower() in v:
        return True
    return False


def _credential_rule(name: str, kind: str, key_pattern: str) -> Rule:
    # 匹配 key = "value" / key: value 形式，仅替换 value（group 4）
    pattern = re.compile(
        rf"(?i)\b({key_pattern})\b(\s*[:=]\s*)([\"']?)([^\s\"'`,;{{}}]{{8,}})([\"']?)"
    )
    return Rule(name=name, kind=kind, pattern=pattern, title=f"疑似硬编码 {kind}", replace_group=4)


RULES: list[Rule] = [
    Rule(
        name="private_key_header",
        kind="private_key",
        pattern=re.compile(r"-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP )?PRIVATE KEY-----"),
        title="疑似私钥",
    ),
    Rule(
        name="aws_access_key_id",
        kind="aws_access_key",
        pattern=re.compile(r"\b(?:AKIA|ASIA)[0-9A-Z]{16}\b"),
        title="疑似 AWS Access Key",
    ),
    Rule(
        name="aliyun_access_key_id",
        kind="cloud_access_key",
        pattern=re.compile(r"\bLTAI[0-9A-Za-z]{12,}\b"),
        title="疑似阿里云 AccessKey",
    ),
    Rule(
        name="tencent_secret_id",
        kind="cloud_access_key",
        pattern=re.compile(r"\bAKID[0-9A-Za-z]{13,}\b"),
        title="疑似腾讯云 SecretId",
    ),
    Rule(
        name="openai_sk_key",
        kind="api_key",
        pattern=re.compile(r"\bsk-[A-Za-z0-9_\-]{16,}\b"),
        title="疑似 API Key（sk-）",
    ),
    Rule(
        name="github_pat",
        kind="api_key",
        pattern=re.compile(r"\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b"),
        title="疑似 GitHub Token",
    ),
    Rule(
        name="github_fine_grained_pat",
        kind="api_key",
        pattern=re.compile(r"\bgithub_pat_[A-Za-z0-9_]{20,}\b"),
        title="疑似 GitHub Fine-grained PAT",
    ),
    Rule(
        name="gitlab_pat",
        kind="api_key",
        pattern=re.compile(r"\bglpat-[A-Za-z0-9_\-]{16,}\b"),
        title="疑似 GitLab Token",
    ),
    Rule(
        name="slack_token",
        kind="api_key",
        pattern=re.compile(r"\bxox[baprs]-[A-Za-z0-9\-]{10,}\b"),
        title="疑似 Slack Token",
    ),
    Rule(
        name="google_api_key",
        kind="api_key",
        pattern=re.compile(r"\bAIza[0-9A-Za-z_\-]{35}\b"),
        title="疑似 Google API Key",
    ),
    Rule(
        name="jwt",
        kind="jwt",
        pattern=re.compile(r"\beyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\b"),
        title="疑似 JWT Token",
    ),
    Rule(
        name="connection_string",
        kind="connection_string",
        pattern=re.compile(
            r"(?i)\b(?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?|redis|amqp|mssql|oracle)://[^\s\"'<>]+:[^\s\"'<>]+@[^\s\"'<>]+"
        ),
        title="疑似含凭证的连接串",
    ),
    Rule(
        name="aws_secret_access_key",
        kind="aws_secret_key",
        pattern=re.compile(
            r"(?i)\b(?:aws_secret_access_key|secret_access_key)\b(\s*[:=]\s*)([\"']?)([A-Za-z0-9/+=]{40})([\"']?)"
        ),
        title="疑似 AWS Secret Access Key",
        replace_group=3,
    ),
    _credential_rule(
        "hardcoded_credential",
        "hardcoded_credential",
        r"password|passwd|pwd|secret|token|api_key|apikey|access_key|secret_key|private_key",
    ),
]

_HIGH_ENTROPY_TOKEN = re.compile(r"(?<![A-Za-z0-9+/=_\-])([A-Za-z0-9+/=_\-]{20,})(?![A-Za-z0-9+/=_\-])")


def shannon_entropy(s: str) -> float:
    if not s:
        return 0.0
    freq: dict[str, int] = {}
    for ch in s:
        freq[ch] = freq.get(ch, 0) + 1
    length = len(s)
    return -sum((count / length) * math.log2(count / length) for count in freq.values())


def _looks_random(token: str) -> bool:
    """过滤高熵扫描误报：要求混合字符类别且不是纯标识符/URL。"""
    if token.lower().startswith(("http", "https")):
        return False
    if token.startswith("/") or token.startswith("./"):
        return False
    has_lower = any(c.islower() for c in token)
    has_upper = any(c.isupper() for c in token)
    has_digit = any(c.isdigit() for c in token)
    classes = sum([has_lower, has_upper, has_digit])
    if classes < 2:
        return False
    if not has_digit:
        return False
    # 排除明显的 snake_case / kebab-case 长标识符（无大小写混合且无随机符号）
    if "_" in token and token.islower():
        return False
    return True


def _redact_line(
    line: str,
    emit: Callable[[str, str, str], None],
    min_entropy: float,
    allow_high_entropy: bool = True,
) -> str:
    """对单行执行正则 + 熵扫描，emit(rule, kind, title) 上报命中。"""
    result = line
    for rule in RULES:
        if rule.replace_group == 0:
            def repl(match: re.Match[str], r: Rule = rule) -> str:
                if _is_placeholder(match.group(0)):
                    return match.group(0)
                emit(r.name, r.kind, r.title)
                return REDACTED
            result = rule.pattern.sub(repl, result)
        else:
            def repl_group(match: re.Match[str], r: Rule = rule) -> str:
                secret = match.group(r.replace_group)
                if _is_placeholder(secret):
                    return match.group(0)
                emit(r.name, r.kind, r.title)
                start, end = match.span(r.replace_group)
                rel_start = start - match.start()
                rel_end = end - match.start()
                whole = match.group(0)
                return whole[:rel_start] + REDACTED + whole[rel_end:]
            result = rule.pattern.sub(repl_group, result)

    if allow_high_entropy:
        def repl_entropy(match: re.Match[str]) -> str:
            token = match.group(1)
            if _is_placeholder(token) or not _looks_random(token):
                return token
            if shannon_entropy(token) < min_entropy:
                return token
            emit("high_entropy", "high_entropy_token", "疑似高熵随机密钥")
            return REDACTED

        result = _HIGH_ENTROPY_TOKEN.sub(repl_entropy, result)
    return result


@dataclass
class RedactionResult:
    redacted_text: str
    findings: list[SecretFinding] = field(default_factory=list)

    @property
    def has_secrets(self) -> bool:
        return bool(self.findings)

    def review_findings(self) -> list[dict]:
        return [f.as_review_finding() for f in self.findings]


def redact_text(
    text: str,
    file_path: str = "",
    min_entropy: float = 4.5,
    allow_high_entropy: bool = True,
) -> RedactionResult:
    """对任意文本逐行脱敏，保留换行与原有行号。"""
    findings: list[SecretFinding] = []
    out_lines: list[str] = []

    lines = text.splitlines(keepends=True)
    for idx, raw in enumerate(lines, start=1):
        if raw.endswith("\r\n"):
            content, ending = raw[:-2], "\r\n"
        elif raw.endswith("\n"):
            content, ending = raw[:-1], "\n"
        else:
            content, ending = raw, ""

        def emit(rule: str, kind: str, title: str, line_no: int = idx) -> None:
            findings.append(
                SecretFinding(
                    rule=rule,
                    kind=kind,
                    file_path=file_path,
                    line=line_no,
                    side="RIGHT",
                    title=title,
                    message=Rule(name=rule, kind=kind, pattern=re.compile(""), title=title).message(),
                )
            )

        redacted = _redact_line(content, emit, min_entropy, allow_high_entropy)
        out_lines.append(redacted + ending)

    return RedactionResult(redacted_text="".join(out_lines), findings=findings)


def redact_diff(diff_text: str, min_entropy: float = 4.5) -> RedactionResult:
    """对 Unified Diff 逐行脱敏，并按新/旧文件行号锚定告警位置。"""
    findings: list[SecretFinding] = []
    out_lines: list[str] = []

    current_file = ""
    old_lineno = 0
    new_lineno = 0

    for raw in diff_text.splitlines(keepends=True):
        if raw.endswith("\r\n"):
            line, ending = raw[:-2], "\r\n"
        elif raw.endswith("\n"):
            line, ending = raw[:-1], "\n"
        else:
            line, ending = raw, ""

        if line.startswith("diff --git "):
            m = re.match(r"^diff --git a/(.+) b/(.+)$", line)
            if m:
                current_file = m.group(2)
            out_lines.append(line + ending)
            continue

        if line.startswith("+++ "):
            p = line[4:].strip()
            if p != "/dev/null":
                current_file = p[2:] if p.startswith("b/") else p
            out_lines.append(line + ending)
            continue

        if line.startswith("--- "):
            out_lines.append(line + ending)
            continue

        if line.startswith("@@"):
            m = _HUNK_RE.match(line)
            if m:
                old_lineno = int(m.group(1))
                new_lineno = int(m.group(3))
            out_lines.append(line + ending)
            continue

        if line.startswith(("+", "-", " ")) and len(line) >= 1:
            prefix, content = line[0], line[1:]
            if prefix == "+":
                line_no, side = new_lineno, "RIGHT"
                new_lineno += 1
            elif prefix == "-":
                line_no, side = old_lineno, "LEFT"
                old_lineno += 1
            else:
                line_no, side = new_lineno, "RIGHT"
                old_lineno += 1
                new_lineno += 1

            def emit(rule: str, kind: str, title: str, ln: int = line_no, sd: str = side) -> None:
                findings.append(
                    SecretFinding(
                        rule=rule,
                        kind=kind,
                        file_path=current_file,
                        line=ln,
                        side=sd,
                        title=title,
                        message=Rule(name=rule, kind=kind, pattern=re.compile(""), title=title).message(),
                    )
                )

            redacted = _redact_line(content, emit, min_entropy)
            out_lines.append(prefix + redacted + ending)
            continue

        # 其他行（如 index/模式头）仅做脱敏，避免意外携带凭证
        def emit_other(rule: str, kind: str, title: str) -> None:
            findings.append(
                SecretFinding(
                    rule=rule,
                    kind=kind,
                    file_path=current_file,
                    line=None,
                    side="RIGHT",
                    title=title,
                    message=Rule(name=rule, kind=kind, pattern=re.compile(""), title=title).message(),
                )
            )

        out_lines.append(_redact_line(line, emit_other, min_entropy) + ending)

    return RedactionResult(redacted_text="".join(out_lines), findings=findings)


def redact_for_prompt(text: str, is_diff: bool = False, min_entropy: float = 4.5) -> RedactionResult:
    """统一入口：在代码文本进入 Prompt 前调用。"""
    if is_diff:
        return redact_diff(text, min_entropy=min_entropy)
    return redact_text(text, min_entropy=min_entropy)
