"""Prepare pinned campaign profiles for offline oracle and candidate runs."""

import argparse
import json
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import time

import acceptance_guard
import acceptance_runtime
import oracle_test_scope
import scale
import shared_index_oracle as oracle


PROFILES = oracle.ACCEPTANCE_SOURCES.with_name("acceptance-profiles.json")


def load(path):
    return json.loads(path.read_text(encoding="utf-8"))


def package_patterns(directories):
    return ["./..." if directory == Path(".") else f"./{directory.as_posix()}/..."
            for directory in sorted(directories)]


def local_dependency_scope(go, root, env, packages, timeout, *, tags=(), vendor=False, tests=True):
    """Close the package selection under local dependencies and filter prefixes."""
    directories = {Path(package) for package in packages}
    deadline = time.monotonic() + timeout
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("dependency-closed package selection timed out")
        patterns = package_patterns(directories)
        command = ["list", "-deps", *(["-test"] if tests else []), "-pgo=off",
                   "-tags=" + ",".join(tags), "-json=Dir", *patterns]
        closure = set(directories)
        for item in oracle_test_scope.go_json(go, command, root, env, remaining, "campaign dependency graph"):
            if not item.get("Dir"):
                continue
            directory = Path(item["Dir"]).resolve(strict=True)
            if directory.is_relative_to(root) and not (vendor and directory.is_relative_to(root / "vendor")):
                closure.add(directory.relative_to(root))
        # A filter includes package directories below it. List those patterns
        # in the next pass as well, so additional packages retain their imports.
        reduced = {directory for directory in closure if not any(parent in closure for parent in directory.parents)}
        if reduced == directories:
            return patterns, sorted(directory.as_posix() for directory in directories)
        directories = reduced


def corpus_queries(corpus):
    return load(oracle.ACCEPTANCE_QUERIES)["corpora"][corpus]["queries"]


def load_recipe(source, name):
    profiles = load(PROFILES)
    if profiles["format"] != 1:
        raise ValueError("unsupported campaign profile catalog")
    key = source["corpus"]
    recipe = dict(profiles["defaults"], **profiles["corpora"][key][name])
    if "maxInventoryBytes" in recipe:
        limit = recipe["maxInventoryBytes"]
        if type(limit) is not int or not 1 <= limit < (1 << 63) - 1:
            raise ValueError("a pinned inventory budget must be a positive byte count")
    fixtures = {item["id"]: item for item in load(oracle.ACCEPTANCE_SOURCES)["corpora"]}
    checkout = Path(recipe["root"])
    if checkout.is_absolute() or ".." in checkout.parts:
        raise ValueError("a profile root must be inside its prepared repository")
    workspace = recipe["workspace"]
    if workspace == "committed" and checkout == Path("."):
        modules = fixtures[key]["committedWorkspace"]["use"]
    elif workspace == "off":
        modules = [checkout.as_posix()]
    else:
        raise ValueError("invalid prepared workspace selection")
    queries = corpus_queries(key)
    selected = [q for q in queries if q["module"] in modules and
                q["scope"] != "vendor-origin" and
                recipe["target"] in q.get("targets", [recipe["target"]]) and
                name in q.get("profiles", [name]) and
                (recipe["indexTests"] or q["scope"] != "test")]
    if not selected or recipe["selection"] not in ("anchor-packages", "main-modules"):
        raise ValueError("invalid campaign package selection")
    if "directoryFilters" in recipe:
        filters = recipe["directoryFilters"]
        if (recipe["selection"] != "main-modules" or not isinstance(filters, list) or not filters
                or any(not isinstance(item, str) or not item.startswith("-") or item[1:] in ("", ".") or Path(item[1:]).is_absolute()
                       or ".." in Path(item[1:]).parts or Path(item[1:]).as_posix() != item[1:] for item in filters)):
            raise ValueError("explicit filters must exclude named directories from a full module profile")
    definition_queries = {q["id"] for q in selected if "definition" in q["operations"]}
    for query, location in recipe.get("definitionFiles", {}).items():
        if (query not in definition_queries or not isinstance(location, list) or len(location) != 2
                or location[0] not in ("checkout", "repository", "modcache", "sdk") or not isinstance(location[1], str)):
            raise ValueError(f"invalid pinned definition file for {query}")
        path = Path(location[1])
        if path.is_absolute() or ".." in path.parts or path.suffix != ".go" or path.as_posix() != location[1]:
            raise ValueError(f"invalid pinned definition file for {query}")
    for package, names in recipe.get("embedFiles", {}).items():
        if (not package or not isinstance(names, list) or not names or len(names) != len(set(names))
                or any(not name or Path(name).is_absolute() or ".." in Path(name).parts or Path(name).as_posix() != name
                       for name in names)):
            raise ValueError(f"invalid pinned embedded files for {package}")
    for package, check in recipe.get("packageMembership", {}).items():
        if not package or not isinstance(check, dict) or check.keys() != {"directory", "goFiles", "imports"}:
            raise ValueError(f"invalid pinned package membership: {package}")
        directory = Path(check["directory"])
        if directory.is_absolute() or ".." in directory.parts or directory.as_posix() != check["directory"]:
            raise ValueError(f"invalid pinned package directory: {package}")
        if any(not isinstance(check[field], dict) or not check[field]
               or any(not name or type(selected) is not bool for name, selected in check[field].items())
               for field in ("goFiles", "imports")):
            raise ValueError(f"invalid pinned package files or imports: {package}")
        if any(Path(name).name != name or Path(name).suffix != ".go" for name in check["goFiles"]):
            raise ValueError(f"pinned package files must be local Go basenames: {package}")
    excluded_tests = {q["id"] for q in queries if not recipe["indexTests"] and
                      q["module"] in modules and q["scope"] == "test"}
    if refusals := recipe.get("indexedRefusals"):
        vendor_origins = {q["id"] for q in queries if q["scope"] == "vendor-origin" and q["module"] in modules
                          and Path(q["file"]).is_relative_to(checkout / "vendor") and recipe["moduleMode"] == "vendor"}
        if not refusals.keys() <= excluded_tests | vendor_origins or any(code != "unsupported_index_query" for code in refusals.values()):
            raise ValueError("the profile cannot prove its declared test-source or vendor-origin refusals")
    if "cgoCompilePackages" in recipe:
        packages = recipe["cgoCompilePackages"]
        if (not recipe["cgo"] or recipe["target"] != "host" or not isinstance(packages, list) or not packages
                or any(not isinstance(item, str) or not item or Path(item).is_absolute() or ".." in Path(item).parts
                       or Path(item).as_posix() != item for item in packages) or len(set(packages)) != len(packages)):
            raise ValueError("a cgo compile check requires named packages on the native host")
    if "indexedAdmission" in recipe and (recipe["indexedAdmission"] != "unsupported_index_profile"
                                         or not recipe["cgo"] or recipe["target"] != "host"):
        raise ValueError("the declared profile refusal requires native cgo")
    if refusals := recipe.get("hybridRefusals"):
        dependencies = {q["id"] for q in selected if q["scope"] == "dependency" and q["operations"] == ["definition"]}
        allowed = {query: "unsupported_index_query" for query in excluded_tests}
        if recipe.get("indexedAdmission"):
            allowed.update({query: "permission_denied" for query in dependencies})
        if any(allowed.get(query) != code for query, code in refusals.items()):
            raise ValueError("hybrid refusals require pinned out-of-scope origins or definitions")
    return recipe, modules, selected


def profile_inventory(packages, scope, files):
    paths = dict(scope.roots)
    counts = dict.fromkeys(paths, 0)
    sizes = dict.fromkeys(paths, 0)
    for identity, relative in files:
        counts[identity] += 1
        sizes[identity] += (paths[identity] / relative).stat().st_size
    return {"packageVariants": len(packages),
            "mainPackageVariants": sum(bool((row.get("Module") or {}).get("Main")) for row in packages.values()),
            "selectedGoFiles": len(files), "goFilesByRoot": counts, "goFileBytesByRoot": sizes}


def verify_filter_inputs(root, packages, module_roots, filters, *, tests):
    """Reject explicit exclusion of any SDK-selected package or input."""
    excluded = [root / item[1:] for item in filters]
    if any(not directory.is_dir() or directory.resolve() != directory for directory in excluded):
        raise ValueError("an explicit exclusion does not name a physical checkout directory")
    if any(directory.is_relative_to(path) for directory in module_roots for path in excluded):
        raise ValueError("an explicit filter excludes a selected main module")
    fields = oracle_test_scope.SOURCE_FIELDS
    if tests:
        fields += oracle_test_scope.TEST_FIELDS + oracle_test_scope.TEST_EMBED_FIELDS
    for package in packages.values():
        directory = Path(package["Dir"])
        if not directory.is_relative_to(root):
            continue
        if any(directory.is_relative_to(path) or directory.resolve().is_relative_to(path) for path in excluded):
            raise ValueError("an explicit filter excludes a selected Go package")
        inputs = (directory / file for field in fields for file in package.get(field, ()))
        for source in inputs:
            if any(source.is_relative_to(path) or source.resolve().is_relative_to(path) for path in excluded):
                raise ValueError("an explicit filter excludes a selected build input")


def main_modules(go, root, repository, env, expected, timeout):
    listed = oracle_test_scope.go_json(go, ["list", "-m", "-json"], root, env, timeout, "main modules")
    modules = []
    for row in listed:
        directory = Path(row["Dir"]).resolve(strict=True)
        if not row.get("Main") or not directory.is_relative_to(repository):
            raise ValueError("the profile selected an unexpected main module")
        modules.append({"directory": directory.relative_to(repository).as_posix(), "path": row["Path"],
                        "goVersion": row["GoVersion"]})
    if sorted(row["directory"] for row in modules) != sorted(expected):
        raise ValueError("the observed main modules differ from the frozen workspace")
    return sorted(modules, key=lambda row: row["directory"])


def prepare_module_metadata(go, directory, root, repository, modules, env, offline, timeout, *, test_excluded):
    if env["GOFLAGS"] == "-mod=vendor":
        return None
    workspace = env["GOWORK"]
    declarations = [("mod", repository / module / "go.mod") for module in modules]
    if workspace != "off":
        declarations.append(("work", Path(workspace)))

    def has_local_replacement(kind, path):
        rows = oracle_test_scope.go_json(go, [kind, "edit", "-json", path], root, offline, timeout, "module declarations")
        return any(not replacement["New"].get("Version") for row in rows for replacement in row.get("Replace") or ())

    if not test_excluded and not any(has_local_replacement(kind, path) for kind, path in declarations):
        return None
    command = ["list", "-m", "-json", "-e=false", "-mod=readonly"]
    if workspace != "off":
        workspace_sum = Path(workspace + ".sum")
        copy = directory / "workspace-checksums"
        copy.write_bytes(workspace_sum.read_bytes() if workspace_sum.exists() else b"")
        overlay = directory / "workspace-checksums-overlay.json"
        scale.dump(overlay, {"Replace": {str(workspace_sum): str(copy)}})
        command.append(f"-overlay={overlay}")
    command.append("all")
    # The broker resolves local replacements across the entire module graph.
    # Package preflight alone may leave metadata for unused modules uncached.
    list(oracle_test_scope.go_json(go, command, root, env, timeout, "module metadata preparation"))
    return sum(1 for _ in oracle_test_scope.go_json(go, command, root, offline, timeout, "offline module metadata"))


def mac_grafana_workspace(corpus, name, *, host):
    # The frozen analysis target is linux/amd64 on both hosts.
    return (host == "darwin/arm64" and corpus == "grafana"
            and name in {"committed-workspace", "filtered-workspace"})


def prepare_native_inputs(go, repository, modules, env, offline, tags, timeout, *, offline_limit=30):
    """Prepare and independently check the whole-module native load barrier."""
    command = ["list", "-json=ImportPath,Error,DepsErrors,Incomplete", "-tags=" + ",".join(tags), "./..."]
    try:
        counts = {}
        for module in modules:
            root = repository / module
            list(oracle_test_scope.go_json(go, command, root, env, timeout, "native package inputs"))
            packages = list(oracle_test_scope.go_json(go, command, root, offline, min(timeout, offline_limit), "offline native package inputs"))
            if any(not row.get("ImportPath") or row.get("Error") or row.get("DepsErrors")
                   or row.get("Incomplete") for row in packages):
                raise ValueError(f"native package metadata is incomplete for main module {module}")
            # A workspace may include a tool module with no files for these tags.
            counts[module] = len(packages)
        if not any(counts.values()):
            raise ValueError("native package metadata is empty across the selected main modules")
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        return {"status": "BLOCKED", "reason": scale.error_text(error)}
    return {"status": "PASS", "packagesByModule": counts}


def native_compiler(go, env, name, timeout):
    program = shutil.which(name, path=env["PATH"])
    if not program:
        raise ValueError("the native cgo profile requires the compiler selected by Go")
    settings = None
    if sys.platform == "darwin" and Path(program).parent == Path("/usr/bin"):
        # Resolving Apple's clang shim bypasses its implicit macOS sysroot.
        program = scale.run("/usr/bin/xcrun", "--find", Path(program).name, env=env, timeout=timeout)
        sysroot = Path(scale.run("/usr/bin/xcrun", "--sdk", "macosx", "--show-sdk-path", env=env, timeout=timeout)).resolve(strict=True)
        settings = sysroot / "SDKSettings.json"
    executable = Path(program).resolve(strict=True)
    compiler_environment = {"CC": str(executable)}
    compile_flags = ("CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS")
    flags = json.loads(scale.run(go, "env", "-json", *compile_flags, env=env, timeout=timeout))
    if settings is not None:
        flag = "-isysroot " + shlex.quote(str(settings.parent))
        for name in ("CGO_CPPFLAGS", "CGO_LDFLAGS"):
            flags[name] = (flags[name] + " " + flag).strip()
    compiler_environment.update(flags)
    proof = {"sha256": scale.digest(executable), "flags": flags,
             "version": scale.run(executable, "--version", env=env, timeout=timeout).splitlines()[0]}
    if settings is not None:
        proof["sysroot"] = {"settings": str(settings), "sha256": scale.digest(settings)}
    return compiler_environment, proof


def compile_cgo(go, directory, root, env, tags, packages, timeout):
    binaries = directory / "cgo-check"
    binaries.mkdir()
    command = [go, "test", "-c", "-p=2", "-pgo=off", "-tags=" + ",".join(tags), "-o", str(binaries) + "/",
               *("./" + package for package in packages)]
    result = subprocess.run(command, cwd=root, env=dict(env, GOCACHE=str(directory / "cgo-build-cache")),
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=timeout, check=False)
    if result.returncode:
        details = "\n".join(result.stdout.splitlines()[:8])
        raise ValueError(f"offline cgo compilation failed (exit {result.returncode}): {details}")
    return {"status": "PASS", "packages": packages}


def prepare(go, prepared, directory, source, name, timeout, *, native=False, warm_repeats=0):
    recipe, modules, queries = load_recipe(source, name)
    # Bind the spec to this corpus's profiles and the shared defaults only.
    profile_digest = scale.manifest_entry_digest(PROFILES, source["corpus"])
    query_ids = [q["id"] for q in queries]
    oracle.read_campaign_queries(prepared, query_ids)
    repository = (prepared / "repository").resolve(strict=True)
    root = (repository / recipe["root"]).resolve(strict=True)
    if not root.is_relative_to(repository):
        raise ValueError("the profile root escapes the prepared checkout")
    workspace = str(repository / "go.work") if recipe["workspace"] == "committed" else "off"
    targets = dict(checkout=str(root))
    if root != repository:
        targets["repository"] = str(repository)
    env = scale.environment(directory, go, offline=False)
    Path(env["HOME"]).mkdir()
    cache = Path(env["GOMODCACHE"])
    cache.mkdir()
    env.update(GOWORK=workspace, GOFLAGS="-mod=" + recipe["moduleMode"], CGO_ENABLED=str(int(recipe["cgo"])))
    toolchain = json.loads(scale.run(go, "env", "-json", "GOVERSION", "GOROOT", "GOHOSTOS", "GOHOSTARCH", "CC",
                                     env=env, timeout=timeout))
    if toolchain["GOVERSION"] != recipe["sdk"]:
        raise ValueError("the selected SDK differs from the frozen profile")
    target = "/".join((toolchain["GOHOSTOS"], toolchain["GOHOSTARCH"])) if recipe["target"] == "host" else recipe["target"]
    env["GOOS"], env["GOARCH"] = target.split("/")
    compiler, compiler_environment = None, {}
    if recipe["cgo"]:
        compiler_environment, compiler = native_compiler(go, env, toolchain["CC"], timeout)
        env.update(compiler_environment)
    oracle.verify_prepared_checkout(repository, source, env)
    tags, tests = recipe["tags"], recipe["indexTests"]
    mirror, mirror_proof, native_preflight, cgo_compile = None, None, None, None
    with acceptance_guard.read_only_checkout(repository) as observed:
        if recipe["selection"] == "main-modules":
            patterns = package_patterns({Path(module).relative_to(recipe["root"]) for module in modules})
            selected = []
            # List roots together with the nested modules that ./... does not traverse.
            oracle_test_scope.graph(go, root, env, patterns, tags, timeout, tests=tests)
        else:
            origins = {Path(q["file"]).parent.relative_to(recipe["root"]) for q in queries}
            patterns, selected = local_dependency_scope(go, root, env, origins, timeout, tags=tags,
                                                        vendor=recipe["moduleMode"] == "vendor", tests=tests)
        offline = dict(env, **oracle_test_scope.OFFLINE, GOVCS="*:off", GOCACHE=str(directory / "verification-cache"))
        metadata_modules = prepare_module_metadata(go, directory, root, repository, modules, env, offline, timeout,
                                                   test_excluded=not tests)
        if native:
            cold = not warm_repeats and mac_grafana_workspace(
                source["corpus"], name, host=acceptance_runtime.host_target())
            native_preflight = prepare_native_inputs(go, repository, modules, env, offline, tags, timeout,
                                                      offline_limit=timeout if cold else 30)
        graph = oracle_test_scope.graph(go, root, offline, patterns, tags, timeout, tests=tests)
        if packages := recipe.get("cgoCompilePackages"):
            cgo_compile = compile_cgo(go, directory, root, offline, tags, packages, timeout)
        observed_modules = main_modules(go, root, repository, offline, modules, timeout)
        scope = oracle_test_scope.Scope(targets, {"sdk": toolchain["GOROOT"], "modcache": str(cache)})
        files = scope.selected_sources(graph, tests)
        if explicit_filters := recipe.get("directoryFilters"):
            module_roots = [repository / module["directory"] for module in observed_modules]
            verify_filter_inputs(root, graph, module_roots, explicit_filters, tests=tests)
        inventory = profile_inventory(graph, scope, files)
        embeds = oracle_test_scope.embedded_inputs(scope, graph, recipe.get("embedFiles", {}))
        membership = oracle_test_scope.package_membership(scope, graph, recipe.get("packageMembership", {}))
        inactive = [q["id"] for q in queries if scope.identify(repository / q["file"]) not in files]
        if inactive:
            raise ValueError(f"profile does not include frozen query sources: {', '.join(inactive)}")
        refusal_ids = list(recipe.get("indexedRefusals", {}))
        if refusal_ids:
            _, refusals = oracle.read_campaign_queries(prepared, refusal_ids)
            missing = [q["id"] for q in refusals if q["scope"] == "vendor-origin" and scope.identify(repository / q["file"]) not in files]
            if missing:
                raise ValueError(f"vendor refusal targets are missing from the selected graph: {', '.join(missing)}")
        if not tests:
            mirror, mirror_proof = oracle_test_scope.build_mirror(go, repository, directory / "test-free-source",
                                                                  ({name: Path(path) for name, path in targets.items()}, offline, patterns),
                                                                  scope.fixed, graph, tags, timeout)
    filters = recipe.get("directoryFilters", ["-", *(f"+{item}" for item in selected)] if selected and selected != ["."] else [])
    spec = {key: recipe[key] for key in ("moduleMode", "indexTests", "cgo", "tags")}
    spec.update(profileID=name, profileManifestSHA256=profile_digest, moduleCache=str(cache), target=target,
                directoryFilters=filters, captureNativeCatalog=True, warmRepeats=warm_repeats,
                original={"roots": targets, "workspace": workspace, "patterns": patterns})
    if definitions := recipe.get("definitionFiles"):
        spec["definitionFiles"] = definitions
    if embeds:
        spec["embedFiles"] = recipe["embedFiles"]
    if membership:
        spec["packageMembership"] = recipe["packageMembership"]
    if "maxInventoryBytes" in recipe:
        spec["maxInventoryBytes"] = recipe["maxInventoryBytes"]
    if compiler:
        spec.update(compilerEnvironment=compiler_environment, compiler=compiler)
    if cgo_compile:
        spec["cgoCompilePackages"] = cgo_compile["packages"]
    if admission := recipe.get("indexedAdmission"):
        spec.update(indexedAdmission=admission, hybridIndexAvailable=False)
    if mirror is not None:
        spec["mirror"] = mirror
    if refusals := recipe.get("indexedRefusals"):
        spec["indexedRefusals"] = refusals
    if refusals := recipe.get("hybridRefusals"):
        spec["hybridRefusals"] = refusals
    scale.dump(directory / "scope.json", spec)
    return {"status": "PASS", "stage": "preparation", "corpus": source["corpus"], "profile": name,
            "sourceRevision": source["revision"], "queries": query_ids, "mainModules": observed_modules,
            "scopeSHA256": scale.digest(directory / "scope.json"), "sdkSHA256": scale.digest(go),
            "inventory": inventory, "moduleMetadataCount": metadata_modules, "checkout": observed, "testExcludedProof": mirror_proof,
            "embeddedInputs": embeds, "packageMembership": membership, "directoryFilters": filters,
            "nativePreflight": native_preflight, "compiler": compiler, "cgoCompile": cgo_compile,
            "offlineGoEnvironment": oracle_test_scope.OFFLINE}


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--profile", required=True)
    parser.add_argument("--directory", type=Path, required=True, help="new directory for the profile and its caches")
    parser.add_argument("--go", default="go")
    parser.add_argument("--native-preflight", action="store_true", help="also verify whole-module offline native inputs")
    parser.add_argument("--warm-repeats", type=int, default=0)
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or not 0 <= args.warm_repeats <= 20:
        parser.error("--timeout must be positive and --warm-repeats must be between zero and twenty")
    directory = args.directory.resolve()
    prepared = args.prepared.resolve(strict=True)
    if directory.is_relative_to(prepared):
        parser.error("place the profile directory outside the prepared source")
    directory.mkdir()
    try:
        go = scale.resolve_go(scale.absolute_program(args.go))
        result = prepare(go, prepared, directory, load(prepared / "source.json"), args.profile, args.timeout,
                         native=args.native_preflight, warm_repeats=args.warm_repeats)
    except (OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result = {"status": "BLOCKED", "stage": "preparation", "profile": args.profile, "reason": scale.error_text(error)}
    scale.dump(directory / "preparation.json", result)
    return 0 if result["status"] == "PASS" else 1
