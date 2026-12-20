"""Check the per-profile deadlines on the semantic acceptance path."""

from contextlib import contextmanager
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import acceptance_runtime
import acceptance_suite as suite
import scale_request_path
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

    def test_workspace_startup_reaches_only_cold_native_mcp_and_editor(self):
        def run(*, engine=False, corpus="grafana", name="committed-workspace", host="darwin/arm64",
                timeout=360, frontend="lsp", warm=0, maximum=None):
            options = SimpleNamespace(backend="gopls", broker="goplsd", manifest="backend.json", go="go",
                                      engine=engine, frontend=frontend, timeout=timeout, max_reference_load1=maximum)
            # Both macOS Grafana workspaces analyze a frozen Linux graph.
            spec = dict(profileID=name, target="linux/amd64", warmRepeats=warm)
            with patch.object(acceptance_runtime, "host_target", return_value=host):
                oracle.allow_workspace_startup(options, corpus, spec)
            return scale_request_path.serve_command(options, Path("runtime"))

        for arm in (True, False):
            for name in ("committed-workspace", "filtered-workspace"):
                for frontend in ("lsp", "native"):
                    with self.subTest(engine=arm, profile=name, frontend=frontend):
                        command = run(engine=arm, name=name, frontend=frontend)
                        self.assertEqual(command[command.index("--initialization-timeout") + 1], "360s")
                        self.assertEqual(command[command.index("--request-timeout") + 1], "360s")
        self.assertIn("195s", run(timeout=195))
        self.assertIn("360s", run(timeout=600))
        self.assertNotIn("--initialization-timeout", run(timeout=90))
        self.assertIn("90s", run(timeout=90))
        for kw in (dict(frontend="indexed"), dict(frontend="hybrid"), dict(maximum=1.5), dict(warm=8),
                   dict(host="linux/amd64"), dict(name="logger-module"), dict(corpus="other"), dict(timeout=12)):
            with self.subTest(**kw):
                command = run(**kw)
                self.assertNotIn("--initialization-timeout", command)
                self.assertNotIn("--request-timeout", command)

    def test_offline_verification_honors_the_scoped_deadline(self):
        for extra, expected in (({}, 30), ({"offline_limit": 360}, 360), ({"offline_limit": 600}, 360)):
            with self.subTest(**extra), patch.object(suite.acceptance_profiles.oracle_test_scope, "go_json",
                                                     return_value=[{"ImportPath": "m"}]) as listing:
                suite.acceptance_profiles.prepare_native_inputs("go", Path("root"), ["."], {}, {}, [], 360, **extra)
                self.assertEqual([x.args[4] for x in listing.call_args_list], [360, expected])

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
