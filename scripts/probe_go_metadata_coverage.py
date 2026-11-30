#!/usr/bin/env python3
"""Probe which external-file edits can change the indexed Go metadata call."""

import argparse
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import tempfile


FIELDS = ("Name,ImportPath,Dir,DepOnly,Incomplete,GoFiles,CgoFiles,EmbedFiles,EmbedPatterns,"
          "SFiles,SysoFiles,Imports,ImportMap,Module,Error,DepsErrors")
TEST_FILES = {
    "test-original": "package fixture\nfunc helper() int { return 1 }\n",
    "test-body-syntax": "package fixture\nfunc helper() int { return ( }\n",
    "test-import": 'package fixture\nimport "fmt"\nfunc helper() { fmt.Println() }\n',
    "test-foreign-package": "package foreign\nfunc helper() int { return 1 }\n",
    "test-broken-imports": "package fixture\nimport (\n",
}
CONSTRAINED_FILES = {
    "excluded-original": "//go:build goplsd_probe_inactive\n\npackage fixture\nvar Added = 2\n",
    "excluded-body": "//go:build goplsd_probe_inactive\n\npackage fixture\nvar Added = 3\n",
    "excluded-activated": "//go:build linux\n\npackage fixture\nvar Added = 3\n",
}


def observe(go):
    executable = shutil.which(go)
    if executable is None:
        raise ValueError("Go executable is unavailable")
    go = str(Path(executable).absolute())
    env = dict(os.environ, GOTOOLCHAIN="local", GOENV="off", GOWORK="off", GOPROXY="off", GOSUMDB="off",
               CGO_ENABLED="0", GOOS="linux", GOARCH="amd64", GOFLAGS="-mod=readonly")
    command = [go, "list", "-deps", f"-json={FIELDS}", "-tags=", "./..."]
    version = subprocess.check_output([go, "version"], env=env, text=True, timeout=30).strip()
    with tempfile.TemporaryDirectory(prefix="metadata-input-probe-") as place:
        root, dependency = Path(place) / "app", Path(place) / "dependency"
        root.mkdir()
        dependency.mkdir()
        (root / "go.mod").write_text("module example.test/app\n\ngo 1.26.11\n"
                                    "require example.test/fixture v0.0.0\n"
                                    "replace example.test/fixture => ../dependency\n", encoding="utf-8")
        (root / "main.go").write_text('package app\nimport "example.test/fixture"\nvar Base = fixture.Base\n',
                                      encoding="utf-8")
        (dependency / "go.mod").write_text("module example.test/fixture\n\ngo 1.26.11\n", encoding="utf-8")
        (dependency / "fixture.go").write_text("package fixture\nvar Base = 1\n", encoding="utf-8")
        original = subprocess.run(command, cwd=root, env=env, capture_output=True, check=True, timeout=30).stdout
        outcomes = {}
        for name, cases in (("versions_test.go", TEST_FILES), ("versions.go", CONSTRAINED_FILES)):
            path = dependency / name
            for label, source in cases.items():
                path.write_text(source, encoding="utf-8")
                result = subprocess.run(command, cwd=root, env=env, capture_output=True, timeout=30)
                if result.returncode:
                    outcomes[label] = "load-error"
                else:
                    outcomes[label] = "same-metadata" if result.stdout == original else "changed-metadata"
            path.unlink()
    return {"go": version, "outcomes": outcomes}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", action="append", required=True, help="Go executable to test, repeat for multiple SDKs")
    args = parser.parse_args()
    result = {"host": {"system": platform.system(), "machine": platform.machine()},
              "target": {"goos": "linux", "goarch": "amd64", "cgo": False},
              "observations": [observe(path) for path in args.go]}
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
