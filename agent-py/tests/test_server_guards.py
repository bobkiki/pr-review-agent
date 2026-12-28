import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace

# 允许直接运行 `unittest discover` 时找到 gen/reviewer
_GEN_DIR = Path(__file__).resolve().parents[1] / "gen"
if str(_GEN_DIR) not in sys.path:
    sys.path.insert(0, str(_GEN_DIR))

from server import ReviewerServicer, prepare_redacted_diff, validate_byok_base_url


class ServerGuardsTest(unittest.IsolatedAsyncioTestCase):
    def test_validate_byok_base_url_ssrf_guard(self) -> None:
        self.assertEqual(validate_byok_base_url(""), "")
        self.assertEqual(
            validate_byok_base_url("https://api.deepseek.com/v1"),
            "https://api.deepseek.com/v1",
        )
        for bad in (
            "http://api.deepseek.com/v1",
            "https://127.0.0.1:8080/v1",
            "https://169.254.169.254/latest/meta-data/",
            "https://10.0.0.2/v1",
            "https://localhost:11434/v1",
            "https://postgres:5432",
            "https://user:pw@api.deepseek.com/v1",
        ):
            with self.assertRaises(ValueError, msg=f"应拦截危险 URL: {bad}"):
                validate_byok_base_url(bad)

    def test_prepare_redacted_diff_before_graph_checkpoint(self) -> None:
        secret = "sk-" + "LiveSecretKey9876543210"
        redacted, findings = prepare_redacted_diff(f"diff --git a/a.py b/a.py\n+KEY = \"{secret}\"\n")
        self.assertNotIn(secret, redacted)
        self.assertIn("[REDACTED_SECRET]", redacted)
        self.assertEqual(len(findings), 1)
        self.assertEqual(findings[0]["category"], "security")

    async def test_resolve_diff_text_inline_and_git_fallback(self) -> None:
        # 1. gRPC 直接传入 diff_text 优先（无需跨容器共享 /tmp）
        req_inline = SimpleNamespace(
            diff_text="diff --git a/a.py b/a.py\n+x = 1\n",
            diff_path="/nonexistent/container/tmp.patch",
            base_sha="",
            head_sha="abc",
        )
        resolved = await ReviewerServicer._resolve_diff_text(req_inline, "")
        self.assertIn("+x = 1", resolved)

        # 2. diff_text 为空且跨容器 diff_path 不可达时，能从本地 Git 工作区回退提取单提交补丁
        with tempfile.TemporaryDirectory(prefix="srv-git-") as tmp:
            ws = Path(tmp)
            env = {
                "PATH": "/usr/local/bin:/usr/bin:/bin:/opt/homebrew/bin",
                "GIT_AUTHOR_NAME": "t",
                "GIT_AUTHOR_EMAIL": "t@e.com",
                "GIT_COMMITTER_NAME": "t",
                "GIT_COMMITTER_EMAIL": "t@e.com",
            }
            subprocess.run(["git", "init", "-q"], cwd=ws, env=env, check=True)
            (ws / "hello.py").write_text("def f():\n    return 42\n", encoding="utf-8")
            subprocess.run(["git", "add", "hello.py"], cwd=ws, env=env, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "init"], cwd=ws, env=env, check=True)
            head = subprocess.run(
                ["git", "rev-parse", "HEAD"], cwd=ws, env=env, check=True, capture_output=True, text=True
            ).stdout.strip()

            req_git = SimpleNamespace(
                diff_text="",
                diff_path="/missing/cross-container.patch",
                base_sha="",
                head_sha=head,
            )
            fallback_diff = await ReviewerServicer._resolve_diff_text(req_git, str(ws))
            self.assertIn("+def f():", fallback_diff)


if __name__ == "__main__":
    unittest.main()
