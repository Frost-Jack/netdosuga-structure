"""Exercise the actual script report handlers without services or network calls."""
import ast
from contextlib import redirect_stdout
import io
import json
from pathlib import Path
import unittest
from unittest.mock import patch


class TestReportPrivacy(unittest.TestCase):
    def execute_report(self, script, fail):
        path = Path(__file__).parent / script
        module = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
        main = next(node for node in reversed(module.body) if isinstance(node, ast.Try))
        replacement = "raise AssertionError(fixture_details)" if fail else "REPORT={'passed':True,'checks':[],'fixture':'success'}"
        main.body = [ast.copy_location(ast.parse(replacement).body[0], main.body[0])]
        ast.fix_missing_locations(module)
        captured = {}
        real_path = Path

        class ReportPath:
            def __init__(self, value):
                self.value = value

            @property
            def name(self):
                return real_path(self.value).name

            def mkdir(self, **kwargs):
                pass

            def write_text(self, text, **kwargs):
                captured["report"] = json.loads(text)

        secrets = ("fixture-cookie-secret", "fixture-payment-link", "fixture-ticket-secret", "fixture-raw-bank-body")
        details = ("POST", "/tickets/" + secrets[2] + "/redeem", {"cookie": secrets[0], "payment": {"form_url": secrets[1]}, "tickets": [{"code": secrets[2]}], "raw": secrets[3]})
        output = io.StringIO()
        with patch("pathlib.Path", ReportPath), redirect_stdout(output):
            try:
                exec(compile(module, str(path), "exec"), {"__file__": str(path), "fixture_details": details})
            except SystemExit as error:
                self.assertEqual(error.code, 1 if fail else 0)
        return captured["report"], output.getvalue(), secrets

    def test_failed_reports_do_not_export_sensitive_details(self):
        for script in ("business.py", "mvp.py", "smoke.py"):
            with self.subTest(script=script):
                report, output, secrets = self.execute_report(script, True)
                exported = json.dumps(report) + output
                self.assertTrue(all(secret not in exported for secret in secrets), "sensitive failure details were exported")
                self.assertTrue(not output, "failed report must not be printed")
                self.assertEqual(set(report), {"passed", "failure"})
                self.assertTrue(isinstance(report["failure"], dict), "failure must contain safe location metadata")
                self.assertEqual(report["failure"]["type"], "AssertionError")
                self.assertEqual(report["failure"]["file"], script)
                self.assertTrue(isinstance(report["failure"]["line"], int) and report["failure"]["line"] > 0)
                self.assertEqual(set(report["failure"]), {"type", "file", "line"})

    def test_successful_report_format_is_preserved(self):
        for script in ("business.py", "mvp.py", "smoke.py"):
            with self.subTest(script=script):
                report, output, _ = self.execute_report(script, False)
                self.assertEqual(report, {"passed": True, "checks": [], "fixture": "success"})
                printed = json.loads(output)
                if script == "smoke.py":
                    self.assertEqual(printed, {"passed": True, "checks": 0, "report": "platform/test-results/smoke.json", "failure": None})
                else:
                    self.assertEqual(printed, report)


if __name__ == "__main__":
    unittest.main()
