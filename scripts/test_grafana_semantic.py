"""Check the per-profile deadlines on the semantic acceptance path."""

from contextlib import contextmanager
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import acceptance_suite as suite
import shared_index_oracle as oracle


class SemanticDeadlines(unittest.TestCase):
    def options(self, *extra):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "report"
            run = {"status": "BLOCKED"}
            command = ["--archive", "archive.zip", "--output", str(output), "--sha256", "a" * 64, *extra]
            with patch.object(suite, "run_in_workspace", return_value=run) as workspace:
                self.assertEqual(suite.main(command), 1)
            return workspace.call_args.args[0]

    def test_workspace_deadline_is_scoped_to_the_host_and_profile(self):
        for arm in ([], ["--engine", "--oracle-backend", "oracle", "--oracle-backend-manifest", __file__]):
            args = self.options("--corpus", "grafana", *arm)
            for name in ("grafana/committed-workspace", "grafana/filtered-workspace"):
                with self.subTest(name=name, arm=arm):
                    self.assertEqual(suite.profile_options(args, "darwin/arm64", name).timeout, 360)
                    self.assertEqual(suite.profile_options(args, "linux/amd64", name).timeout, 120)
            for name in ("grafana/logger-module", "etcd/committed-workspace"):
                self.assertEqual(suite.profile_options(args, "darwin/arm64", name).timeout, 120)
            self.assertEqual(args.timeout, 120)

    def test_explicit_and_calibration_deadlines_are_unchanged(self):
        name = "grafana/filtered-workspace"
        for extra, seconds in ((["--calibrate"], 120), (["--timeout", "120"], 120),
                               (["--timeout", "9"], 9), (["--timeout", "720"], 720)):
            with self.subTest(extra=extra):
                args = self.options("--profile", name, *extra)
                self.assertEqual(suite.profile_options(args, "darwin/arm64", name).timeout, seconds)

    def test_darwin_cleanup_error_keeps_the_oracle_deadline_visible(self):
        @contextmanager
        def peer(*args, **kwargs):
            try:
                yield SimpleNamespace(initialize=None)
            finally:
                raise PermissionError("group has already exited")

        def timeout(*args, **kwargs):
            raise TimeoutError("protocol response deadline")

        trace = SimpleNamespace(call=timeout, tree=None)
        with (patch.object(oracle.scale, "lsp", peer),
              self.assertRaisesRegex(ValueError, "initialization.*120.*PermissionError"),
              oracle.oracle_session(SimpleNamespace(timeout=120), {}, Path.cwd(), Path.cwd(), trace, {})):
            self.fail("navigation started before a successful handshake")

    def test_failure_after_initialize_stays_a_navigation_failure(self):
        @contextmanager
        def peer(*args, **kwargs):
            yield SimpleNamespace(initialize=None)

        trace = SimpleNamespace(call=lambda *a, **k: None, tree=None)
        with (patch.object(oracle.scale, "lsp", peer), self.assertRaisesRegex(TimeoutError, "navigation"),
              oracle.oracle_session(SimpleNamespace(timeout=120), {}, Path.cwd(), Path.cwd(), trace, {})):
            raise TimeoutError("navigation")
