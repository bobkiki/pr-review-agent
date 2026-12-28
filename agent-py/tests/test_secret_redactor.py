import unittest

from app.secret_redactor import (
    REDACTED,
    redact_diff,
    redact_for_prompt,
    redact_text,
    shannon_entropy,
)


class SecretRedactorTest(unittest.TestCase):
    def test_entropy(self) -> None:
        self.assertEqual(shannon_entropy("aaaa"), 0.0)
        self.assertGreater(shannon_entropy("Zx9Qw3Er7Ty1Ui5Op8As2Df6Gh0Jk4Lm"), 4.5)

    def test_redact_text_patterns(self) -> None:
        sk = "sk-" + "A1b2C3d4E5f6G7h8"
        aws = "AKIA" + "TEST123456789012"
        ghp = "ghp_" + "a1b2c3d4e5f6g7h8i9j0"
        password = "S3cureP@ssw0rd!"
        conn = "postgres://admin:dbpass123@db.internal:5432/prod"
        high = "Zx9Qw3Er7Ty1Ui5Op8As2Df6Gh0Jk4Lm"
        private_header = "-----BEGIN RSA PRIVATE KEY-----"

        text = (
            f"line1\n"
            f'api_key = "{sk}"\n'
            f"aws = {aws}\n"
            f"github = {ghp}\n"
            f'password = "{password}"\n'
            f"dsn = {conn}\n"
            f"token_value = {high}\n"
            f"{private_header}\n"
        )
        result = redact_text(text, file_path="app/config.py")
        self.assertTrue(result.has_secrets)
        for secret in (sk, aws, ghp, password, conn, high, private_header):
            self.assertNotIn(secret, result.redacted_text)
        self.assertIn(REDACTED, result.redacted_text)
        # 保留 key 结构，仅替换值
        self.assertIn(f'api_key = "{REDACTED}"', result.redacted_text)
        self.assertIn(f'password = "{REDACTED}"', result.redacted_text)
        # 告警锚定到原始行号且全部为 CRITICAL
        line_by_rule = {f.rule: f for f in result.findings}
        self.assertEqual(line_by_rule["openai_sk_key"].line, 2)
        self.assertEqual(line_by_rule["aws_access_key_id"].line, 3)
        self.assertEqual(line_by_rule["github_pat"].line, 4)
        self.assertEqual(line_by_rule["hardcoded_credential"].line, 5)
        self.assertEqual(line_by_rule["connection_string"].line, 6)
        self.assertEqual(line_by_rule["high_entropy"].line, 7)
        self.assertEqual(line_by_rule["private_key_header"].line, 8)
        for f in result.findings:
            self.assertEqual(f.severity, "CRITICAL")
            self.assertEqual(f.file_path, "app/config.py")

    def test_placeholders_not_flagged(self) -> None:
        text = (
            'password = "${DB_PASSWORD}"\n'
            'api_key = "changeme"\n'
            'token = "your_token_here"\n'
            'secret = "[REDACTED_SECRET]"\n'
            'url = "https://example.com/docs"\n'
        )
        result = redact_text(text)
        self.assertFalse(result.has_secrets, result.findings)
        self.assertEqual(result.redacted_text, text)

    def test_redact_diff_line_mapping(self) -> None:
        sk = "sk-" + "A1b2C3d4E5f6G7h8"
        diff = (
            "diff --git a/app/settings.py b/app/settings.py\n"
            "--- a/app/settings.py\n"
            "+++ b/app/settings.py\n"
            "@@ -10,3 +10,4 @@\n"
            " import os\n"
            "+API_KEY = \"" + sk + "\"\n"
            " def load():\n"
            "     pass\n"
        )
        result = redact_diff(diff)
        self.assertTrue(result.has_secrets)
        self.assertNotIn(sk, result.redacted_text)
        self.assertIn(f'+API_KEY = "{REDACTED}"', result.redacted_text)
        f = next(x for x in result.findings if x.rule == "openai_sk_key")
        self.assertEqual(f.file_path, "app/settings.py")
        self.assertEqual(f.line, 11)
        self.assertEqual(f.side, "RIGHT")

        review = f.as_review_finding()
        self.assertEqual(review["severity"], "CRITICAL")
        self.assertEqual(review["category"], "security")
        self.assertEqual(review["line"], 11)
        self.assertEqual(review["file_path"], "app/settings.py")

    def test_redact_for_prompt_dispatch(self) -> None:
        diff = (
            "diff --git a/a.py b/a.py\n--- a/a.py\n+++ b/a.py\n"
            "@@ -1,1 +1,1 @@\n"
            '-old = "safe"\n'
            '+new = "sk-' + "A1b2C3d4E5f6G7h8" + '"\n'
        )
        res = redact_for_prompt(diff, is_diff=True)
        self.assertTrue(res.has_secrets)
        self.assertNotIn("A1b2C3d4E5f6G7h8", res.redacted_text)


if __name__ == "__main__":
    unittest.main()
