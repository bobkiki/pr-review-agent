"""M2.1 临时只读 Git 工作区与“阅后即焚”管理。"""

from __future__ import annotations

import asyncio
import logging
import os
import shutil
import stat
import time
import uuid
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import quote

logger = logging.getLogger(__name__)

DEFAULT_WORKSPACE_ROOT = "/tmp/pr-review-workspaces"
DEFAULT_GIT_TIMEOUT = 60.0


@dataclass
class WorkspaceConfig:
    """工作区配置。"""

    root: Path = Path(DEFAULT_WORKSPACE_ROOT)
    github_token: str | None = None
    # 企业内网 / 本地测试：覆盖 GitHub 地址，例如 file:///tmp/remotes
    repo_base_url: str | None = None
    git_timeout: float = DEFAULT_GIT_TIMEOUT


class GitCommandError(RuntimeError):
    """Git 命令执行失败。"""


def build_clone_url(repo_full_name: str, cfg: WorkspaceConfig) -> str:
    """构造仓库克隆地址；token 仅放在 URL 中，不写入日志。"""
    if cfg.repo_base_url:
        return f"{cfg.repo_base_url.rstrip('/')}/{repo_full_name}.git"
    if cfg.github_token:
        return f"https://x-access-token:{quote(cfg.github_token, safe='')}@github.com/{repo_full_name}.git"
    return f"https://github.com/{repo_full_name}.git"


def redact_url(url: str) -> str:
    """隐藏 URL 中的凭证信息，避免写入日志/异常。"""
    if "@" not in url:
        return url
    scheme, _, rest = url.partition("://")
    if not rest:
        return "****"
    _, _, host = rest.rpartition("@")
    return f"{scheme}://****@{host}"


def _git_env() -> dict[str, str]:
    env = os.environ.copy()
    env["GIT_TERMINAL_PROMPT"] = "0"
    env["GIT_ASKPASS"] = "true"
    # 禁止用户级 git 配置干扰（例如强制 prompt、credential helper）
    env.setdefault("GIT_CONFIG_NOSYSTEM", "1")
    return env


async def run_git(
    args: list[str],
    cwd: Path,
    timeout: float,
    sensitive: tuple[str, ...] = (),
) -> str:
    """异步执行 git 命令；超时或取消时强杀子进程。"""
    proc = await asyncio.create_subprocess_exec(
        "git",
        *args,
        cwd=str(cwd),
        env=_git_env(),
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
    )
    try:
        stdout, stderr = await asyncio.wait_for(proc.communicate(), timeout=timeout)
    except (asyncio.TimeoutError, asyncio.CancelledError):
        proc.kill()
        try:
            await proc.wait()
        except Exception:
            pass
        raise

    if proc.returncode != 0:
        err = stderr.decode("utf-8", errors="replace").strip()
        for secret in sensitive:
            if secret:
                err = err.replace(secret, redact_url(secret))
        raise GitCommandError(f"git {' '.join(args)} 失败（code={proc.returncode}）：{err}")
    return stdout.decode("utf-8", errors="replace")


def _make_read_only(path: Path) -> None:
    """递归移除写权限，确保 Agent 工具无法修改工作区文件。"""
    for root, dirs, files in os.walk(path, topdown=False):
        for name in files:
            p = os.path.join(root, name)
            if not os.path.islink(p):
                os.chmod(p, os.stat(p).st_mode & ~(stat.S_IWUSR | stat.S_IWGRP | stat.S_IWOTH))
        for name in dirs:
            p = os.path.join(root, name)
            if not os.path.islink(p):
                os.chmod(p, os.stat(p).st_mode & ~(stat.S_IWUSR | stat.S_IWGRP | stat.S_IWOTH))
    os.chmod(path, os.stat(path).st_mode & ~(stat.S_IWUSR | stat.S_IWGRP | stat.S_IWOTH))


def _make_writable(path: Path) -> None:
    """递归恢复写权限，供清理前使用。"""
    if not path.exists():
        return
    os.chmod(path, os.stat(path).st_mode | stat.S_IWUSR)
    for root, dirs, files in os.walk(path):
        for name in dirs:
            p = os.path.join(root, name)
            if not os.path.islink(p):
                try:
                    os.chmod(p, os.stat(p).st_mode | stat.S_IWUSR)
                except OSError:
                    pass
        for name in files:
            p = os.path.join(root, name)
            if not os.path.islink(p):
                try:
                    os.chmod(p, os.stat(p).st_mode | stat.S_IWUSR)
                except OSError:
                    pass


def force_rmtree(path: Path) -> None:
    """强制彻底删除目录（兼容只读文件）。"""
    if not path.exists():
        return
    _make_writable(path)
    shutil.rmtree(path)


class TempRepoWorkspace:
    """临时只读 Git 工作区（异步上下文管理器）。

    用法::

        async with TempRepoWorkspace("owner/repo", head_sha, cfg) as ws:
            ...  # ws 为 Path，只读
        # 无论正常退出、异常还是任务取消，目录都会被彻底清理
    """

    def __init__(
        self,
        repo_full_name: str,
        head_sha: str,
        config: WorkspaceConfig | None = None,
        task_id: str | None = None,
        base_sha: str | None = None,
    ) -> None:
        self.repo_full_name = repo_full_name
        self.head_sha = head_sha
        self.base_sha = (base_sha or "").strip() or None
        self.config = config or WorkspaceConfig()
        self.task_id = task_id
        self.path: Path | None = None
        self._cleaned = False

    def _new_path(self) -> Path:
        safe_repo = self.repo_full_name.replace("/", "__")
        suffix = uuid.uuid4().hex[:8]
        prefix = f"{self.task_id}-" if self.task_id else ""
        return self.config.root / f"{prefix}{safe_repo}-{self.head_sha[:12]}-{suffix}"

    async def __aenter__(self) -> Path:
        self.config.root.mkdir(parents=True, exist_ok=True)
        self.path = self._new_path()
        self.path.mkdir(parents=True, exist_ok=False)
        try:
            await self._prepare()
        except BaseException:
            # 包括 CancelledError：准备工作失败/取消时立即清理
            await self._cleanup()
            raise
        return self.path

    async def __aexit__(self, exc_type, exc, tb) -> None:
        await self._cleanup()

    async def _prepare(self) -> None:
        assert self.path is not None
        url = build_clone_url(self.repo_full_name, self.config)
        await run_git(["init", "--quiet"], cwd=self.path, timeout=self.config.git_timeout)
        await run_git(
            ["remote", "add", "origin", url],
            cwd=self.path,
            timeout=self.config.git_timeout,
            sensitive=(url,),
        )
        # 默认 depth=2 以便在未提供 base_sha 时仍可通过 git show 提取当前提交补丁
        await run_git(
            ["fetch", "--depth", "2", "--no-tags", "origin", self.head_sha],
            cwd=self.path,
            timeout=self.config.git_timeout,
            sensitive=(url,),
        )
        if self.base_sha and self.base_sha != self.head_sha:
            try:
                await run_git(
                    ["fetch", "--depth", "1", "--no-tags", "origin", self.base_sha],
                    cwd=self.path,
                    timeout=self.config.git_timeout,
                    sensitive=(url,),
                )
            except GitCommandError as exc:
                logger.warning("拉取 base_sha(%s) 失败，后续可回退单提交补丁：%s", self.base_sha[:12], exc)
        # 注意：拉取 base_sha 后 FETCH_HEAD 会指向 base_sha，必须显式检出 head_sha
        await run_git(
            ["checkout", "--quiet", "--detach", self.head_sha],
            cwd=self.path,
            timeout=self.config.git_timeout,
        )
        head = (
            await run_git(["rev-parse", "HEAD"], cwd=self.path, timeout=self.config.git_timeout)
        ).strip()
        if head != self.head_sha:
            raise GitCommandError(f"检出 Commit 不一致：期望 {self.head_sha}，实际 {head}")
        _make_read_only(self.path)
        logger.info(
            "临时工作区已就绪：repo=%s sha=%s path=%s",
            self.repo_full_name,
            self.head_sha[:12],
            self.path,
        )

    async def _cleanup(self) -> None:
        if self._cleaned or self.path is None:
            return
        self._cleaned = True
        path = self.path
        try:
            root = self.config.root.resolve()
            resolved = path.resolve()
            if not resolved.is_relative_to(root):
                logger.error("拒绝清理工作区外路径：%s", resolved)
                return
            await asyncio.to_thread(force_rmtree, path)
            logger.info("临时工作区已销毁：%s", path)
        except Exception:
            logger.exception("清理临时工作区失败：%s", path)


def cleanup_orphans(root: Path, max_age_seconds: float) -> int:
    """清理进程崩溃遗留的过期工作区目录，返回清理数量。"""
    if not root.exists():
        return 0
    removed = 0
    now = time.time()
    for child in root.iterdir():
        if not child.is_dir():
            continue
        try:
            if now - child.stat().st_mtime < max_age_seconds:
                continue
            force_rmtree(child)
            removed += 1
            logger.info("已清理遗留工作区：%s", child)
        except Exception:
            logger.exception("清理遗留工作区失败：%s", child)
    return removed
