"""Exercise the actual service command for both cgo campaign packages."""

from pathlib import Path
from types import SimpleNamespace
import unittest

import scale_request_path
import shared_index_oracle


class CgoReplayTests(unittest.TestCase):
    def command(self, *, engine=False, corpus="go-ethereum", profile="native-cgo", target="darwin/arm64",
                frontend="hybrid", warm=0, maximum=None, timeout=120, cgo=True):
        args = SimpleNamespace(broker="goplsd", backend="gopls", manifest="manifest.json", engine=engine,
                               frontend=frontend, max_reference_load1=maximum, timeout=timeout, go="go")
        spec = dict(profileID=profile, target=target, cgo=cgo, warmRepeats=warm)
        args.service_request_timeout = shared_index_oracle.replay_service_timeout(args, corpus, spec)
        return scale_request_path.serve_command(args, Path("runtime"))

    def test_cold_build_is_covered_on_both_arms(self):
        for engine in (False, True):
            for profile in ("native-cgo", "native-cgo-ckzg"):
                for frontend in ("hybrid", "lsp", "native"):
                    for target in ("darwin/arm64", "linux/amd64"):
                        with self.subTest(engine=engine, profile=profile, frontend=frontend, target=target):
                            command = self.command(engine=engine, profile=profile, frontend=frontend, target=target)
                            self.assertEqual(command[command.index("--request-timeout") + 1], "120s")
        self.assertIn("45s", self.command(timeout=45))
        self.assertIn("120s", self.command(timeout=600))

    def test_leave_measured_deadlines_and_other_profiles_alone(self):
        for options in (dict(warm=1), dict(maximum=1.5), dict(profile="pure"), dict(target="windows/amd64"),
                        dict(corpus="other"), dict(frontend="indexed"), dict(cgo=False), dict(timeout=12)):
            with self.subTest(**options):
                self.assertNotIn("--request-timeout", self.command(**options))


if __name__ == "__main__":
    unittest.main()
