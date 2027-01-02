"""Interrupt the real measurement scopes with only disposable processes."""

import os
from contextlib import nullcontext
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

import scale_steady_mix as mix


def broker(parent):
    with socket.socket(socket.AF_UNIX) as listener:
        listener.bind("broker.sock")
        # Even if the driver dies before shutdown, leave no test service.
        for _ in range(500):
            if (parent / "abort").exists() or not parent.exists():
                return
            if Path("stop").exists():
                (parent / "stopped").touch()
                return
            time.sleep(.02)


def drive(root, name):
    def shutdown(args, runtime, env, action):
        assert action == "shutdown"
        # The second signal must leave the exit handlers running.
        os.kill(os.getpid(), signal.SIGTERM)
        (runtime / "stop").touch()

    def measured(args, report):
        args.mode = "wall"
        with tempfile.TemporaryDirectory(dir=root, prefix="trial-") as work:
            with mix.request_path.serve(args, Path(work), dict(os.environ), subprocess.DEVNULL):
                report["ledger"] = [{"id": "p1"}]
                os.kill(os.getpid(), getattr(signal, name))
                report["status"] = "PASS"

    signal.signal(signal.SIGINT, signal.SIG_IGN)
    command = [sys.executable, "-B", str(Path(__file__).resolve()), "broker", str(root)]
    with (patch.object(mix, "run_arm", measured),
          patch.object(mix.request_path, "serve_command", return_value=command),
          patch.object(mix.request_path, "control", shutdown),
          patch.object(mix, "descriptor_guard", nullcontext)):
        code = mix.main(["run", "--workload", str(root), "--prepared", str(root), "--arm", mix.ENGINE,
                         "--go", sys.executable, "--freeze", str(root), "--broker", sys.executable,
                         "--timeout", "4", "--output", str(root / "output")])
    assert signal.getsignal(signal.SIGINT) == signal.SIG_IGN
    return code


@unittest.skipUnless(os.name == "posix", "uses Unix signals and a private socket")
class SignalTests(unittest.TestCase):
    def test_interruption_unwinds_the_broker_and_preserves_partial_work(self):
        for name in ("SIGTERM", "SIGHUP", "SIGINT"):
            with self.subTest(signal=name), tempfile.TemporaryDirectory() as directory:
                root = Path(directory).resolve()
                try:
                    result = subprocess.run([sys.executable, "-B", __file__, name, str(root)],
                                            capture_output=True, text=True, timeout=12)
                finally:
                    (root / "abort").touch()
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertTrue((root / "stopped").exists())
                self.assertFalse(list(root.glob("trial-*")))
                report = mix.load(root / "output/report.json")
                self.assertEqual(report["status"], "BLOCKED")
                self.assertIn(name, report["reason"])
                self.assertEqual(report["ledger"], [{"id": "p1"}])


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "broker":
        broker(Path(sys.argv[2]))
    elif len(sys.argv) == 3 and sys.argv[1].startswith("SIG"):
        raise SystemExit(drive(Path(sys.argv[2]), sys.argv[1]))
    else:
        unittest.main()
