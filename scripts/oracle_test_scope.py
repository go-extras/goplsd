"""Check that an owned test-free gopls mirror preserves production inputs."""

import hashlib
import json
from pathlib import Path
import re
import subprocess

import scale


SOURCE_FIELDS = (
    "GoFiles", "CgoFiles", "CFiles", "CXXFiles", "MFiles", "HFiles", "FFiles", "SFiles",
    "SwigFiles", "SwigCXXFiles", "SysoFiles", "EmbedFiles",
)
PACKAGE_FIELDS = (
    "ImportPath", "Name", "Dir", "Module", "DepOnly", "Imports", "ImportMap", "EmbedPatterns",
)
TEST_FIELDS = ("TestGoFiles", "XTestGoFiles")
OFFLINE = {"GOPROXY": "off", "GOSUMDB": "off", "GOTOOLCHAIN": "local"}


class TestScopeBlocked(ValueError):
    """The native test-free oracle cannot represent the selected product scope."""


def go_json(go, arguments, root, env, timeout, purpose):
    try:
        output = scale.run(go, *arguments, cwd=root, env=env, timeout=timeout)
    except subprocess.CalledProcessError as error:
        raise TestScopeBlocked(f"cannot list the {purpose}: go list exited with status {error.returncode}") from error
    except subprocess.TimeoutExpired as error:
        raise TestScopeBlocked(f"cannot list the {purpose}: go list exceeded its deadline") from error
    decoder = json.JSONDecoder()
    whitespace = re.compile(r"\s*")
    offset = whitespace.match(output).end()
    while offset < len(output):
        item, end = decoder.raw_decode(output, offset)
        offset = whitespace.match(output, end).end()
        yield item


def graph(go, root, env, patterns, tags, timeout, tests=False):
    flags = "-json=" + ",".join(PACKAGE_FIELDS + SOURCE_FIELDS + TEST_FIELDS)
    arguments = ["list", "-deps", *(["-test"] if tests else []), "-pgo=off", flags, "-tags=" + ",".join(tags), *patterns]
    packages = {}
    for package in go_json(go, arguments, root, env, timeout, "production graph"):
        if package["ImportPath"] in packages:
            raise TestScopeBlocked("duplicate package identity in the production graph")
        packages[package["ImportPath"]] = package
    if not packages:
        raise TestScopeBlocked("empty production graph")
    return packages


class Scope:
    def __init__(self, roots, fixed_roots):
        self.owned = {name: Path(root).resolve(strict=True) for name, root in roots.items()}
        self.fixed = {name: Path(root).resolve(strict=True) for name, root in fixed_roots.items()}
        if self.owned.keys() & self.fixed.keys():
            raise TestScopeBlocked("a root identity is both owned and fixed")
        self.roots = sorted((self.owned | self.fixed).items(), key=lambda item: -len(item[1].parts))
        if len({root for _, root in self.roots}) != len(self.roots):
            raise TestScopeBlocked("two root identities name the same directory")
        self.digests = {}

    def identify(self, path):
        path = Path(path).resolve(strict=True)
        for name, root in self.roots:
            if path.is_relative_to(root):
                return name, path.relative_to(root).as_posix()
        raise TestScopeBlocked("production input outside the declared root mappings")

    def digest(self, path):
        path = Path(path)
        if path not in self.digests:
            self.digests[path] = scale.digest(path)
        return self.digests[path]

    def module(self, module):
        if not module:
            return None
        result = {key: module[key] for key in ("Path", "Version", "Main", "Indirect", "GoVersion", "Sum", "GoModSum")
                  if key in module}
        if module.get("Dir"):
            result["Dir"] = self.identify(module["Dir"])
        if module.get("GoMod"):
            result["GoMod"] = self.identify(module["GoMod"]), self.digest(module["GoMod"])
        result["Replace"] = self.module(module.get("Replace"))
        return result

    def package(self, package):
        directory = Path(package["Dir"])
        # Include the bytes even for files that are not Go source. In
        # particular, a selected embed pattern can match a _test.go file.
        files = {field: [(name, self.identify(directory / name), self.digest(directory / name))
                         for name in sorted(package.get(field, ()))] for field in SOURCE_FIELDS}
        return {"directory": self.identify(directory), "module": self.module(package.get("Module")), "files": files,
                "name": package["Name"], "depOnly": package.get("DepOnly", False),
                "imports": sorted(package.get("Imports", ())), "importMap": package.get("ImportMap", {}),
                "embedPatterns": sorted(package.get("EmbedPatterns", ()))}

    def configuration(self, env):
        configurations = {}
        for name, root in self.owned.items():
            for relative in ("go.mod", "go.sum", "go.work", "go.work.sum", "vendor/modules.txt"):
                path = root / relative
                if path.is_file():
                    configurations[(name, relative)] = self.identify(path), self.digest(path)
        workspace = env.get("GOWORK", "off")
        if workspace != "off":
            if not Path(workspace).is_absolute():
                raise TestScopeBlocked("the oracle requires an explicit workspace path or GOWORK=off")
            path = Path(workspace)
            configurations[("active workspace", "go.work")] = self.identify(path), self.digest(path)
            if path.with_name(path.name + ".sum").is_file():
                sums = path.with_name(path.name + ".sum")
                configurations[("active workspace", "go.work.sum")] = self.identify(sums), self.digest(sums)
        return configurations

    def modules(self, go, env, timeout):
        arguments = ["list", "-m", "-json"]
        # Vendor mode only lists the main modules here. The exact vendored
        # dependency graph is recorded by vendor/modules.txt and package data.
        if "-mod=vendor" not in env.get("GOFLAGS", "").split():
            arguments.append("all")
        modules = go_json(go, arguments, self.owned["checkout"], env, timeout, "module graph")
        return {module["Path"]: self.module(module) for module in modules}

    def tests(self, packages):
        files = set()
        for package in packages.values():
            name, directory = self.identify(package["Dir"])
            if name in self.owned:
                files.update((name, (Path(directory) / file).as_posix())
                             for field in TEST_FIELDS for file in package.get(field, ()))
        return files

    def selected_sources(self, packages, tests):
        fields = ("GoFiles", "CgoFiles", *TEST_FIELDS) if tests else ("GoFiles", "CgoFiles")
        selected = set()
        for package in packages.values():
            if not any(package.get(key) for key in fields):
                continue
            directory = Path(package["Dir"])
            for name in (name for field in fields for name in package.get(field, ())):
                # The test main produced by Go is not indexed source.
                if Path(name).is_absolute():
                    continue
                selected.add(self.identify(directory / name))
        return selected


def verify(go, original, mirror, fixed_roots, tags=(), timeout=120):
    """Check two explicit profile scopes and return their verified removal manifest.

    A scope is `(root_mappings, execution_environment, package_patterns)`.
    It must contain a `checkout` root. Local replacements use named mappings
    and toolchain/cache locations use the same physical roots on both sides.
    Neither listing includes test variants. The historical projected oracle
    does not use this function.
    """
    original_roots, original_env, original_patterns = original
    mirror_roots, mirror_env, mirror_patterns = mirror
    if original_roots.keys() != mirror_roots.keys() or "checkout" not in original_roots:
        raise TestScopeBlocked("the original and mirror must declare the same root identities")
    for env in (original_env, mirror_env):
        if any(env.get(key) != value for key, value in OFFLINE.items()):
            raise TestScopeBlocked("the production comparison must run offline with the selected SDK")
        if "GOWORK" not in env:
            raise TestScopeBlocked("the oracle requires an explicit workspace path or GOWORK=off")
    for setting in ("GOOS", "GOARCH", "CGO_ENABLED", "GOFLAGS", "GOROOT", "GOMODCACHE"):
        if original_env.get(setting) != mirror_env.get(setting):
            raise TestScopeBlocked(f"oracle build setting differs: {setting}")
    left = Scope(original_roots, fixed_roots)
    right = Scope(mirror_roots, fixed_roots)
    if any(first.is_relative_to(second) or second.is_relative_to(first)
           for first in left.owned.values() for second in right.owned.values()):
        raise TestScopeBlocked("the original and mirror must use separate owned roots")
    before = graph(go, left.owned["checkout"], original_env, original_patterns, tags, timeout)
    after = graph(go, right.owned["checkout"], mirror_env, mirror_patterns, tags, timeout)
    if before.keys() != after.keys():
        raise TestScopeBlocked("the mirror changes package selection")
    configuration = left.configuration(original_env)
    modules = left.modules(go, original_env, timeout)
    if configuration != right.configuration(mirror_env) or modules != right.modules(go, mirror_env, timeout):
        raise TestScopeBlocked("the mirror changes the module graph or configuration")
    removed = left.tests(before)
    if right.tests(after) or any((right.owned[root] / file).exists() or (right.owned[root] / file).is_symlink()
                                for root, file in removed):
        raise TestScopeBlocked("the mirror still includes selected tests")
    proof = hashlib.sha256()
    proof.update(json.dumps([sorted(configuration.items()), modules], sort_keys=True).encode("utf-8"))
    proof.update(b"\n")
    for name in sorted(before):
        original_package = left.package(before[name])
        if original_package != right.package(after[name]):
            raise TestScopeBlocked(f"the mirror changes selected production inputs for {name}")
        proof.update(json.dumps([name, original_package], sort_keys=True).encode("utf-8"))
        proof.update(b"\n")
    return {"packages": len(before), "productionGraphSHA256": proof.hexdigest(),
            "removedTests": [{"root": root, "file": file} for root, file in sorted(removed)]}
