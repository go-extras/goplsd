#!/usr/bin/env python3
"""Check that go.mod uses the goplsd fork of gopls and x/tools.

The gopls core lives in the fork github.com/go-extras/golang-tools, branch
goplsd/v0.24.0. goplsd replaces golang.org/x/tools/gopls with an exact
gopls/v0.24.0-goplsd.N tag of that fork, and golang.org/x/tools with the
fork's root module at the v0.51.1-goplsd.N tag of the same commit. The
fork changes x/tools too (internal/gocommand), and newer x/tools releases
dropped internal packages that this gopls core imports. The root module's
go.mod must equal that of the x/tools version the gopls module requires,
so the fork only adds changes to that version. The check needs the fork
modules in the module cache or a module proxy.
"""

import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

ROOT = Path(__file__).resolve().parent.parent
UPSTREAM = "golang.org/x/tools/gopls"
FORK = "github.com/go-extras/golang-tools/gopls"
FORK_ROOT = "github.com/go-extras/golang-tools"
FORK_URL = "https://github.com/go-extras/golang-tools"
TOOLS = "golang.org/x/tools"
FORK_TAG = re.compile(r"^v0\.24\.0-goplsd\.[0-9]+$")
TOOLS_TAG = re.compile(r"^v0\.51\.1-goplsd\.[0-9]+$")


def go(*args):
    command = shutil.which(os.environ.get("GO", "go")) or os.environ.get("GO", "go")
    environment = dict(os.environ, GOWORK="off", GOFLAGS="-mod=mod")
    return subprocess.check_output([command, *args], cwd=ROOT, env=environment)


def check(module, download):
    """Return the problems of the go.mod JSON in module.

    download maps a module@version to `go mod download -json` output and is
    a parameter so tests can supply it.
    """
    errors = []
    replaces = {replace["Old"]["Path"]: replace["New"] for replace in module.get("Replace") or []}
    unexpected = sorted(set(replaces) - {UPSTREAM, TOOLS})
    if unexpected:
        errors.append("go.mod has replacements other than gopls and x/tools: " + ", ".join(unexpected))
    if not any(require["Path"] == UPSTREAM for require in module.get("Require") or []):
        errors.append(f"go.mod does not require {UPSTREAM}")
    fork = replaces.get(UPSTREAM, {})
    if fork.get("Path") != FORK or not FORK_TAG.match(fork.get("Version", "")):
        errors.append(f"go.mod must replace {UPSTREAM} with a v0.24.0-goplsd.N tag of {FORK}, not {fork}")
        return errors
    tools = replaces.get(TOOLS, {})
    if tools.get("Path") != FORK_ROOT or not TOOLS_TAG.match(tools.get("Version", "")):
        errors.append(f"go.mod must replace {TOOLS} with a v0.51.1-goplsd.N tag of {FORK_ROOT}, not {tools}")
        return errors

    info = download(f"{FORK}@{fork['Version']}")
    origin = info.get("Origin") or {}
    if origin.get("URL") != FORK_URL or origin.get("Subdir") != "gopls" or origin.get("Ref") != "refs/tags/gopls/" + fork["Version"]:
        errors.append(f"{FORK}@{fork['Version']} does not come from the gopls/{fork['Version']} tag of {FORK_URL}: {origin}")
    declared = Path(info["GoMod"]).read_text(encoding="utf-8")
    if not re.search(r"^module " + re.escape(UPSTREAM) + r"$", declared, re.MULTILINE):
        errors.append(f"the fork's go.mod does not declare module {UPSTREAM}")
    required = re.search(r"^\s*(?:require\s+)?" + re.escape(TOOLS) + r" (\S+)", declared, re.MULTILINE)
    if not required:
        errors.append(f"the fork does not require {TOOLS}")
        return errors

    root = download(f"{FORK_ROOT}@{tools['Version']}")
    root_origin = root.get("Origin") or {}
    if root_origin.get("URL") != FORK_URL or root_origin.get("Subdir") or root_origin.get("Ref") != "refs/tags/" + tools["Version"]:
        errors.append(f"{FORK_ROOT}@{tools['Version']} does not come from the {tools['Version']} tag of {FORK_URL}: {root_origin}")
    if root_origin.get("Hash") != origin.get("Hash"):
        errors.append(f"{FORK_ROOT}@{tools['Version']} and {FORK}@{fork['Version']} are tags of different commits")
    if not re.search(r"^module " + re.escape(TOOLS) + r"$", Path(root["GoMod"]).read_text(encoding="utf-8"), re.MULTILINE):
        errors.append(f"the fork's root go.mod does not declare module {TOOLS}")
    base = download(f"{TOOLS}@{required.group(1)}")
    if root.get("GoModSum") != base.get("GoModSum"):
        errors.append(f"the fork's root go.mod differs from that of {TOOLS} {required.group(1)}, which the gopls module requires")
    return errors


def main():
    module = json.loads(go("mod", "edit", "-json"))
    errors = check(module, lambda target: json.loads(go("mod", "download", "-json", target)))
    if errors:
        for error in errors:
            print(error, file=sys.stderr)
        return 1
    replaces = {replace["Old"]["Path"]: replace["New"]["Version"] for replace in module["Replace"]}
    print(f"go.mod uses {FORK}@{replaces[UPSTREAM]} with {FORK_ROOT}@{replaces[TOOLS]}.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
