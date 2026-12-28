import unittest

from app.diff_parser import parse_and_trim_diff, parse_diff, score_file


def make_diff(path: str, body_lines: list[str], *, header: str = "") -> str:
    body = "\n".join(body_lines)
    return (
        f"diff --git a/{path} b/{path}\n"
        f"--- a/{path}\n"
        f"+++ b/{path}\n"
        f"@@ -1,1 +1,{max(1, len(body_lines))} @@{header}\n"
        f"{body}\n"
    )


class DiffParserTest(unittest.TestCase):
    def test_parse_hunk_line_numbers(self) -> None:
        diff = """diff --git a/app/main.py b/app/main.py
index 1111111..2222222 100644
--- a/app/main.py
+++ b/app/main.py
@@ -10,4 +10,6 @@ def foo():
 context1
-old_line
+new_line1
+new_line2
 context2
"""
        files = parse_diff(diff)
        self.assertEqual(len(files), 1)
        f = files[0]
        self.assertEqual(f.path, "app/main.py")
        self.assertEqual((f.additions, f.deletions), (2, 1))
        self.assertEqual(len(f.hunks), 1)
        h = f.hunks[0]
        self.assertEqual((h.old_start, h.old_count, h.new_start, h.new_count), (10, 4, 10, 6))
        self.assertEqual(h.added_lines, [11, 12])
        # 右侧合法行号 = Hunk 内新增行 + 上下文行
        self.assertEqual(h.right_lines, {10, 11, 12, 13})
        self.assertEqual(f.valid_right_lines, {10, 11, 12, 13})

    def test_blacklist_filters(self) -> None:
        diff = "".join(
            [
                make_diff("go.sum", ["+module x v1.0.0"]),
                make_diff("app/deps.lock", ["+locked = true"]),
                make_diff("api/v1/service.pb.go", ["+// generated"]),
                make_diff("vendor/lib/x.go", ["+package lib"]),
                "diff --git a/img.png b/img.png\nBinary files a/img.png and b/img.png differ\n",
                "diff --git a/old.py b/old.py\ndeleted file mode 100644\n--- a/old.py\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-a\n-b\n",
                "diff --git a/a.py b/b.py\nsimilarity index 100%\nrename from a.py\nrename to b.py\n",
                "diff --git a/fmt.go b/fmt.go\n--- a/fmt.go\n+++ b/fmt.go\n@@ -1,2 +1,2 @@\n-    x := 1\n+x := 1\n",
                make_diff("app/main.py", ["+print('hello')"]),
            ]
        )
        parsed = parse_and_trim_diff(diff, max_files=15)
        self.assertEqual([f.path for f in parsed.files], ["app/main.py"])
        reasons = {s.path: s.reason for s in parsed.skipped}
        self.assertIn("锁文件", reasons["go.sum"])
        self.assertIn("锁文件", reasons["app/deps.lock"])
        self.assertIn("生成代码", reasons["api/v1/service.pb.go"])
        self.assertIn("vendor", reasons["vendor/lib/x.go"])
        self.assertIn("二进制", reasons["img.png"])
        self.assertIn("纯删除", reasons["old.py"])
        self.assertIn("重命名", reasons["b.py"])
        self.assertIn("纯空白", reasons["fmt.go"])

    def test_truncate_top_files_and_priority(self) -> None:
        parts: list[str] = []
        # 20 个源码文件，改动行数依次递增
        for idx in range(20):
            path = f"pkg/mod{idx}/file{idx}.go"
            added = [f"+line {idx}-{j}" for j in range(idx + 1)]
            parts.append(make_diff(path, added))
        parsed = parse_and_trim_diff("".join(parts), max_files=15)
        self.assertEqual(len(parsed.files), 15)
        truncated = [s for s in parsed.skipped if "上限" in s.reason]
        self.assertEqual(len(truncated), 5)
        # 改动行数最多的 mod19 应排在第一位
        self.assertEqual(parsed.files[0].path, "pkg/mod19/file19.go")
        # 优先级单调不增
        priorities = [f.priority for f in parsed.files]
        self.assertEqual(priorities, sorted(priorities, reverse=True))
        # 最大的 5 个文件被保留，最小的 5 个被截断
        skipped_paths = {s.path for s in truncated}
        for idx in range(5):
            self.assertIn(f"pkg/mod{idx}/file{idx}.go", skipped_paths)

    def test_score_prefers_source_over_docs_and_penalizes_tests(self) -> None:
        src = parse_diff(make_diff("app/auth.go", ["+a", "+b"]))[0]
        doc = parse_diff(make_diff("docs/readme.md", ["+a", "+b"]))[0]
        test = parse_diff(make_diff("app/auth_test.go", ["+a", "+b"]))[0]
        self.assertGreater(score_file(src), score_file(doc))
        self.assertGreater(score_file(src), score_file(test))

    def test_valid_right_lines_map(self) -> None:
        diff = "".join(
            [
                make_diff("app/a.py", ["+new_a"]),
                make_diff("app/b.py", ["+new_b1", "+new_b2"]),
            ]
        )
        parsed = parse_and_trim_diff(diff)
        vmap = parsed.valid_right_lines_map()
        self.assertEqual(set(vmap.keys()), {"app/a.py", "app/b.py"})
        self.assertIn(1, vmap["app/a.py"])


if __name__ == "__main__":
    unittest.main()
