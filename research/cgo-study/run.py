#!/usr/bin/env python3
"""Reproduce the cgo navigation and compiler-cache study on macOS ARM64."""

import argparse
from contextlib import contextmanager
import json
import os
from pathlib import Path
import platform
import re
import resource
import signal
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import unquote, urlsplit

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts"))
from darwin_process_tree import DarwinProcessTree
from scale import Peer, RPCError, process
from scale_agent_worktrees_darwin import descriptor_headroom


FIXTURE = {
    "go.mod": "module example.test/codecfixture\n\ngo 1.26.11\n",
    "include/contract.h": "enum { fixture_external = 4 };\n",
    "codec/local.h": "enum { fixture_local = 2 };\nint fixture_value(void);\n",
    "codec/value.c": '#include "local.h"\nint fixture_value(void) { return fixture_local; }\n',
    "foundation/value.go": "package foundation\nconst Unit = 1\n",
    "codec/codec.go": """package codec

/*
#cgo CFLAGS: -I${SRCDIR}/../include
#include "contract.h"
#include "local.h"
#ifndef FIXTURE_FLAG
#define FIXTURE_FLAG 0
#endif
#ifndef FIXTURE_COMPILER
#define FIXTURE_COMPILER 0
#endif
*/
import "C"

import "example.test/codecfixture/foundation"

const External = int(C.fixture_external)
const Local = int(C.fixture_local)
const Flag = int(C.FIXTURE_FLAG)
const Compiler = int(C.FIXTURE_COMPILER)

func Bridge() int {
	return int(C.fixture_value()) + foundation.Unit
}

var _ = Bridge()
""",
    "main.go": """package fixture

import (
	"example.test/codecfixture/codec"
	"example.test/codecfixture/foundation"
)

var Shape = [codec.External + codec.Local + codec.Flag + codec.Compiler + foundation.Unit]byte{}
var Use = codec.Bridge()
""",
}


def write_fixture(root):
    for relative, content in FIXTURE.items():
        path = root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content)


def probes():
    cases = (
        ("dependency-constant", "main.go", "codec.External", "External"),
        ("go-function-in-cgo-file", "main.go", "codec.Bridge", "Bridge"),
        ("ordinary-file-after-cgo-expression", "codec/codec.go", "+ foundation.Unit", "Unit"),
        ("go-to-c", "codec/codec.go", "int(C.fixture_external)", "fixture_external"),
    )
    result = []
    for name, file, anchor, token in cases:
        content = FIXTURE[file]
        offset = content.index(anchor) + anchor.index(token)
        result.append({"name": name, "file": file, "line": content.count("\n", 0, offset),
                       "column": offset - content.rfind("\n", 0, offset) - 1})
    return result


def contents(root):
    return {str(path.relative_to(root)): path.read_bytes()
            for path in root.rglob("*") if path.is_file() and ".git" not in path.relative_to(root).parts}


class Observation:
    def __init__(self):
        self.reader = DarwinProcessTree()
        self.stop = threading.Event()
        self.peak = 0
        self.descriptors = 0
        self.processes = 0
        self.samples = 0
        self.limited = False

    def add(self, pid, role):
        def watch():
            while not self.stop.is_set():
                sample = self.reader.sample({pid: role}, memory=True)
                if sample:
                    self.samples += 1
                    self.peak = max(self.peak, sample["physicalFootprintBytes"])
                    self.descriptors = max(self.descriptors, sample["descriptors"] or 0)
                    self.processes = max(self.processes, sample["processCount"])
                    if self.peak >= 3 * 2**30 or self.descriptors >= 500:
                        self.limited = True
                        try:
                            os.killpg(pid, signal.SIGTERM)
                        except ProcessLookupError:
                            pass
                        return
                self.stop.wait(.05)

        self.watcher = threading.Thread(target=watch)
        self.watcher.start()

    def exited(self, _pid, _role):
        self.stop.set()
        self.watcher.join()


@contextmanager
def measure(argv, env, root, role, log, timings):
    initial = contents(root)
    sample = Observation()
    if descriptor_headroom() < 30_000:
        raise RuntimeError("insufficient system descriptor headroom")
    before = resource.getrusage(resource.RUSAGE_CHILDREN)
    started = time.monotonic()
    with process(argv, env, root, role, sample, stderr_path=log) as proc:
        yield proc
    after = resource.getrusage(resource.RUSAGE_CHILDREN)
    if sample.limited or sample.samples == 0:
        raise RuntimeError(f"{role} had no valid bounded process samples")
    if contents(root) != initial:
        raise RuntimeError(f"{role} modified the fixture checkout")
    timings.update({
        "wallMs": (time.monotonic() - started) * 1000,
        "cpuSeconds": after.ru_utime + after.ru_stime - before.ru_utime - before.ru_stime,
        "peakPhysicalFootprintBytes": sample.peak,
        "peakOpenDescriptors": sample.descriptors,
        "peakProcesses": sample.processes,
        "samples": sample.samples,
    })


def canonical_locations(root, locations):
    answer = []
    for item in locations or []:
        path = Path(unquote(urlsplit(item["uri"]).path)).resolve()
        if not path.is_relative_to(root):
            raise RuntimeError("native Go navigation pointed outside the fixture")
        start, end = item["range"]["start"], item["range"]["end"]
        if start["line"] != end["line"]:
            raise RuntimeError("native Go navigation returned a multiline range")
        answer.append({"file": path.relative_to(root).as_posix(), "line": start["line"],
                       "start": start["character"], "end": end["character"]})
    return sorted(answer, key=lambda span: (span["file"], span["line"], span["start"], span["end"]))


def native(args, root, env, log, timings):
    result = {}
    with measure([args.backend, "serve"], env, root, "native", log, timings) as proc:
        peer = Peer(proc.stdout.fileno(), proc.stdin.fileno(), 60)
        _, timings["workspaceReadyMs"] = peer.initialize(root)
        try:
            declaration = FIXTURE["main.go"]
            declaration_line = declaration.count("\n", 0, declaration.index("var Shape"))
            hover = peer.call("textDocument/hover", {"textDocument": {"uri": (root / "main.go").as_uri()},
                                                     "position": {"line": declaration_line, "character": 4}})
            object_type = re.search(r"\bvar Shape \[(\d+)\]byte", hover["contents"]["value"])
            if not object_type:
                raise RuntimeError("native hover did not expose the fixture array type")
            timings["shapeLength"] = int(object_type[1])
            for probe in probes():
                file = root / probe["file"]
                params = {"textDocument": {"uri": file.as_uri()},
                          "position": {"line": probe["line"], "character": probe["column"]}}
                if probe["name"] == "go-to-c":
                    reply = {}
                    for method, fields in (("definition", params), (
                            "references", {**params, "context": {"includeDeclaration": True}})):
                        try:
                            returned = peer.call(f"textDocument/{method}", fields) or []
                            reply[method + "Count"] = len(returned)
                            reply[method + "InCheckout"] = sum(
                                Path(unquote(urlsplit(item["uri"]).path)).resolve().is_relative_to(root)
                                for item in returned
                            )
                        except RPCError as error:
                            reply[method + "Error"] = error.code
                    result[probe["name"]] = reply
                    continue
                definition = peer.call("textDocument/definition", params)
                references = peer.call("textDocument/references", {**params, "context": {"includeDeclaration": True}})
                matches = canonical_locations(root, definition)
                if len(matches) != 1:
                    raise RuntimeError(f"native ambiguity at {probe['name']}")
                result[probe["name"]] = {"definition": matches[0],
                                         "references": canonical_locations(root, references)}
            reader = DarwinProcessTree()
            for _ in range(5):
                last = reader.sample({proc.pid: "native"}, memory=True)
                if last:
                    timings["readyPhysicalFootprintBytes"] = last["physicalFootprintBytes"]
                    break
                time.sleep(.02)
        finally:
            peer.close()
    return result


def indexed(args, root, env, log, timings):
    with measure([args.probe, root], env, root, "prototype", log, timings) as proc:
        stdout, _ = proc.communicate(json.dumps(probes()).encode(), timeout=120)
        if proc.returncode:
            return {"refused": True}
    return json.loads(stdout)


def compiler_wrapper(path, value):
    path.write_text(f'#!/bin/sh\nexec /usr/bin/clang -DFIXTURE_COMPILER={value} "$@"\n')
    path.chmod(0o700)


def worktrees(scratch, env):
    repo = scratch / "repository"
    write_fixture(repo)
    git_env = {**env, "GIT_CONFIG_NOSYSTEM": "1"}

    def git(*args):
        subprocess.run(["/usr/bin/git", "-c", "core.hooksPath=/dev/null", *args],
                       cwd=repo, env=git_env, check=True, capture_output=True, timeout=20)

    git("init", "--quiet")
    git("add", ".")
    git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
        "commit", "--quiet", "--no-gpg-sign", "-m", "Create cgo fixture")
    left, right = scratch / "left", scratch / "right"
    git("worktree", "add", "--quiet", "--detach", str(left))
    git("worktree", "add", "--quiet", "--detach", str(right))
    (right / "include/contract.h").write_text("enum { fixture_external = 14 };\n")
    return left, right


def trial(args, scratch, cache):
    root = scratch / "fixture"
    write_fixture(root)
    home, temporary = scratch / "home", scratch / "tmp"
    home.mkdir()
    temporary.mkdir()
    env = {
        "HOME": str(home), "TMPDIR": str(temporary), "PATH": f"{args.go.parent}:/usr/bin:/bin:/usr/sbin:/sbin",
        "GOENV": "off", "GOTOOLCHAIN": "local", "GOWORK": "off", "GOPROXY": "off", "GOSUMDB": "off",
        "GOPACKAGESDRIVER": "off", "GOFLAGS": "-mod=readonly", "GOMAXPROCS": "2",
        "CGO_ENABLED": "1", "CC": "/usr/bin/clang", "GOCACHE": str(cache / "shared"),
        "GOMODCACHE": str(cache / "modules"),
    }
    results = {}

    def load(name, expected, *, directory=root, variables=env, oracle=False, native_cache=None, match=True):
        print(f"cgo study: {name}", flush=True)
        timings = {}
        answer = indexed(args, directory, variables, scratch / f"{name}.log", timings)
        observed = answer.get("shapes")
        if match is not None and (observed == [expected]) != match:
            raise RuntimeError(f"{name} expected {expected}, observed {observed}")
        record = {"expectedShapeLength": expected, "observedShapeLengths": observed, "prototype": timings}
        if oracle:
            native_timings = {}
            native_env = {**variables, "GOCACHE": str(native_cache)} if native_cache else variables
            direct = native(args, directory, native_env, scratch / f"{name}-native.log", native_timings)
            if native_timings["shapeLength"] != expected:
                raise RuntimeError(f"native workspace type disagreed with the expected array at {name}")
            for probe, item in answer["answers"].items():
                if probe == "go-to-c":
                    if item != {"refused": True}:
                        raise RuntimeError("prototype exposed generated C navigation")
                elif item != direct[probe]:
                    raise RuntimeError(f"definition or reference disagreement for {probe} in {name}")
            record.update({"native": native_timings, "verifiedGoNavigationPairs": len(direct) - 1,
                           "goNavigation": {key: value for key, value in direct.items() if key != "go-to-c"},
                           "nativeGoToC": direct["go-to-c"], "prototypeGoToC": "refused"})
        results[name] = record

    load("cold", 7, oracle=True, native_cache=cache / "native-cold")
    load("warm", 7)
    (root / "include/contract.h").write_text("enum { fixture_external = 9 };\n")
    load("external-header-shared-cache", 12, match=False)
    if results["external-header-shared-cache"]["observedShapeLengths"] != [7]:
        raise RuntimeError("stale external-header control did not retain the old array type")
    native_warm = {}
    native(args, root, {**env, "GOCACHE": str(cache / "native-cold")}, scratch / "external-header-native-warm.log", native_warm)
    if native_warm["shapeLength"] not in (7, 12):
        raise RuntimeError("native warm-cache control returned an unexpected array type")
    results["external-header-shared-cache"]["nativeWarmCache"] = native_warm
    load("external-header-new-cache", 12, variables={**env, "GOCACHE": str(cache / "fresh")}, oracle=True)
    load("external-header-load-force-flag", 12, variables={**env, "GOFLAGS": "-mod=readonly -a"}, match=None)
    if results["external-header-load-force-flag"]["observedShapeLengths"] not in ([7], [12]):
        raise RuntimeError("forced source load returned an unexpected array type")
    rebuild = {}
    with measure([args.go, "build", "-a", "./..."], env, root, "rebuild", scratch / "rebuild.log", rebuild) as proc:
        proc.communicate(timeout=120)
        if proc.returncode:
            raise RuntimeError("explicit Go rebuild failed")
    load("external-header-after-explicit-rebuild", 12, match=None)
    if results["external-header-after-explicit-rebuild"]["observedShapeLengths"] not in ([7], [12]):
        raise RuntimeError("explicit rebuild left an unexpected array type")
    results["external-header-after-explicit-rebuild"]["rebuild"] = rebuild
    (root / "codec/local.h").write_text("enum { fixture_local = 7 };\nint fixture_value(void);\n")
    load("package-header-edit", 17)
    (root / "foundation/value.go").write_text("package foundation\nconst Unit = 3\n")
    load("go-dependency-edit", 19, oracle=True)
    load("cgo-flags", 24, variables={**env, "CGO_CFLAGS": "-O2 -g -DFIXTURE_FLAG=5"})
    wrapper = scratch / "cc"
    compiler_wrapper(wrapper, 3)
    load("compiler-a", 22, variables={**env, "CC": str(wrapper)})
    compiler_wrapper(wrapper, 5)
    load("compiler-b-shared-cache", 24, variables={**env, "CC": str(wrapper)}, match=None)
    if results["compiler-b-shared-cache"]["observedShapeLengths"] not in ([22], [24]):
        raise RuntimeError("replacement compiler produced an unexpected type")
    load("compiler-b-new-cache", 24, variables={**env, "CC": str(wrapper), "GOCACHE": str(cache / "other-compiler")})
    (root / "include/contract.h").unlink()
    load("missing-header-shared-cache", 19, match=None)
    missing = {}
    outcome = indexed(args, root, {**env, "GOCACHE": str(cache / "missing")}, scratch / "missing.log", missing)
    if outcome != {"refused": True} or "contract.h" not in (scratch / "missing.log").read_text():
        raise RuntimeError("missing header lacked a compiler diagnostic")
    results["missing-header-new-cache"] = {"refused": True, "diagnostic": "missing contract.h", "prototype": missing}
    left, right = worktrees(scratch, env)
    load("left-worktree", 7, directory=left, oracle=True)
    load("right-worktree", 17, directory=right, oracle=True)
    load("left-after-right", 7, directory=left)
    timings = {}
    with measure([args.go, "list", "-compiled", "-export", "-json=ImportPath,CgoFiles,CompiledGoFiles",
                  "net", "runtime/cgo"], env, left, "standard-library", scratch / "standard-library.log", timings) as proc:
        stdout, _ = proc.communicate(timeout=120)
        if proc.returncode:
            raise RuntimeError("could not load the native standard-library cgo examples")
    packages = {}
    decoder = json.JSONDecoder()
    stream = stdout.decode().strip()
    while stream:
        pkg, stop = decoder.raw_decode(stream)
        packages[pkg["ImportPath"]] = {"cgoFiles": len(pkg.get("CgoFiles", [])),
                                       "compiledGoFiles": len(pkg.get("CompiledGoFiles", []))}
        stream = stream[stop:].lstrip()
    results["standard-library"] = {"packages": packages, "metadataAndExport": timings}
    return results


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", required=True, type=Path)
    parser.add_argument("--probe", required=True, type=Path)
    parser.add_argument("--backend", required=True, type=Path)
    parser.add_argument("--cache-parent", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()
    if (platform.system(), platform.machine()) != ("Darwin", "arm64"):
        parser.error("this experiment is scoped to macOS ARM64")
    for field in ("go", "probe", "backend", "cache_parent"):
        setattr(args, field, getattr(args, field).resolve(strict=True))
    if args.output.exists() or descriptor_headroom() < 30_000:
        parser.error("the experiment requires a new output and descriptor headroom")
    resource.setrlimit(resource.RLIMIT_NOFILE, (224, 224))
    with tempfile.TemporaryDirectory(prefix="cgo-study-") as scratch, tempfile.TemporaryDirectory(
            prefix="cgo-study-", dir=args.cache_parent) as cache:
        results = trial(args, Path(scratch).resolve(), Path(cache))
    data = {"platform": "darwin/arm64", "go": subprocess.check_output([args.go, "version"], text=True).strip(),
            "compiler": subprocess.check_output(["/usr/bin/clang", "--version"], text=True).splitlines()[0],
            "sdkVersion": subprocess.check_output(["/usr/bin/xcrun", "--sdk", "macosx", "--show-sdk-version"], text=True).strip(),
            "nativeGopls": subprocess.check_output([args.backend, "version"], text=True).strip(),
            "trials": results}
    args.output.write_text(json.dumps(data, indent=2, sort_keys=True) + "\n")


if __name__ == "__main__":
    main()
