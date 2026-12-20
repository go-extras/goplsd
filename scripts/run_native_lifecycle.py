#!/usr/bin/env python3
"""Run the packaged user-service tests and wait for the complete Go transcript."""

import argparse
import os
from pathlib import Path
import shutil
import subprocess
import sys

import release


def capture(command, log):
    # A directly redirected file can still be growing when the process
    # returns. Own the read end and wait for EOF as well as the exit status.
    env = dict(os.environ, GOPLSD_TEST_PREVIOUS_REQUIRED="1")
    with log.open("xb") as output:
        with subprocess.Popen(command, env=env, stdout=subprocess.PIPE) as test:
            with test.stdout:
                shutil.copyfileobj(test.stdout, output)
    if test.returncode:
        return test.returncode
    _, failures = release.test_outcomes([log], require_userdaemon=True)
    return 1 if failures else 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("log", type=Path)
    parser.add_argument("--prior-status", type=int, required=True)
    parser.add_argument("-race", action="store_true")
    args = parser.parse_args()
    command = [os.environ.get("GO") or "go", "test"]
    if args.race:
        command.append("-race")
    command.extend(["-json", "-count=1", "-timeout=25m", "./internal/userdaemon"])
    try:
        status = capture(command, args.log)
    except (OSError, ValueError) as error:
        print(f"Native lifecycle qualification failed: {error}", file=sys.stderr)
        status = 1
    if status and args.log.is_file():
        reporter = Path(__file__).with_name("report-native-test-failure.py")
        subprocess.run([sys.executable, reporter, args.log], check=False)
    return args.prior_status or status


if __name__ == "__main__":
    sys.exit(main())
