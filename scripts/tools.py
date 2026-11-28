#!/usr/bin/env python3
"""Install and run repository-pinned tools without changing the project module."""

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.request
import zipfile

ROOT = Path(__file__).resolve().parent.parent
TOOLS = {
    "golangci-lint": ("GOLANGCI_LINT_VERSION", None),
    "qtlint": ("QTLINT_VERSION", "github.com/go-extras/qtlint/cmd/qtlint"),
    "nolintguard": (
        "NOLINTGUARD_VERSION",
        "github.com/go-extras/nolintguard/cmd/nolintguard",
    ),
    "govulncheck": ("GOVULNCHECK_VERSION", "golang.org/x/vuln/cmd/govulncheck"),
}


def versions():
    """Read a data file, never source it as executable shell code."""
    result = {}
    for line in (ROOT / "tools/versions.env").read_text(encoding="utf-8").splitlines():
        if not line or line.startswith("#"):
            continue
        match = re.fullmatch(r"([A-Z_]+)=(v[0-9]+\.[0-9]+\.[0-9]+)", line)
        if not match or match[1] in result:
            raise ValueError(f"invalid or duplicate tool pin: {line!r}")
        result[match[1]] = match[2]
    if set(result) != {key for key, _ in TOOLS.values()}:
        raise ValueError("tools/versions.env must pin every supported tool exactly once")
    return result


def download(url):
    print(f"Downloading {url}", file=sys.stderr)
    request = urllib.request.Request(url, headers={"User-Agent": "goplsd-dev-tools"})
    with urllib.request.urlopen(request, timeout=60) as response:
        return response.read()


def install_golangci(version, host_os, host_arch, target):
    """Use the upstream binary and verify its published SHA-256 before extraction."""
    release = version.removeprefix("v")
    stem = f"golangci-lint-{release}-{host_os}-{host_arch}"
    extension = "zip" if host_os == "windows" else "tar.gz"
    filename = f"{stem}.{extension}"
    base = f"https://github.com/golangci/golangci-lint/releases/download/{version}"
    checksums = download(f"{base}/golangci-lint-{release}-checksums.txt").decode("utf-8")
    expected = None
    for line in checksums.splitlines():
        parts = line.split()
        if len(parts) == 2 and parts[1].lstrip("*") == filename:
            expected = parts[0]
            break
    if expected is None or not re.fullmatch(r"[0-9a-f]{64}", expected):
        raise ValueError(f"no valid published checksum for {filename}")
    archive = download(f"{base}/{filename}")
    if hashlib.sha256(archive).hexdigest() != expected:
        raise ValueError(f"SHA-256 mismatch for {filename}")

    member_name = f"{stem}/{target.name}"
    if extension == "zip":
        with zipfile.ZipFile(io.BytesIO(archive)) as bundle:
            binary = bundle.read(member_name)
    else:
        with tarfile.open(fileobj=io.BytesIO(archive), mode="r:gz") as bundle:
            member = bundle.getmember(member_name)
            if not member.isfile():
                raise ValueError(f"unexpected archive member type: {member_name}")
            with bundle.extractfile(member) as stream:
                binary = stream.read()
    # Extract only the named binary; archive paths never become output paths.
    target.write_bytes(binary)


def ensure_tool(name, pins):
    key, module = TOOLS[name]
    version = pins[key]
    go = os.environ.get("GO", "go")
    go_environment = json.loads(subprocess.check_output(
        [go, "env", "-json", "GOHOSTOS", "GOHOSTARCH", "GOVERSION"], text=True, cwd=ROOT
    ))
    host_os = go_environment["GOHOSTOS"]
    host_arch = go_environment["GOHOSTARCH"]
    binary_name = name + (".exe" if host_os == "windows" else "")
    destination = ROOT / ".tools" / name / version / f"{host_os}-{host_arch}"
    if module is not None:
        # A new toolchain must not silently reuse tools built with the old one.
        compiler = re.sub(r"[^A-Za-z0-9._-]", "_", go_environment["GOVERSION"])
        destination /= compiler
    binary = destination / binary_name
    if binary.is_file():
        return binary

    destination.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="install-", dir=destination) as temporary:
        staged = Path(temporary) / binary_name
        if module is None:
            install_golangci(version, host_os, host_arch, staged)
        else:
            print(f"Installing {module}@{version}", file=sys.stderr)
            environment = os.environ.copy()
            environment.update(
                GOBIN=str(Path(temporary).resolve()),
                GOWORK="off",
                GOOS=host_os,
                GOARCH=host_arch,
            )
            subprocess.run(
                [go, "install", "-trimpath", f"{module}@{version}"],
                check=True,
                cwd=ROOT,
                env=environment,
            )
        staged.chmod(0o755)
        os.replace(staged, binary)
    return binary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    install = commands.add_parser("install", help="install pinned tools into .tools/")
    install.add_argument("tools", metavar="TOOL", nargs="*")
    run = commands.add_parser("run", help="install if needed, then run one pinned tool")
    run.add_argument("tool", choices=list(TOOLS))
    run.add_argument("args", nargs=argparse.REMAINDER)
    path = commands.add_parser("path", help="install if needed and print its executable path")
    path.add_argument("tool", choices=list(TOOLS))
    commands.add_parser("versions", help="print the pinned tool versions")
    arguments = parser.parse_args()
    pins = versions()
    if arguments.command == "versions":
        for name, (key, _) in TOOLS.items():
            print(f"{name} {pins[key]}")
        return 0
    if arguments.command == "install":
        unknown = set(arguments.tools) - set(TOOLS)
        if unknown:
            parser.error(f"unknown tools: {', '.join(sorted(unknown))}")
        for name in arguments.tools or TOOLS:
            ensure_tool(name, pins)
        return 0
    executable = ensure_tool(arguments.tool, pins)
    if arguments.command == "path":
        print(executable)
        return 0
    # Analyzers invoke `go` themselves. Honor Make's GO override for those child
    # commands as well as for installation, even if another Go is on PATH.
    go = shutil.which(os.environ.get("GO", "go"))
    if go is None:
        raise FileNotFoundError("cannot find the selected Go executable")
    environment = os.environ.copy()
    environment["PATH"] = str(Path(go).resolve().parent) + os.pathsep + environment.get("PATH", "")
    return subprocess.call([str(executable), *arguments.args], cwd=ROOT, env=environment)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, subprocess.SubprocessError, tarfile.TarError, zipfile.BadZipFile) as error:
        print(f"tools: {error}", file=sys.stderr)
        sys.exit(1)
