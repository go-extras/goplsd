#!/usr/bin/env python3
"""Run repository checks with pinned parsers in a local package cache."""

import argparse
import errno
import hashlib
import os
from pathlib import Path
import platform
import subprocess
import sys
import tempfile


ROOT = Path(__file__).resolve().parent.parent
REQUIREMENTS = ROOT / "tools/requirements.txt"


def policy_packages():
    fingerprint = hashlib.sha256(REQUIREMENTS.read_bytes()).hexdigest()[:16]
    runtime = f"{sys.implementation.cache_tag}-{sys.platform}-{platform.machine()}"
    directory = ROOT / ".tools" / "policy-packages" / runtime / fingerprint
    if not (directory / ".ready").is_file():
        directory.parent.mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory(prefix="install-", dir=directory.parent) as temporary:
            staged = Path(temporary) / "packages"
            subprocess.run(
                [sys.executable, "-m", "pip", "install", "--disable-pip-version-check",
                 "--no-input", "--ignore-installed", "--target", str(staged), "-r", str(REQUIREMENTS)],
                check=True,
                cwd=ROOT,
            )
            (staged / ".ready").touch()
            try:
                staged.rename(directory)
            except OSError as error:
                # Another installer may publish the same complete immutable cache.
                if error.errno not in (errno.EEXIST, errno.ENOTEMPTY) or not (directory / ".ready").is_file():
                    raise
    return directory


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["install", "check", "test"])
    command = parser.parse_args().command
    packages = policy_packages()
    if command == "install":
        return 0
    arguments = (
        [str(ROOT / "scripts/check_repo.py")]
        if command == "check"
        else ["-m", "unittest", "discover", "-s", "scripts", "-p", "test_*.py"]
    )
    environment = os.environ.copy()
    environment["PYTHONPATH"] = str(packages)
    # The check sees stdlib and these pinned packages, not user/system site packages.
    return subprocess.call([sys.executable, "-S", *arguments], cwd=ROOT, env=environment)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, subprocess.SubprocessError) as error:
        print(f"policy setup: {error}; retry 'python3 scripts/policy.py install' after fixing setup", file=sys.stderr)
        sys.exit(1)
