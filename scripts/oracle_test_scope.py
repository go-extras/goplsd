"""Check that an owned test-free gopls mirror preserves production inputs."""

import hashlib
import json
from pathlib import Path
import re
import shutil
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
TEST_EMBED_FIELDS = ("TestEmbedFiles", "XTestEmbedFiles")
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
    flags = "-json=" + ",".join(PACKAGE_FIELDS + SOURCE_FIELDS + TEST_FIELDS + TEST_EMBED_FIELDS)
    arguments = ["list", "-deps", *(["-test"] if tests else []), "-pgo=off", flags, "-tags=" + ",".join(tags), *patterns]
    packages = {}
    for package in go_json(go, arguments, root, env, timeout, "production graph"):
        if package["ImportPath"] in packages:
            raise TestScopeBlocked("duplicate package identity in the production graph")
        packages[package["ImportPath"]] = package
    if not packages:
        raise TestScopeBlocked("empty production graph")
    return packages


def test_only_packages(packages):
    """Name the packages that a tree without its tests no longer holds."""
    return {name for name, row in packages.items() if not any(row.get(field) for field in SOURCE_FIELDS)
            and any(row.get(field) for field in TEST_FIELDS)}


def embedded_inputs(scope, packages, expected):
    """Record exact literal production patterns and their selected bytes."""
    result = {}
    for package, names in expected.items():
        row = packages.get(package)
        names = sorted(names)
        if (row is None or sorted(row.get("EmbedPatterns", ())) != names
                or sorted(row.get("EmbedFiles", ())) != names):
            raise TestScopeBlocked(f"selected embedded inputs differ from the frozen package: {package}")
        directory = Path(row["Dir"])
        files = {}
        for name in names:
            source = directory / name
            physical = source.resolve(strict=True)
            identity, relative = scope.root_relative(physical)
            if identity != "checkout" or physical != source or not physical.is_file():
                raise TestScopeBlocked(f"embedded file is outside the physical checkout: {package}")
            files[name] = {"path": relative, "sha256": scope.digest(source)}
        result[package] = files
    return result


def package_membership(scope, packages, expected):
    """Prove that the pinned files and imports are selected by the SDK."""
    result = {}
    for name, check in expected.items():
        package = packages.get(name)
        location = ("checkout", check["directory"])
        if package is None or scope.identify(package["Dir"]) != location:
            raise TestScopeBlocked(f"selected package differs from the frozen source: {name}")
        observed = {"directory": check["directory"]}
        for field, go_field in (("goFiles", "GoFiles"), ("imports", "Imports")):
            chosen = set(package.get(go_field, ()))
            observed[field] = {value: value in chosen for value in check[field]}
            if observed[field] != check[field]:
                raise TestScopeBlocked(f"selected package {field} differ from the frozen membership: {name}")
        result[name] = observed
    return result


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
        self.texts = {}
        self.selected_aliases = {}

    def identify(self, path):
        return self.root_relative(Path(path).resolve(strict=True))

    def root_relative(self, path):
        for name, root in self.roots:
            if path.is_relative_to(root):
                return name, path.relative_to(root).as_posix()
        raise TestScopeBlocked("production input outside the declared root mappings")

    def digest(self, path):
        path = Path(path)
        if path not in self.digests:
            self.digests[path] = scale.digest(path)
        return self.digests[path]

    def lines(self, path):
        """Return the lines of a source file, read again only after its identity, size or times change.

        Answers are checked between timed requests. goplsd verifies a file
        that another process opened before it answers the next request, and
        scans the checkout again after more than 64 of them, so a check that
        reopened every answer file would add its own cost to that request.
        """
        info = Path(path).stat()
        state = (info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns)
        known = self.texts.get(path)
        if known is None or known[0] != state:
            known = self.texts[path] = (state, Path(path).read_text(encoding="utf-8").split("\n"))
        return known[1]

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
        aliases = {}
        for package in packages.values():
            if not any(package.get(key) for key in fields):
                continue
            directory = Path(package["Dir"])
            for name in (name for field in fields for name in package.get(field, ())):
                # The test main produced by Go is not indexed source.
                if Path(name).is_absolute():
                    continue
                path = directory / name
                physical = path.resolve(strict=True)
                identity = self.root_relative(physical)
                if path != physical:
                    if self.root_relative(path)[0] != identity[0]:
                        raise TestScopeBlocked("selected source alias crosses declared roots")
                    aliases[path] = physical
                selected.add(identity)
        self.selected_aliases = aliases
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
    test_only = test_only_packages(before)
    production = before.keys() - test_only
    if production != after.keys():
        missing, added = production - after.keys(), after.keys() - production
        raise TestScopeBlocked(f"the mirror changes package selection: missing {sorted(missing)[:4]}, added {sorted(added)[:4]}")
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
    for name in sorted(production):
        original_package = left.package(before[name])
        if original_package != right.package(after[name]):
            raise TestScopeBlocked(f"the mirror changes selected production inputs for {name}")
        proof.update(json.dumps([name, original_package], sort_keys=True).encode("utf-8"))
        proof.update(b"\n")
    return {"packages": len(production), "productionGraphSHA256": proof.hexdigest(),
            "removedTestOnlyPackages": sorted(test_only),
            "removedTests": [{"root": root, "file": file} for root, file in sorted(removed)]}


def build_mirror(go, repository, directory, original, fixed_roots, packages, tags, timeout):
    """Construct an owned mirror and prove its production graph before use."""
    roots, environment, patterns = original
    workspace = environment["GOWORK"]
    named_paths = list(roots.values()) + ([Path(workspace)] if workspace != "off" else [])
    if any(not path.resolve(strict=True).is_relative_to(repository) for path in named_paths):
        raise TestScopeBlocked("the test-free profile needs explicit mirror mappings for external replacements")
    mirror_roots = {name: directory / path.relative_to(repository) for name, path in roots.items()}
    mirror_work = workspace if workspace == "off" else str(directory / Path(workspace).relative_to(repository))
    scope = Scope(roots, fixed_roots)
    shutil.copytree(repository, directory, symlinks=True, ignore=shutil.ignore_patterns(".git"))
    removed = sorted(scope.tests(packages))
    for name, file in removed:
        target = mirror_roots[name] / file
        if target.resolve(strict=True) != target or not target.is_file():
            raise TestScopeBlocked("the test-free mirror cannot remove an aliased test input")
        target.unlink()
    mirror_env = dict(environment, GOWORK=mirror_work, GOCACHE=str(directory.parent / "mirror-proof-cache"))
    proof = verify(go, original, (mirror_roots, mirror_env, patterns), fixed_roots, tags, timeout)
    section = {"roots": {name: str(path) for name, path in mirror_roots.items()}, "workspace": mirror_work, "patterns": patterns}
    return section, proof
