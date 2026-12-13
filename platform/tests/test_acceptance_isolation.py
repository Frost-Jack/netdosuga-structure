"""Local acceptance runs cannot inherit a configured bank merchant."""

import os
import unittest
from pathlib import Path
from unittest.mock import patch

import acceptance_run


class AcceptanceProviderIsolation(unittest.TestCase):
    def test_local_provider_env_removes_merchant_and_compose_overrides(self):
        source = {"PAYMENT_MODE": "sber-test", "SBER_USERNAME": "fixture-merchant",
                  "SBER_PASSWORD": "fixture-secret", "SBER_CA_FILE": "/private/fixture.pem",
                  "sber_future_setting": "fixture", "COMPOSE_FILE": "bank.yaml",
                  "COMPOSE_PROFILES": "bank", "COMPOSE_ENV_FILES": "merchant.env",
                  "PATH": "keep-path"}
        result = acceptance_run.local_provider_env(source)
        self.assertEqual(result, {"PAYMENT_MODE": "mock", "PATH": "keep-path"})
        self.assertEqual(source["PAYMENT_MODE"], "sber-test")

    def test_every_child_command_receives_local_provider_env(self):
        for explicit in (None, {"PAYMENT_MODE": "sber-test", "SBER_PASSWORD": "fixture-secret"}):
            with self.subTest(explicit=explicit is not None):
                with patch.dict(os.environ, {"PAYMENT_MODE": "sber-test", "SBER_CA_FILE": "fixture.pem"}):
                    with patch.object(acceptance_run.subprocess, "run") as child:
                        child.return_value.stdout = "ok"
                        self.assertEqual(acceptance_run.command(["fixture"], env=explicit), "ok")
                        environment = child.call_args.kwargs["env"]
                        self.assertEqual(environment["PAYMENT_MODE"], "mock")
                        self.assertFalse(any(key.upper().startswith("SBER_") for key in environment))

    def test_stack_uses_explicit_empty_bootstrap_and_mock(self):
        with patch.dict(os.environ, {"PAYMENT_MODE": "sber-test", "SBER_USERNAME": "fixture-merchant"}):
            stack = acceptance_run.Stack("isolation-fixture", Path("unused-isolation-fixture"))
        self.assertEqual(stack.env["PAYMENT_MODE"], "mock")
        self.assertNotIn("SBER_USERNAME", stack.env)
        index = stack.args.index("--env-file")
        self.assertEqual(stack.args[index + 1], acceptance_run.PLATFORM / "tests/bootstrap.env")


if __name__ == "__main__":
    unittest.main()
