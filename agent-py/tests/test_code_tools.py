import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from app import code_tools


def _git(cwd: Path, *args: str) -> str:
    env = os.environ.copy()
    env.update(
        {
            "GIT_AUTHOR_NAME": "tester",
            "GIT_AUTHOR_EMAIL": "tester@example.com",
            "GIT_COMMITTER_NAME": "tester",
            "GIT_COMMITTER_EMAIL": "tester@example.com",
        }
    )
    return subprocess.run(
        ["git", *args], cwd=str(cwd), env=env, check=True, capture_output=True, text=True
    ).stdout.strip()


class CodeToolsTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory(prefix="code-tools-")
        self.root = Path(self.tmp.name)
        (self.root / "pkg").mkdir()
        (self.root / "pkg" / "service.go").write_text(
            "package pkg\n"
            "\n"
            "type Server struct {\n"
            "    Addr string\n"
            "}\n"
            "\n"
            "func NewServer(addr string) *Server {\n"
            "    return &Server{Addr: addr}\n"
            "}\n"
            "\n"
            "func (s *Server) Handle() error {\n"
            "    return nil\n"
            "}\n"
        )
        (self.root / "app.py").write_text(
            "class Worker:\n"
            "    def run(self):\n"
            "        return helper()\n"
            "\n"
            "@staticmethod\n"
            "def helper():\n"
            "    return 1\n"
        )
        (self.root / "caller.py").write_text("from app import helper\n\nhelper()\n")
        (self.root / "big.txt").write_text("".join(f"line {i}\n" for i in range(1, 301)))
        (self.root / "vendor").mkdir()
        (self.root / "vendor" / "lib.py").write_text("helper()\n")

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_read_file_range_and_limits(self) -> None:
        res = code_tools.read_file_range(self.root, "big.txt", 10, 15)
        self.assertEqual(res["start_line"], 10)
        self.assertEqual(res["end_line"], 15)
        self.assertIn("10: line 10", res["content"])
        self.assertIn("15: line 15", res["content"])
        self.assertFalse(res["truncated"])

        # 超过单次上限自动截断
        res2 = code_tools.read_file_range(self.root, "big.txt", 1, 300)
        self.assertEqual(res2["end_line"], code_tools.DEFAULT_MAX_LINES)
        self.assertTrue(res2["truncated"])

        with self.assertRaises(ValueError):
            code_tools.read_file_range(self.root, "../outside.txt")

    def test_search_symbol_references(self) -> None:
        res = code_tools.search_symbol_references(self.root, "helper")
        paths = {r["path"] for r in res["results"]}
        self.assertIn("app.py", paths)
        self.assertIn("caller.py", paths)
        self.assertNotIn("vendor/lib.py", paths)
        # 词边界：搜索 help 不应命中 helper
        res2 = code_tools.search_symbol_references(self.root, "help")
        self.assertEqual(res2["count"], 0)

    def test_get_symbol_definition_go(self) -> None:
        struct_res = code_tools.get_symbol_definition(self.root, "Server", "pkg/service.go")
        self.assertEqual(struct_res["count"], 1)
        d = struct_res["definitions"][0]
        self.assertEqual(d["kind"], "struct")
        self.assertIn("type Server struct", d["text"])

        fn_res = code_tools.get_symbol_definition(self.root, "NewServer")
        self.assertEqual(fn_res["definitions"][0]["kind"], "function")
        self.assertIn("func NewServer", fn_res["definitions"][0]["text"])

        method_res = code_tools.get_symbol_definition(self.root, "Handle")
        self.assertEqual(method_res["definitions"][0]["kind"], "method")
        self.assertIn("func (s *Server) Handle()", method_res["definitions"][0]["text"])

    def test_get_symbol_definition_python(self) -> None:
        cls_res = code_tools.get_symbol_definition(self.root, "Worker")
        d = cls_res["definitions"][0]
        self.assertEqual(d["kind"], "class")
        self.assertIn("class Worker", d["text"])
        self.assertIn("def run", d["text"])

        fn_res = code_tools.get_symbol_definition(self.root, "helper", "app.py")
        d = fn_res["definitions"][0]
        self.assertEqual(d["kind"], "function")
        self.assertIn("@staticmethod", d["text"])
        self.assertIn("def helper", d["text"])

    def test_get_git_history(self) -> None:
        _git(self.root, "init", "--quiet", "-b", "main")
        _git(self.root, "add", "app.py")
        _git(self.root, "commit", "--quiet", "-m", "add app helper")
        _git(self.root, "add", "pkg/service.go")
        _git(self.root, "commit", "--quiet", "-m", "add go server")

        res = code_tools.get_git_history(self.root, "pkg/service.go", 1, 5)
        subjects = [c["subject"] for c in res["commits"]]
        self.assertEqual(subjects[0], "add go server")

        log_res = code_tools.get_git_history(self.root, max_commits=10)
        subjects = {c["subject"] for c in log_res["commits"]}
        self.assertEqual(subjects, {"add app helper", "add go server"})

    def test_path_traversal_blocked(self) -> None:
        with self.assertRaises(ValueError):
            code_tools.read_file_range(self.root, "/etc/passwd")
        with self.assertRaises(ValueError):
            code_tools.get_symbol_definition(self.root, "foo", "../app.py")

    def test_tools_redact_secrets_before_returning(self) -> None:
        leaked_sk = "sk-" + "LiveSecretKey9876543210"
        leaked_dsn = "postgres://admin:Sup3rS3cretPw@db.example.com:5432/prod"
        (self.root / "secrets.py").write_text(
            f'def connect_db():\n    key = "{leaked_sk}"\n    dsn = "{leaked_dsn}"\n    return dsn\n'
        )
        r1 = code_tools.read_file_range(self.root, "secrets.py", 1, 4)
        self.assertNotIn(leaked_sk, r1["content"])
        self.assertNotIn("Sup3rS3cretPw", r1["content"])
        self.assertIn("[REDACTED_SECRET]", r1["content"])

        r2 = code_tools.search_symbol_references(self.root, "leaked_sk")
        # 即使按文本行返回，也不得暴露真实密钥
        r3 = code_tools.get_symbol_definition(self.root, "connect_db", "secrets.py")
        self.assertEqual(r3["count"], 1)
        self.assertNotIn(leaked_sk, r3["definitions"][0]["text"])
        self.assertNotIn("Sup3rS3cretPw", r3["definitions"][0]["text"])
        self.assertIn("[REDACTED_SECRET]", r3["definitions"][0]["text"])
        _ = r2


class MCPServerSmokeTest(unittest.IsolatedAsyncioTestCase):
    async def test_list_and_call_tools(self) -> None:
        from mcp.client.session import ClientSession
        from mcp.client.stdio import StdioServerParameters, stdio_client

        agent_dir = Path(__file__).resolve().parent.parent
        with tempfile.TemporaryDirectory(prefix="mcp-ws-") as tmp:
            root = Path(tmp)
            (root / "demo.py").write_text("def hello():\n    return 1\n")
            env = os.environ.copy()
            env["PR_REVIEW_WORKSPACE"] = str(root)
            params = StdioServerParameters(
                command=sys.executable,
                args=[str(agent_dir / "mcp_server.py")],
                cwd=str(agent_dir),
                env=env,
            )
            async with stdio_client(params) as (read, write):
                async with ClientSession(read, write) as session:
                    await session.initialize()
                    tools = await session.list_tools()
                    names = {t.name for t in tools.tools}
                    self.assertEqual(
                        names,
                        {
                            "read_file_range",
                            "search_symbol_references",
                            "get_symbol_definition",
                            "get_git_history",
                        },
                    )
                    result = await session.call_tool("read_file_range", {"path": "demo.py", "start_line": 1, "end_line": 2})
                    text = result.content[0].text
                    data = json.loads(text)
                    self.assertEqual(data["total_lines"], 2)
                    self.assertIn("def hello", data["content"])

                    result2 = await session.call_tool("get_symbol_definition", {"symbol": "hello"})
                    data2 = json.loads(result2.content[0].text)
                    self.assertEqual(data2["definitions"][0]["kind"], "function")


if __name__ == "__main__":
    unittest.main()
