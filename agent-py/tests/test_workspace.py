import asyncio
import os
import shutil
import stat
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

from app.workspace import (
    GitCommandError,
    TempRepoWorkspace,
    WorkspaceConfig,
    build_clone_url,
    cleanup_orphans,
    redact_url,
)


def _git(*args: str, cwd: Path) -> str:
    env = os.environ.copy()
    env["GIT_TERMINAL_PROMPT"] = "0"
    out = subprocess.run(
        ["git", *args], cwd=str(cwd), env=env, check=True, capture_output=True, text=True
    )
    return out.stdout.strip()


class TempRepoWorkspaceTest(unittest.IsolatedAsyncioTestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.base = Path(tempfile.mkdtemp(prefix="ws-test-"))
        origin = cls.base / "origin"
        origin.mkdir()
        _git("init", "--quiet", "-b", "main", cwd=origin)
        _git("config", "user.name", "tester", cwd=origin)
        _git("config", "user.email", "tester@example.com", cwd=origin)
        (origin / "demo.txt").write_text("commit A\n")
        _git("add", "demo.txt", cwd=origin)
        _git("commit", "--quiet", "-m", "A", cwd=origin)
        cls.sha_a = _git("rev-parse", "HEAD", cwd=origin)

        (origin / "demo.txt").write_text("commit B\n")
        _git("add", "demo.txt", cwd=origin)
        _git("commit", "--quiet", "-m", "B", cwd=origin)
        cls.sha_b = _git("rev-parse", "HEAD", cwd=origin)

        cls.remotes = cls.base / "remotes"
        bare = cls.remotes / "testowner" / "demo.git"
        bare.parent.mkdir(parents=True)
        _git("clone", "--quiet", "--bare", str(origin), str(bare), cwd=cls.base)
        # 允许按任意 Commit SHA 浅拉取（模拟 GitHub 行为）
        _git("config", "uploadpack.allowAnySHA1InWant", "true", cwd=bare)
        _git("config", "uploadpack.allowReachableSHA1InWant", "true", cwd=bare)
        cls.bare = bare

    @classmethod
    def tearDownClass(cls) -> None:
        shutil.rmtree(cls.base, ignore_errors=True)

    def setUp(self) -> None:
        self.ws_root = self.base / f"ws-{time.time_ns()}"
        self.cfg = WorkspaceConfig(
            root=self.ws_root,
            repo_base_url=f"file://{self.remotes}",
            git_timeout=30,
        )

    async def test_clone_at_commit_readonly_and_cleanup(self) -> None:
        captured: Path | None = None
        async with TempRepoWorkspace("testowner/demo", self.sha_a, self.cfg, task_id="t1") as ws:
            captured = ws
            self.assertTrue(ws.exists())
            self.assertEqual((ws / "demo.txt").read_text(), "commit A\n")
            self.assertEqual(_git("rev-parse", "HEAD", cwd=ws), self.sha_a)
            # --depth 1 浅克隆：只有 1 个提交
            self.assertEqual(_git("rev-list", "--count", "HEAD", cwd=ws), "1")
            # 工作区只读：不能修改文件或新建文件
            self.assertEqual(stat.S_IMODE((ws / "demo.txt").stat().st_mode) & stat.S_IWUSR, 0)
            with self.assertRaises(PermissionError):
                (ws / "demo.txt").write_text("tampered")
            with self.assertRaises(PermissionError):
                (ws / "new.txt").write_text("new")
        self.assertIsNotNone(captured)
        self.assertFalse(captured.exists())

    async def test_checkout_head_when_base_sha_provided(self) -> None:
        # 同时传入 base_sha 时，拉取 base 会覆盖 FETCH_HEAD；必须仍检出 head_sha
        async with TempRepoWorkspace(
            "testowner/demo", self.sha_b, self.cfg, base_sha=self.sha_a
        ) as ws:
            self.assertEqual(_git("rev-parse", "HEAD", cwd=ws), self.sha_b)
            self.assertEqual((ws / "demo.txt").read_text(), "commit B\n")

    async def test_cleanup_on_exception(self) -> None:
        captured: Path | None = None
        with self.assertRaises(RuntimeError):
            async with TempRepoWorkspace("testowner/demo", self.sha_b, self.cfg) as ws:
                captured = ws
                raise RuntimeError("boom")
        self.assertIsNotNone(captured)
        self.assertFalse(captured.exists())

    async def test_cleanup_on_cancel(self) -> None:
        started = asyncio.Event()
        captured: dict[str, Path] = {}

        async def worker() -> None:
            async with TempRepoWorkspace("testowner/demo", self.sha_a, self.cfg) as ws:
                captured["path"] = ws
                started.set()
                await asyncio.sleep(30)

        task = asyncio.create_task(worker())
        await asyncio.wait_for(started.wait(), timeout=10)
        task.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await task
        self.assertFalse(captured["path"].exists())

    async def test_bad_sha_cleans_up(self) -> None:
        with self.assertRaises(GitCommandError):
            async with TempRepoWorkspace("testowner/demo", "0" * 40, self.cfg):
                self.fail("不应进入工作区")
        leftovers = [p for p in self.ws_root.iterdir()] if self.ws_root.exists() else []
        self.assertEqual(leftovers, [])

    async def test_cleanup_orphans(self) -> None:
        self.ws_root.mkdir(parents=True, exist_ok=True)
        old_dir = self.ws_root / "old-task"
        fresh_dir = self.ws_root / "fresh-task"
        old_dir.mkdir()
        fresh_dir.mkdir()
        (old_dir / "file.txt").write_text("x")
        (old_dir / "file.txt").chmod(0o444)
        old_ts = time.time() - 7200
        os.utime(old_dir, (old_ts, old_ts))

        removed = cleanup_orphans(self.ws_root, max_age_seconds=3600)
        self.assertEqual(removed, 1)
        self.assertFalse(old_dir.exists())
        self.assertTrue(fresh_dir.exists())

    def test_clone_url_and_redact(self) -> None:
        token = "ghp_" + "x" * 20
        cfg = WorkspaceConfig(github_token=token)
        url = build_clone_url("owner/repo", cfg)
        self.assertIn("x-access-token:", url)
        self.assertIn("github.com/owner/repo.git", url)
        redacted = redact_url(url)
        self.assertNotIn(token, redacted)
        self.assertIn("github.com/owner/repo.git", redacted)


if __name__ == "__main__":
    unittest.main()
