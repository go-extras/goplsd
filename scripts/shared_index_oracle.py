"""Prepare the frozen shared-index fixtures and verify saved-file answers."""

import argparse
from contextlib import ExitStack, contextmanager, suppress
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import shutil
import stat
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit
from urllib.request import url2pathname

import acceptance_verdict
import scale
import scale_worktrees

BASE_MANIFEST = Path(__file__).resolve().parents[1] / "research/shared-index/experiment.json"
MANIFEST = Path(os.environ.get("GOPLSD_QUALIFICATION_MANIFEST", BASE_MANIFEST)).resolve()
ENGINE_MANIFEST = BASE_MANIFEST.parents[1] / "qualification/shared-engine-ptah.json"
ACCEPTANCE_SOURCES = BASE_MANIFEST.parents[1] / "qualification/acceptance-sources.json"
ACCEPTANCE_QUERIES = BASE_MANIFEST.parents[1] / "qualification/acceptance-queries.json"
OPERATIONS = ("definition", "references")
ANALYSIS_TARGETS = ("linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64")
LAYOUT_PROBE = BASE_MANIFEST.with_name("layout-probe.json")
DIVERGED_FILES = (
    ("internal/cli/root/root.go", "Root"),
    ("config/projectconfig/config.go", "ProjectConfig"),
    ("migration/schemadiff/schemadiff.go", "SchemaDiff"),
    ("provider-sdk/provider/provider.go", "Provider"),
)
DIVERGED_NEW_FILE = "core/query/goplsd_diverged_agent.go"

# Keep Ptah's original divergence recipe. The other fixtures use the same
# private declarations in different packages. Appending them preserves the
# offsets and reference sets of the oracle's existing symbols.
ATTACH_EDITS = {
    "ptah": (DIVERGED_FILES, DIVERGED_NEW_FILE, "query"),
    "x-tools": ((("go/packages/packages.go", "Packages"), ("go/analysis/analysis.go", "Analysis"),
                 ("go/ssa/ssa.go", "SSA"), ("go/types/typeutil/map.go", "Typeutil")),
                "go/ast/astutil/goplsd_diverged_agent.go", "astutil"),
    "small": ((("client/client.go", "Client"), ("api/lookup.go", "API")),
              "other/goplsd_diverged_agent.go", "other"),
    "tailscale": ((("atomicfile/atomicfile.go", "Atomicfile"), ("ipn/prefs.go", "Prefs"),
                   ("tailcfg/tailcfg.go", "Tailcfg"), ("util/mak/mak.go", "Mak")),
                  "ipn/goplsd_diverged_agent.go", "ipn"),
    "kubernetes": ((("pkg/scheduler/framework/interface.go", "Framework"),
                    ("pkg/scheduler/schedule_one.go", "Scheduler"),
                    ("pkg/scheduler/framework/preemption/preemption.go", "Preemption"),
                    ("pkg/controller/deployment/deployment_controller.go", "Deployment")),
                   "pkg/scheduler/framework/goplsd_diverged_agent.go", "framework"),
}
# Corpora outside the frozen base manifest. Each overlay supplies only its
# corpus and, where needed, a module mode; every other pin is the engine's.
CORPUS_OVERLAYS = {"x-tools": "open-corpus.json", "tailscale": "tailscale-corpus.json",
                   "kubernetes": "kubernetes-corpus.json"}


def engine_manifest(corpus):
    """Apply the shared engine's tool pins to the original workload for this corpus."""
    pin = scale.read_manifest(ENGINE_MANIFEST)
    if pin["frozenCorpus"] != "ptah" or pin["baseManifestSHA256"] != scale.digest(BASE_MANIFEST):
        raise ValueError("the engine qualification must use the frozen Ptah plan as its base")
    if corpus in CORPUS_OVERLAYS:
        source = scale.read_manifest(ENGINE_MANIFEST.with_name(CORPUS_OVERLAYS[corpus]))
        if source["baseManifestSHA256"] != pin["baseManifestSHA256"] or source["corpus"]["name"] != corpus:
            raise ValueError(f"the {corpus} qualification has a different base or corpus")
        del pin["frozenCorpus"]
        pin["corpus"] = source["corpus"]
        if "moduleMode" in source["qualification"]:
            pin["qualification"]["moduleMode"] = source["qualification"]["moduleMode"]
    elif corpus in ("small", "ptah"):
        pin["frozenCorpus"] = corpus
    else:
        raise ValueError("unknown engine qualification corpus")
    return pin


def engine_manifest_bytes(pin):
    """The measured fixture records the digest of the exact generated file."""
    return (json.dumps(pin, indent=2, sort_keys=True) + "\n").encode("utf-8")


def manifest():
    if MANIFEST == BASE_MANIFEST:
        return scale.read_manifest(BASE_MANIFEST)
    return qualification_protocol(scale.read_manifest(MANIFEST))


def qualification_protocol(overlay):
    protocol = scale.read_manifest(BASE_MANIFEST)
    if overlay.get("format") != 1 or overlay.get("baseManifestSHA256") != scale.digest(BASE_MANIFEST):
        raise ValueError("qualification manifest does not match the frozen base manifest")
    protocol["qualification"] = overlay.get("qualification", {})
    if "frozenCorpus" in overlay:
        name = overlay["frozenCorpus"]
        if "corpus" in overlay or not isinstance(name, str) or name not in protocol["corpora"]:
            raise ValueError("qualification must select exactly one existing frozen corpus")
        if "moduleMode" in protocol["qualification"]:
            raise ValueError("qualification must retain the frozen corpus module mode")
        protocol["corpora"] = {name: protocol["corpora"][name]}
        return protocol
    corpus = overlay.get("corpus")
    if not isinstance(corpus, dict) or not isinstance(corpus.get("name"), str):
        raise ValueError("qualification manifest has no named corpus")
    name = corpus["name"]
    if name in protocol["corpora"]:
        raise ValueError("qualification corpus must not replace a frozen corpus")
    protocol["corpora"] = {name: {key: value for key, value in corpus.items() if key != "name"}}
    module_mode = protocol["qualification"].get("moduleMode", "readonly")
    if module_mode not in ("readonly", "vendor"):
        raise ValueError("unsupported qualification module mode")
    protocol["profile"]["environment"]["GOFLAGS"] = "-mod=" + module_mode
    return protocol


def query_fixture(corpus, layout_study=False):
    fixture = manifest()["corpora"][corpus]
    if layout_study:
        if corpus != "ptah":
            raise ValueError("the fixed layout-study probe is a Ptah declaration")
        fixture["queries"].append(json.loads(LAYOUT_PROBE.read_text(encoding="utf-8")))
    return fixture


def environment(run, go, prepared, *, offline=True, analysis_target=None):
    env = scale.environment(run, go, offline)
    env.update(manifest()["profile"]["environment"])
    if analysis_target:
        env["GOOS"], env["GOARCH"] = analysis_target.split("/")
    if not offline:
        env.pop("GOPROXY")
        env.pop("GOSUMDB")
    env.update(GOMODCACHE=str(prepared / "modcache"), GOCACHE=str(run / "gocache"),
               GOPLSCACHE=str(run / "goplscache"), GOPATH=str(run / "gopath"))
    Path(env["HOME"]).mkdir(parents=True, exist_ok=True)
    return env


def replace(root, mutation):
    path = root / mutation["file"]
    data = path.read_bytes()
    old, new = (mutation[key].encode() for key in ("old", "new"))
    if data.count(old) != 1:
        raise ValueError("mutation anchor must occur exactly once")
    prior = path.stat() if mutation.get("preserveMtime") else None
    path.write_bytes(data.replace(old, new))
    if prior:
        os.utime(path, ns=(prior.st_atime_ns, prior.st_mtime_ns))


def write_small_files(root, fixture):
    root.mkdir()
    files = dict(fixture["files"])
    for package in range(fixture.get("workspacePackagePairs", 0)):
        name = f"pkg{package:02}"
        files[f"library/{name}/value.go"] = (
            f"package {name}\n\n"
            "type Entry struct { Value int }\n"
            f"func New() Entry {{ return Entry{{Value: {package}}} }}\n"
            "func (entry Entry) Next() int { return entry.Value + 1 }\n"
        )
        files[f"app/{name}/use.go"] = (
            f'package {name}\n\nimport "example.test/workspace-library/{name}"\n'
            f"func Next() int {{ return {name}.New().Next() }}\n"
        )
    for relative, content in files.items():
        path = root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")


def create_small(root, fixture, env):
    write_small_files(root, fixture)
    scale.git(root, "init", "-q", env=env)
    scale.git(root, "add", ".", env=env)
    scale.git(root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
              "commit", "-qm", "Shared-index fixture", env=env)


def add_worktree(repository, root, revision, env):
    scale.git(repository, "worktree", "add", "--detach", "--quiet", str(root), revision, env=env)


def divergence_patch(corpus, number):
    """Return exact additions by path. Existing files get a suffix and the new file gets its full contents."""
    markers, new_file, package = ATTACH_EDITS[corpus]
    additions = {path: f'\nconst goplsdDivergedAgent{number:02}{label} = "agent-{number:02}-{label.lower()}"\n'
                 for path, label in markers}
    additions[new_file] = f'package {package}\n\nconst goplsdDivergedAgent{number:02}Query = "agent-{number:02}-query"\n'
    return additions


def divergence_plan(corpus, count):
    markers, new_file, _ = ATTACH_EDITS[corpus]
    return {"modifiedFiles": [path for path, _ in markers], "newFile": new_file, "uniquePerWorktree": True,
            "patchesSHA256": [scale.semantic_digest(divergence_patch(corpus, n)) for n in range(1, count + 1)]}


def diverged_changes(corpus, count):
    return dict(divergence_plan(corpus, count), fixtureBuilderSHA256=scale.digest(Path(__file__)))


def apply_attach_edits(root, corpus, number):
    markers, new_file, _ = ATTACH_EDITS[corpus]
    additions = divergence_patch(corpus, number)
    for path in additions:
        if (root / path).resolve() != root / path:
            raise ValueError("a divergence path crosses a symlink")
    for relative, label in markers:
        path = root / relative
        data = path.read_bytes()
        if not data.endswith(b"\n"):
            raise ValueError(f"diverged source lacks a final newline: {relative}")
        if f"goplsdDivergedAgent{number:02}{label}".encode() in data:
            raise ValueError(f"diverged marker already exists: {relative}")
        path.write_bytes(data + additions[relative].encode())
    with (root / new_file).open("xb") as output:
        output.write(additions[new_file].encode())


@contextmanager
def diverged_worktrees(prepared, go, revision, count, *, corpus="ptah"):
    """Apply the fixed per-agent edits outside the timed interval."""
    repository = prepared / "repository"
    env = environment(prepared, go, prepared)
    markers, new_file, _ = ATTACH_EDITS[corpus]
    wanted = {f"M {relative}" for relative, _ in markers}
    wanted.add(f"?? {new_file}")
    originals = {path: subprocess.check_output(["git", "-C", str(repository), "show", f"{revision}:{path}"], env=env)
                 for path, _ in markers}
    roots = []
    completed = False
    try:
        for number in range(1, count + 1):
            root = prepared / f"diverged-{number:02}"
            if root.exists():
                raise ValueError(f"diverged worktree already exists: {root.name}")
            add_worktree(repository, root, revision, env)
            roots.append(root)
            apply_attach_edits(root, corpus, number)
            status = scale.git(root, "status", "--porcelain", "--untracked-files=all", env=env)
            # scale.git strips the complete output, including the first status column.
            observed = {line.strip() for line in status.splitlines()}
            if observed != wanted:
                raise ValueError(
                    f"unexpected diverged worktree status: {root.name}: "
                    f"observed={sorted(observed)!r} wanted={sorted(wanted)!r}"
                )
            for path, suffix in divergence_patch(corpus, number).items():
                if (root / path).read_bytes() != originals.get(path, b"") + suffix.encode():
                    raise ValueError(f"diverged worktree bytes differ from the frozen patch: {root.name}/{path}")
        # Age the edits past the two-second young-file window before timing.
        time.sleep(2.1)
        # A caller's edits to its target list must not change cleanup ownership.
        yield roots.copy()
        completed = True
    finally:
        failures = []
        for root in reversed(roots):
            try:
                scale.git(repository, "worktree", "remove", "--force", str(root), env=env)
            except (OSError, subprocess.SubprocessError) as exc:
                failures.append((root.name, exc))
        if failures:
            message = "could not remove worktrees: " + ", ".join(name for name, _ in failures)
            if completed:
                raise RuntimeError(message) from failures[0][1]
            # Even a broken pipe or closed stderr must preserve the first failure.
            if sys.stderr is not None:
                with suppress(OSError, ValueError):
                    print(message, file=sys.stderr)


def workspace_patterns(go, root, env, timeout, workspace):
    if not workspace:
        return env, manifest()["profile"]["workspacePatterns"]
    env = dict(env, **scale.profile(root))
    if env["GOWORK"] == "off":
        raise ValueError("workspace fixture has no go.work")
    data = scale.run(go, "work", "edit", "-json", cwd=root, env=env, timeout=timeout)
    modules = [(root / module["DiskPath"]).resolve() for module in json.loads(data)["Use"]]
    if not modules or any(not module.is_relative_to(root) for module in modules):
        raise ValueError("workspace fixture selected a module outside its worktree")
    return env, [str(module / "...") for module in modules]


def checkout_frozen_repository(repository, revision, remote, env):
    repository.mkdir()
    scale.git(repository, "init", "--quiet", env=env)
    scale.git(repository, "fetch", "--quiet", "--depth=1", remote, revision, env=env)
    scale.git(repository, "checkout", "--quiet", "--detach", "FETCH_HEAD", env=env)
    if scale.git(repository, "rev-parse", "HEAD", env=env) != revision:
        raise ValueError("prepared repository differs from the frozen revision")


def prepare(args):
    protocol = manifest()
    fixture = protocol["corpora"][args.corpus]
    prepared = args.prepared
    prepared.mkdir(parents=True)
    workspace = fixture.get("workspace", False)
    analysis_target = getattr(args, "analysis_target", None)
    env = environment(prepared, args.go, prepared, offline=workspace, analysis_target=analysis_target)
    repository = prepared / "repository"
    if "files" in fixture:
        if workspace:
            timestamp = "2026-01-01T00:00:00Z"
            env.update(GIT_AUTHOR_DATE=timestamp, GIT_COMMITTER_DATE=timestamp, GIT_DEFAULT_HASH="sha1")
            (prepared / "modcache").mkdir()
        create_small(repository, fixture, env)
        revision = scale.git(repository, "rev-parse", "HEAD", env=env)
    else:
        revision = fixture["revision"]
        remote = str(args.source.resolve()) if args.source else fixture["repository"]
        checkout_frozen_repository(repository, revision, remote, env)
    def prepare_exports(root):
        selected_env, pattern = workspace_patterns(args.go, root, env, args.timeout, workspace)
        scale.run(args.go, "list", "-deps", "-export", *pattern, cwd=root, env=selected_env, timeout=args.timeout)
        if args.index_tests:
            scale.run(args.go, "list", "-deps", "-test", "-export", *pattern,
                      cwd=root, env=selected_env, timeout=args.timeout)

    if not workspace:
        scale.run(args.go, "mod", "download", cwd=repository, env=env, timeout=args.timeout)
    prepare_exports(repository)
    for number in range(1, protocol["comparison"]["initialWorktrees"] + 1):
        add_worktree(repository, prepared / f"w{number:02}", revision, env)
    for name, mutations in fixture["variants"].items():
        root = prepared / name
        add_worktree(repository, root, revision, env)
        for mutation in mutations:
            replace(root, mutation)
        prepare_exports(root)
    result = {"corpus": args.corpus, "revision": revision, "manifestSHA256": scale.digest(MANIFEST)}
    if protocol.get("qualification", {}).get("backendManifest"):
        result["goExecutableSHA256"] = scale.digest(args.go)
    if analysis_target:
        result["analysisTarget"] = analysis_target
    scale.dump(prepared / "fixture.json", result)


def verify_prepared(prepared, corpus, analysis_target=None, *, go=None):
    protocol = manifest()
    info = json.loads((prepared / "fixture.json").read_text(encoding="utf-8"))
    fixture = protocol["corpora"][corpus]
    if (info["corpus"] != corpus or info["manifestSHA256"] != scale.digest(MANIFEST)
            or info.get("analysisTarget") != analysis_target
            or ("revision" in fixture and fixture["revision"] != info["revision"])):
        raise ValueError("prepared fixture differs from the protocol")
    if protocol.get("qualification", {}).get("backendManifest") and (
        go is None or info.get("goExecutableSHA256") != scale.digest(go)
    ):
        raise ValueError("prepared fixture used a different Go executable")
    initial = protocol["comparison"]["initialWorktrees"]
    cases = {f"w{number:02}": [] for number in range(1, initial + 1)}
    cases.update(fixture["variants"])
    git_env = dict(os.environ, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
    for name, mutations in cases.items():
        root = prepared / name
        revision = scale.git(root, "rev-parse", "HEAD", env=git_env)
        status = scale.git(root, "status", "--porcelain", "--untracked-files=all", "--ignored=matching", env=git_env)
        expected = {mutation["file"] for mutation in mutations}
        if revision != info["revision"] or {line.strip() for line in status.splitlines()} != {
                "M " + relative for relative in expected}:
            raise ValueError("prepared worktree has unexpected changes")
        for relative in expected:
            original = subprocess.check_output(["git", "-C", str(root), "show", f"HEAD:{relative}"], env=git_env)
            for mutation in mutations:
                if mutation["file"] == relative:
                    original = original.replace(mutation["old"].encode(), mutation["new"].encode(), 1)
            if original != (root / relative).read_bytes():
                raise ValueError("prepared mutation differs from the frozen bytes")
    return info


def source_files(go, root, env, tags, timeout, tests=False, workspace=False):
    # Discovery is oracle setup. It does not warm a measured arm's build cache.
    env, patterns = workspace_patterns(go, root, env, timeout, workspace)
    vendor = env.get("GOFLAGS") == "-mod=vendor"
    flags = ["-deps", "-json=Dir,DepOnly,GoFiles,TestGoFiles,XTestGoFiles"] if vendor else ["-json=Dir,GoFiles,TestGoFiles,XTestGoFiles"]
    output = scale.run(go, "list", *flags, "-tags=" + ",".join(tags), *patterns, cwd=root, env=env, timeout=timeout)
    decoder = json.JSONDecoder()
    files = set()
    while output:
        package, consumed = decoder.raw_decode(output)
        output = output[consumed:].lstrip()
        directory = Path(package["Dir"])
        if vendor and package.get("DepOnly") and not directory.is_relative_to(root / "vendor"):
            continue
        relative = directory.relative_to(root)
        fields = ("GoFiles", "TestGoFiles", "XTestGoFiles") if tests else ("GoFiles",)
        for field in fields:
            files.update((relative / name).as_posix() for name in package.get(field, []))
    if not files:
        raise ValueError("empty workspace scope")
    return files


def query_point(root, query):
    source = (root / query["file"]).read_bytes()
    anchor, token = (query[key].encode() for key in ("anchor", "token"))
    if source.count(anchor) != 1 or anchor.count(token) != 1:
        raise ValueError("query anchor and token must resolve uniquely")
    offset = source.index(anchor) + anchor.index(token)
    prior = source[:offset]
    current = prior.rsplit(b"\n", 1)[-1].decode("utf-8")
    return offset, {"line": prior.count(b"\n"), "character": len(current.encode("utf-16-le")) // 2}


def checked_position(value, lines):
    line, column = value["line"], value["character"]
    if type(line) is not int or type(column) is not int or not 0 <= line < len(lines) or column < 0:
        raise ValueError("range outside source")
    encoded = lines[line].encode("utf-16-le")
    if column * 2 > len(encoded):
        raise ValueError("column outside source")
    return line, column


def location_path(item):
    uri = urlsplit(item.get("targetUri") or item["uri"])
    if uri.scheme != "file" or uri.netloc or uri.query or uri.fragment:
        raise ValueError("nonlocal semantic location")
    path = Path(url2pathname(uri.path))
    if not path.is_absolute() or ".." in path.parts:
        raise ValueError("noncanonical semantic location")
    return path


def project_native_references(root, items, include_tests=False):
    # Native gopls can include workspace tests even in the saved-file profile.
    # Only known physical test files in this checkout are outside our scope.
    kept = []
    excluded = 0
    for item in items or ():
        path = location_path(item)
        if (not include_tests and path.is_relative_to(root) and path.name.endswith("_test.go")
                and path.resolve(strict=True) == path):
            excluded += 1
        else:
            kept.append(item)
    return kept, excluded


def normalize(root, selected, items):
    if not isinstance(items, list) or not items:
        raise ValueError("missing required semantic answer")
    spans = set()
    for item in items:
        # Native definition may produce a LocationLink. Use its symbol span.
        path = location_path(item)
        try:
            relative = path.relative_to(root).as_posix()
        except ValueError:
            raise ValueError("semantic location belongs to a foreign checkout") from None
        if relative not in selected or (root / relative).resolve() != path:
            raise ValueError("semantic location outside selected source")
        interval = item.get("targetSelectionRange") or item["range"]
        lines = path.read_text(encoding="utf-8").split("\n")
        start = checked_position(interval["start"], lines)
        end = checked_position(interval["end"], lines)
        if start >= end:
            raise ValueError("invalid symbol span")
        spans.add((relative, *start, *end))
    return [list(span) for span in sorted(spans)]


class Native:
    def __init__(self, peer, root, tags, include_tests=False, workspace=False, *, managed_profile=False):
        self.peer = peer
        self.root = root
        self.tags = tags
        self.include_tests = include_tests
        self.env = scale.profile(root) if workspace else None
        self.managed_profile = managed_profile

    def initialize(self):
        if self.managed_profile:
            # The broker owns the registered environment and build flags.
            return self.peer.initialize(self.root)
        return self.peer.initialize(self.root, env=self.env, options={"buildFlags": ["-tags=" + ",".join(self.tags)]})

    def query(self, query, point):
        source = (self.root / query["file"]).as_uri()
        params = {"textDocument": {"uri": source}, "position": point}
        started = time.monotonic_ns()
        definition = self.peer.call("textDocument/definition", params)
        definition_ms = scale_worktrees.ms(started)
        if isinstance(definition, dict):
            definition = [definition]
        started = time.monotonic_ns()
        references = self.peer.call("textDocument/references", dict(
            params, context={"includeDeclaration": query["includeDeclaration"]}))
        return {"definition": definition, "references": references, "native": True,
                "includeTests": self.include_tests,
                "operationMs": {"definition": definition_ms, "references": scale_worktrees.ms(started)}}


def project_answer(root, answer):
    if not answer.get("native"):
        return answer
    references, excluded = project_native_references(root, answer["references"], answer.get("includeTests", False))
    projected = {"definition": answer["definition"], "references": references,
                 "excludedNativeReferences": excluded}
    if "operationMs" in answer:
        projected["operationMs"] = answer["operationMs"]
    return projected


def comparable(root, selected, answer):
    scoped = project_answer(root, answer)
    return {op: normalize(root, selected, scoped[op]) for op in OPERATIONS}


def verify(root, selected, answer, expected):
    result = comparable(root, selected, answer)
    for op in OPERATIONS:
        if result[op] != expected[op]:
            raise ValueError(f"{op} differs from the independent oracle")
    return result


def as_location(root, span):
    path, line, column, end_line, end_column = span
    if PurePosixPath(path).is_absolute() or ".." in PurePosixPath(path).parts:
        raise ValueError("invalid logical file identity")
    return {"uri": (root / path).as_uri(), "range": {
        "start": {"line": line, "character": column},
        "end": {"line": end_line, "character": end_column}}}


@contextmanager
def oracle(args, env, root, tags, workspace=False):
    with scale.lsp(args, env, root, "independent", root, None) as peer:
        native = Native(peer, root, tags, args.index_tests, workspace)
        native.initialize()
        yield native


def oracle_answers(args, env, root, queries, tags, extra_files=(), workspace=False):
    selected = source_files(args.go, root, env, tags, args.timeout, args.index_tests, workspace) | set(extra_files)
    with oracle(args, env, root, tags, workspace) as native:
        answers = [comparable(root, selected, native.query(query, query_point(root, query)[1])) for query in queries]
    return selected, answers


def reject(action):
    try:
        action()
    except ValueError:
        return
    raise ValueError("negative correctness control was accepted")


def negative_verifier_controls(root, selected, answer, foreign):
    native = {op: [as_location(root, span) for span in answer[op]] for op in OPERATIONS}
    verify(root, selected, native, answer)
    foreign_answer = dict(native, definition=[as_location(foreign, answer["definition"][0])])
    reject(lambda: verify(root, selected, foreign_answer, answer))
    incomplete = dict(native, references=native["references"][:-1])
    reject(lambda: verify(root, selected, incomplete, answer))


def validate_tools(args, exact, expected=None, *, env=None):
    protocol = manifest()
    qualification = protocol.get("qualification", {})
    backend_pin = qualification.get("backendManifest")
    pinned_version = qualification.get("goVersion")
    if expected is not None and pinned_version and expected.get("goVersion") != pinned_version:
        raise ValueError("oracle Go version differs from the qualification")
    expected = expected or {
        "goVersion": pinned_version or protocol["toolchain"]["version"],
        "goExecutableSHA256": protocol["toolchain"]["executableSHA256"],
        "backendExecutableSHA256": protocol["gopls"]["executableSHA256"],
    }
    if pinned_version:
        env = dict(os.environ if env is None else env, GOTOOLCHAIN="local", GOENV="off")
    go_version = scale.run(args.go, "version", env=env).split()[2]
    if go_version != expected["goVersion"]:
        raise ValueError("Go version differs from the frozen protocol")
    tools = {"goVersion": go_version, "goExecutableSHA256": scale.digest(args.go)}
    if args.backend:
        tools["backendExecutableSHA256"] = scale.digest(args.backend)
        if backend_pin:
            path = getattr(args, "manifest", None) or args.backend.with_name(args.backend.name + ".manifest.json")
            data = path.read_bytes()
            sidecar = json.loads(data)
            if (sidecar.get("format") != 1
                    or sidecar.get("binarySHA256") != tools["backendExecutableSHA256"]
                    or any(sidecar.get(key) != value for key, value in backend_pin.items())):
                raise ValueError("gopls executable or build manifest differs from the qualification")
            if pinned_version and sidecar.get("goVersion", "").split()[2:3] != [pinned_version]:
                raise ValueError("gopls build used a different Go version from the qualification")
            tools["backendManifestSHA256"] = hashlib.sha256(data).hexdigest()
    if exact and tools != expected:
        raise ValueError("Go or gopls executable differs from the frozen protocol")
    return tools


def precompute(args, run):
    fixture = query_fixture(args.corpus, args.layout_study)
    env = environment(run, args.go, args.prepared, analysis_target=getattr(args, "analysis_target", None))
    result = {}
    for variant in fixture["variants"]:
        root = args.prepared / variant
        selected, answers = oracle_answers(args, env, root, fixture["queries"], (), workspace=fixture.get("workspace", False))
        result[variant] = {"selected": sorted(selected), "answers": answers}
        negative_verifier_controls(root, selected, answers[0], args.prepared / "w01")
    return result


def campaign_environment(go, spec, work, timeout):
    target, mode, cgo = spec["target"], spec["moduleMode"], spec["cgo"]
    if target not in ANALYSIS_TARGETS or mode not in ("readonly", "vendor") or type(cgo) is not bool:
        raise ValueError("unsupported campaign build profile")
    repeats = spec.get("warmRepeats", 0)
    if type(repeats) is not int or not 0 <= repeats <= 20:
        raise ValueError("campaign warm repeats must be between zero and twenty")
    goos, goarch = target.split("/")
    module_cache = Path(spec["moduleCache"]).resolve(strict=True)
    env = scale.environment(work, go, offline=True)
    env.update(GOOS=goos, GOARCH=goarch, GOFLAGS="-mod=" + mode, CGO_ENABLED=str(int(cgo)),
               GOMODCACHE=str(module_cache))
    compiler = spec.get("compilerEnvironment", {})
    allowed = {"CC", "CXX", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS", "PKG_CONFIG",
               "GOAMD64", "GOARM64", "GOARM"}
    if not compiler.keys() <= allowed or not all(isinstance(value, str) for value in compiler.values()):
        raise ValueError("unsupported campaign compiler setting")
    if proof := spec.get("compiler"):
        executable = Path(compiler["CC"])
        if (not cgo or not executable.is_absolute() or scale.digest(executable) != proof["sha256"]
                or any(compiler.get(name) != value for name, value in proof["flags"].items())):
            raise ValueError("the native C compiler or flags differ from the prepared profile")
        if sysroot := proof.get("sysroot"):
            settings = Path(sysroot["settings"])
            if not settings.is_absolute() or scale.digest(settings) != sysroot["sha256"]:
                raise ValueError("the native macOS SDK differs from the prepared profile")
    env.update(compiler)
    Path(env["HOME"]).mkdir()
    sdk = Path(scale.run(go, "env", "GOROOT", env=env, timeout=timeout))
    return env, {"sdk": sdk, "modcache": module_cache}


def campaign_scope(section, env, build_cache):
    roots = {identity: Path(path).resolve(strict=True) for identity, path in section["roots"].items()}
    return roots, dict(env, GOWORK=section["workspace"], GOCACHE=str(build_cache)), section["patterns"]


def verify_mirror(argv):
    import oracle_test_scope

    parser = argparse.ArgumentParser(description="Verify an owned test-excluded native oracle mirror")
    parser.add_argument("--scope", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    go = scale.resolve_go(scale.absolute_program(args.go))
    spec = json.loads(args.scope.read_text(encoding="utf-8"))
    with tempfile.TemporaryDirectory(prefix="si-mirror-proof-", ignore_cleanup_errors=True) as scratch:
        work = Path(scratch)
        env, fixed = campaign_environment(go, spec, work, args.timeout)
        original = campaign_scope(spec["original"], env, work / "original-build")
        mirror = campaign_scope(spec["mirror"], env, work / "mirror-build")
        try:
            proof = oracle_test_scope.verify(go, original, mirror, fixed, spec["tags"], args.timeout)
        except oracle_test_scope.TestScopeBlocked as error:
            scale.dump(args.output, {"status": "BLOCKED", "reason": str(error)})
            return 1
    scale.dump(args.output, {"status": "PASS", "goExecutableSHA256": scale.digest(go), **proof})
    return 0


@contextmanager
def oracle_session(args, env, root, work, trace, options):
    # A slow initialization may leave the server alive during cleanup.
    # On macOS killpg can then fail, masking the original RPC deadline.
    timeout = None
    try:
        with scale.lsp(args, env, root, "independent", work, trace.tree, profile_env={}) as peer:
            try:
                trace.call("initialize", peer.initialize, root, options=options)
            except TimeoutError as error:
                timeout = error
                raise
            yield peer
    except (OSError, RuntimeError, subprocess.SubprocessError) as error:
        if timeout is None:
            raise
        reason = f"independent gopls initialization hit the {args.timeout} s protocol deadline"
        if error is not timeout:
            reason += f". Shutdown also failed ({type(error).__name__})"
        raise ValueError(reason) from error


def capture_campaign_oracle(args, spec, prepared, queries, go, work):
    import acceptance_guard
    import acceptance_navigation
    import acceptance_runtime
    import oracle_test_scope

    tools = acceptance_navigation.native_tools(go, args.backend, args.backend_manifest)
    env, fixed = campaign_environment(go, spec, work, args.timeout)
    original = campaign_scope(spec["original"], env, work / "original-build")
    root = original[0]["checkout"]
    repository = (prepared / "repository").resolve(strict=True)
    if not root.is_relative_to(repository) or type(spec["indexTests"]) is not bool:
        raise ValueError("oracle requires an owned source root and explicit test scope")
    prefix = root.relative_to(repository)
    for query in queries:
        query["file"] = Path(query["file"]).relative_to(prefix).as_posix()
    proof = None
    selected = original
    if not spec["indexTests"]:
        selected = campaign_scope(spec["mirror"], env, work / "mirror-build")
    roots, oracle_env, patterns = selected
    scope = oracle_test_scope.Scope(roots, fixed)
    build_options = {"buildFlags": ["-tags=" + ",".join(spec["tags"])],
                     "directoryFilters": spec.get("directoryFilters", [])}
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    verify_prepared_checkout(repository, source, env)
    native_catalog = None
    with ExitStack() as stack:
        observed = {"source": stack.enter_context(acceptance_guard.read_only_checkout(repository))}
        if spec.get("captureNativeCatalog"):
            if spec.get("mcpTools"):
                raise ValueError("native catalog preflight requires the default private-backend tool settings")
            native_catalog = acceptance_navigation.native_mcp_catalog(args, original[1], root)
        if not spec["indexTests"]:
            observed["mirror"] = stack.enter_context(acceptance_guard.read_only_checkout(roots["checkout"]))
            proof = oracle_test_scope.verify(go, original, selected, fixed, spec["tags"], args.timeout)
        packages = oracle_test_scope.graph(go, roots["checkout"], oracle_env, patterns, spec["tags"], args.timeout,
                                           tests=spec["indexTests"])
        files = scope.selected_sources(packages, spec["indexTests"])
        embeds = oracle_test_scope.embedded_inputs(scope, packages, spec.get("embedFiles", {}))
        membership = oracle_test_scope.package_membership(scope, packages, spec.get("packageMembership", {}))
        measured_env = dict(oracle_env, GOCACHE=str(work / "measured-build"))
        calibration = {}
        if getattr(args, "calibrate", False):
            system = acceptance_runtime.observed_system(go, repository, reference=True)
            before = acceptance_runtime.reference_start(getattr(args, "max_reference_load1", None), args.timeout, "calibration")
            calibration = {"system": system, "cacheStates": acceptance_runtime.CACHE_STATES, "loadBefore": before}
        with (acceptance_runtime.Trace() as trace,
              oracle_session(args, measured_env, roots["checkout"], work, trace, build_options) as peer):

            def navigation():
                return {query["id"]: acceptance_navigation.query(peer, roots["checkout"], query, scope, files, trace)
                        for query in queries}

            answers = navigation()
            acceptance_navigation.verify_definition_files(spec.get("definitionFiles", {}), answers)
            acceptance_navigation.repeat_navigation(spec.get("warmRepeats", 0), trace, answers, navigation)
        if calibration:
            calibration["loadAfter"] = os.getloadavg()
    runtime = trace.record()
    measured = (acceptance_runtime.navigation_metrics(runtime, answers, spec.get("warmRepeats", 0)) if calibration
                else acceptance_runtime.metrics(runtime, answers))
    return {"status": "PASS", "tools": tools, "analysisTarget": spec["target"], "indexTests": spec["indexTests"],
            "testExcludedProof": proof, "checkouts": observed, "packages": len(packages),
            "selectedGoFiles": len(files), "answers": answers, "nativeToolCatalog": native_catalog, "embeddedInputs": embeds,
            "packageMembership": membership, "runtime": runtime, "metrics": measured,
            "calibration": calibration or None}


def verify_prepared_checkout(repository, source, environment):
    if scale.git(repository, "rev-parse", "HEAD", env=environment) != source["revision"]:
        raise ValueError("prepared checkout differs from the pinned revision")
    status = set(scale.git(repository, "status", "--porcelain", "--untracked-files=all", "--ignored=matching",
                           env=environment).splitlines())
    patch_files = source.get("sourcePatchFiles", {})
    expected = {f"M  {file}" for file in patch_files}
    if checksum := source.get("workspaceChecksumSHA256"):
        checksum_status = status & {"!! go.work.sum", "?? go.work.sum"}
        if len(checksum_status) != 1:
            raise ValueError("prepared checkout differs from the pinned source and fixture inputs")
        expected.update(checksum_status)
        patch_files = patch_files | {"go.work.sum": checksum}
    if status != expected:
        raise ValueError("prepared checkout differs from the pinned source and fixture inputs")
    for file, digest in patch_files.items():
        target = repository / file
        if not target.is_file() or target.resolve(strict=True) != target or scale.digest(target) != digest:
            raise ValueError("prepared checkout differs from the pinned source and fixture inputs")


def acceptance_source_blobs(fixture):
    blobs = {item["path"]: item["gitBlob"] for item in fixture["licenseFiles"]}
    blobs["go.mod"] = fixture["rootModule"]["gitBlob"]
    if "committedWorkspace" in fixture:
        blobs["go.work"] = fixture["committedWorkspace"]["gitBlob"]
    return blobs


def verify_campaign_source(source, fixture, source_digest, queries):
    checksum = fixture.get("workspaceChecksumFile", {}).get("sha256")
    if (source["corpus"] != fixture["id"] or source["revision"] != fixture["revision"]
            or source["sourceManifestSHA256"] != source_digest
            or source["queryCatalogSHA256"] != scale.manifest_entry_digest(ACCEPTANCE_QUERIES, fixture["id"])
            or source["gitBlobs"] != acceptance_source_blobs(fixture)
            or any(type(source.get(key)) is not int or source[key] != count for key, count in fixture["sourceCounts"].items())
            or source.get("workspaceChecksumSHA256") != checksum
            or source.get("sourcePatchFiles", {}) != fixture.get("sourcePatch", {}).get("files", {})
            or source.get("patches", []) != acceptance_verdict.fixture_input_digests(fixture)):
        raise ValueError("prepared source record differs from the pinned revision, manifests, or fixture inputs")
    points = source["queryPoints"]
    if not isinstance(points, dict) or points.keys() != {query["id"] for query in queries}:
        raise ValueError("prepared source record lacks the pinned query anchors")
    for query in queries:
        point = points[query["id"]]
        if point["file"] != query["file"] or any(type(value) is not int or value < 0 for value in (
                point["byteOffset"], point["position"]["line"], point["position"]["character"])):
            raise ValueError(f"prepared source record has an invalid query anchor: {query['id']}")


def read_campaign_queries(prepared, names):
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    catalog = json.loads(ACCEPTANCE_QUERIES.read_text(encoding="utf-8"))["corpora"]
    fixtures = {fixture["id"]: fixture for fixture in json.loads(ACCEPTANCE_SOURCES.read_text(encoding="utf-8"))["corpora"]}
    queries = catalog[source["corpus"]]["queries"]
    source_digest = scale.manifest_entry_digest(ACCEPTANCE_SOURCES, source["corpus"])
    verify_campaign_source(source, fixtures[source["corpus"]], source_digest, queries)
    specifications = {q["id"]: q for q in queries}
    if not names or not set(names) <= specifications.keys() or len(set(names)) != len(names):
        raise ValueError("missing, unknown, or repeated campaign query")
    # An exported GIT_DIR or GIT_WORK_TREE would point Git at another repository.
    git_env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    git_env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
    if scale.git(prepared / "repository", "rev-parse", "HEAD", env=git_env) != source["revision"]:
        raise ValueError("prepared repository is no longer at its recorded revision")
    return source, [specifications[name] for name in names]


def campaign_oracle(argv):
    import acceptance_verdict

    parser = argparse.ArgumentParser(description="Capture direct private-gopls navigation for a campaign profile")
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--scope", type=Path, required=True)
    parser.add_argument("--query", action="append", required=True, help="expected query identifier in this profile")
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--timeout", type=int, default=600)
    parser.add_argument("--calibrate", action="store_true", help="record reference host and cache observations for a frozen budget")
    parser.add_argument("--max-reference-load1", type=float, help="starting load limit after preparation for calibration")
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    if args.max_reference_load1 is not None and (not args.calibrate or not acceptance_verdict.metric(args.max_reference_load1)):
        parser.error("--max-reference-load1 requires calibration and a nonnegative, finite load limit")
    go = scale.resolve_go(scale.absolute_program(args.go))
    prepared = args.prepared.resolve(strict=True)
    source, queries = read_campaign_queries(prepared, args.query)
    spec = json.loads(args.scope.read_text(encoding="utf-8"))
    with tempfile.TemporaryDirectory(prefix="si-campaign-oracle-", ignore_cleanup_errors=True) as scratch:
        try:
            result = capture_campaign_oracle(args, spec, prepared, queries, go, Path(scratch).resolve())
        except (EOFError, OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
            result = {"status": "BLOCKED", "reason": str(error)}
    scale.dump(args.output, dict(result, corpus=source["corpus"], sourceRevision=source["revision"],
                                 queryCatalogSHA256=source["queryCatalogSHA256"], scopeSHA256=scale.digest(args.scope),
                                 queries=args.query, recordedAt=datetime.now(timezone.utc).isoformat()))
    return 0 if result["status"] == "PASS" else 1


def allow_workspace_startup(args, corpus, spec):
    """Match the broker startup budget to the cold Grafana semantic check."""
    import acceptance_profiles
    import acceptance_runtime

    if (args.frontend in {"native", "lsp"} and args.max_reference_load1 is None
            and not spec.get("warmRepeats")
            and acceptance_profiles.mac_grafana_workspace(
                corpus, spec.get("profileID"), host=acceptance_runtime.host_target())):
        if args.timeout > 120:
            args.service_initialization_timeout = min(360, args.timeout)
        if args.timeout > 30:
            args.service_request_timeout = min(360, args.timeout)


def replay_service_timeout(args, corpus, spec):
    """Cover one cold cgo build within the existing semantic RPC deadline."""
    if (corpus == "go-ethereum" and spec.get("target") in {"darwin/arm64", "linux/amd64"}
            and spec.get("profileID") in {"native-cgo", "native-cgo-ckzg"} and spec.get("cgo") is True
            and args.frontend in {"hybrid", "lsp", "native"} and not spec.get("warmRepeats")
            and args.max_reference_load1 is None and args.timeout > 30):
        return min(args.timeout, 120)
    return None


def campaign_replay(argv):
    import acceptance_guard
    import acceptance_navigation
    import acceptance_runtime
    import acceptance_verdict
    import oracle_test_scope

    parser = argparse.ArgumentParser(description="Check a broker frontend against a campaign oracle and tool catalog")
    parser.add_argument("--frontend", choices=("indexed", "hybrid", "lsp", "native"), default="indexed")
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--scope", type=Path, required=True)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--broker", type=scale.absolute_program, required=True)
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path, required=True)
    parser.add_argument("--engine", action="store_true",
                        help="serve the broker with its embedded shared engine; --backend then names only the oracle's")
    parser.add_argument("--go", default="go")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--timeout", type=int, default=600)
    parser.add_argument("--max-reference-load1", type=float, help="frozen starting load limit after preparation for a measured replay")
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    if args.max_reference_load1 is not None and not acceptance_verdict.metric(args.max_reference_load1):
        parser.error("--max-reference-load1 must be nonnegative and finite")
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    args.manifest = args.manifest.resolve(strict=True)
    args.extended, args.mode = False, "wall"
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    expected = json.loads(args.oracle.read_text(encoding="utf-8"))
    trace = None
    reference = {}
    try:
        if expected["status"] != "PASS":
            raise ValueError("the independent oracle is not qualified for this cell")
        source, queries = read_campaign_queries(prepared, expected["queries"])
        tools = acceptance_navigation.native_tools(args.go, args.backend, args.manifest)
        if args.engine:
            args.candidate_sha256 = scale.digest(args.broker)
            args.engine_checks = []
        scope_digest = scale.digest(args.scope)
        if (expected["corpus"] != source["corpus"] or expected["sourceRevision"] != source["revision"]
                or expected["queryCatalogSHA256"] != source["queryCatalogSHA256"]
                or expected["scopeSHA256"] != scope_digest or expected["tools"] != tools
                or set(expected["answers"]) != {query["id"] for query in queries}):
            raise ValueError("the independent oracle does not match the candidate input identity")
        spec = json.loads(args.scope.read_text(encoding="utf-8"))
        if expected["analysisTarget"] != spec["target"] or expected["indexTests"] is not spec["indexTests"]:
            raise ValueError("the independent oracle reports a different source profile")
        acceptance_navigation.verify_definition_files(spec.get("definitionFiles", {}), expected["answers"])
        args.service_request_timeout = replay_service_timeout(args, source["corpus"], spec)
        refusal_codes = spec.get(args.frontend + "Refusals", {}) if args.frontend in ("indexed", "hybrid") else {}
        admission = spec.get("indexedAdmission") if args.frontend == "indexed" else None
        refusal_queries = []
        allow_workspace_startup(args, source["corpus"], spec)
        if refusal_codes:
            if args.frontend == "indexed" and refusal_codes.keys() & expected["answers"].keys():
                raise ValueError("a frozen query cannot be both positive and refused in the same profile")
            if args.frontend == "hybrid":
                for name, code in refusal_codes.items():
                    if code == "permission_denied":
                        definition = expected["answers"][name]["definition"]
                        if not definition or any(span[0] not in ("sdk", "modcache") for span in definition):
                            raise ValueError(f"the native dependency refusal needs an out-of-scope oracle target: {name}")
                    elif name in expected["answers"]:
                        raise ValueError("a frozen query cannot be both positive and refused in the same profile")
                queries = [query for query in queries if query["id"] not in refusal_codes]
            _, refusal_queries = read_campaign_queries(prepared, list(refusal_codes))
        native_navigation = args.frontend == "lsp" or args.frontend == "hybrid" and not spec.get("hybridIndexAvailable", True)
        if native_navigation and not spec["indexTests"]:
            raise ValueError("broker native-workspace replay requires the test-inclusive oracle scope")
        if args.frontend == "native" and not expected.get("nativeToolCatalog"):
            raise ValueError("native MCP replay requires the independent native catalog")
        with tempfile.TemporaryDirectory(prefix="si-product-profile-") as scratch:
            work = Path(scratch).resolve()
            env, fixed = campaign_environment(args.go, spec, work, args.timeout)
            roots, env, patterns = campaign_scope(spec["original"], env, work / "build")
            root = roots["checkout"]
            prefix = root.relative_to(repository)
            for query in [*queries, *refusal_queries]:
                query["file"] = Path(query["file"]).relative_to(prefix).as_posix()
            verify_prepared_checkout(repository, source, env)
            try:
                with acceptance_guard.read_only_checkout(repository) as observed:
                    if observed["beforeSHA256"] != expected["checkouts"]["source"]["afterSHA256"]:
                        raise ValueError("source bytes do not match the independent oracle")
                    scope = oracle_test_scope.Scope(roots, fixed)
                    preflight_env = dict(env, GOCACHE=str(work / "scope-build"))
                    packages = oracle_test_scope.graph(args.go, root, preflight_env, patterns, spec["tags"], args.timeout,
                                                       tests=spec["indexTests"])
                    files = scope.selected_sources(packages, spec["indexTests"])
                    embeds = oracle_test_scope.embedded_inputs(scope, packages, spec.get("embedFiles", {}))
                    if embeds != expected.get("embeddedInputs", {}):
                        raise ValueError("selected embedded inputs differ from the independent oracle")
                    membership = oracle_test_scope.package_membership(scope, packages, spec.get("packageMembership", {}))
                    if membership != expected.get("packageMembership", {}):
                        raise ValueError("selected package membership differs from the independent oracle")
                    if args.max_reference_load1 is not None:
                        reference["referenceLoadBefore"] = acceptance_runtime.reference_start(
                            args.max_reference_load1, args.timeout, "candidate")
                    try:
                        with acceptance_runtime.Trace() as trace:
                            answers, catalog, provenance, refusals = acceptance_navigation.product_answers(
                                args, spec, env, scope, files, root, queries, trace, expected.get("nativeToolCatalog"), refusal_queries)
                    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
                        raise acceptance_navigation.CandidateFailure(str(error)) from error
                    finally:
                        if reference:
                            reference["referenceLoadAfter"] = os.getloadavg()
            except acceptance_guard.EvidenceError as error:
                raise acceptance_navigation.CandidateFailure(str(error)) from error
        differences = {name: {"expected": expected["answers"][name], "actual": answer}
                       for name, answer in (answers or {}).items() if answer != expected["answers"][name]}
        if admission:
            refusal_codes = {"profile-admission": admission}
        for name, code in refusal_codes.items():
            wanted = {"outcome": "REFUSED", "errorCode": code, "fallback": False}
            actual = refusals.get(name, {})
            if any(actual.get(key) != value for key, value in wanted.items()):
                differences[name] = {"expected": wanted, "actual": actual}
        check = "tool-catalog" if args.frontend == "native" else "profile-admission" if admission else "navigation"
        result = {"status": "FAIL" if differences else "PASS", "corpus": source["corpus"], "scopeSHA256": scope_digest,
                  "analysisTarget": spec["target"], "candidateSHA256": scale.digest(args.broker),
                  "check": check, "checkout": observed, "embeddedInputs": embeds, "packageMembership": membership,
                  "answers": answers, "refusals": refusals, "differences": differences, "toolCatalog": catalog, "context": provenance}
        if args.engine:
            # Compare the trace with what initialize actually did. A difference
            # from the frozen admission policy already fails the probe above.
            observed_admission = refusals["profile-admission"]["outcome"].lower() if admission else "accepted"
            if not acceptance_navigation.checked_engine(trace.record(), result["candidateSHA256"], observed_admission):
                result.update(status="FAIL", reason="the engine trace disagrees with the broker or observed admission")
    except acceptance_navigation.CandidateFailure as error:
        result = {"status": "FAIL", "reason": str(error)}
    except (OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result = {"status": "BLOCKED", "reason": str(error)}
    if args.engine:
        result["arm"] = acceptance_navigation.ENGINE_ARM
    if getattr(args, "service_initialization_timeout", None):
        result["serviceInitializationTimeoutSeconds"] = args.service_initialization_timeout
    if getattr(args, "service_request_timeout", None):
        result["serviceRequestTimeoutSeconds"] = args.service_request_timeout
    scale.dump(args.output, dict(result, frontend=args.frontend, nativeOracleSHA256=scale.digest(args.oracle),
                                 runtime=trace.record() if trace else None, **reference))
    return 0 if result["status"] == "PASS" else 1


def acceptance_query_points(repository, queries, tracked):
    points = {}
    packages = set()
    positives = 0
    for query in queries:
        path = PurePosixPath(query["file"])
        module = PurePosixPath(query["module"])
        if (path.is_absolute() or module.is_absolute() or ".." in path.parts or ".." in module.parts
                or path.suffix != ".go" or path.as_posix() not in tracked or not path.is_relative_to(module)):
            raise ValueError(f"acceptance anchor does not name tracked source: {query['id']}")
        absolute = repository / path
        if (not absolute.is_relative_to(repository) or absolute.resolve(strict=True) != absolute
                or not (repository / module / "go.mod").is_file()):
            raise ValueError(f"acceptance anchor does not name a physical module file: {query['id']}")
        module_root = repository / module
        for parent in absolute.parents:
            if parent == module_root:
                break
            if (parent / "go.mod").is_file():
                raise ValueError(f"acceptance anchor crosses a nested module: {query['id']}")
        if (not query["id"] or query["id"] in points or not query["operations"]
                or len(set(query["operations"])) != len(query["operations"]) or not set(query["operations"]) <= set(OPERATIONS)
                or type(query["includeDeclaration"]) is not bool
                or query["scope"] not in ("workspace", "dependency", "platform", "test", "vendor-origin")
                or (query["scope"] == "vendor-origin") != path.is_relative_to(module / "vendor")
                or (query["scope"] == "test") != path.name.endswith("_test.go")):
            raise ValueError(f"invalid acceptance query: {query['id']}")
        if "targets" in query:
            targets = query["targets"]
            if (not isinstance(targets, list) or not targets or any(target not in ANALYSIS_TARGETS for target in targets)
                    or len(set(targets)) != len(targets)):
                raise ValueError(f"invalid acceptance query targets: {query['id']}")
        if "profiles" in query:
            profiles = query["profiles"]
            if (not isinstance(profiles, list) or not profiles
                    or any(not isinstance(profile, str) or not profile for profile in profiles)
                    or len(set(profiles)) != len(profiles)):
                raise ValueError(f"invalid acceptance query profiles: {query['id']}")
        try:
            offset, position = query_point(repository, query)
        except ValueError as error:
            raise ValueError(f"invalid acceptance anchor: {query['id']}: {error}") from error
        if query["scope"] != "vendor-origin":
            positives += 1
            packages.add(path.parent)
        points[query["id"]] = {"file": path.as_posix(), "byteOffset": offset, "position": position}
    if positives < 12 or len(packages) < 4:
        raise ValueError("acceptance source requires 12 query points across four packages")
    return points


def fixture_asset(asset, label):
    name = asset["name"]
    if not name or Path(name).name != name:
        raise ValueError(f"invalid {label} asset name")
    content = (ACCEPTANCE_SOURCES.parent / "fixture-inputs" / name).read_bytes()
    if hashlib.sha256(content).hexdigest() != asset["sha256"]:
        raise ValueError(f"{label} differs from its manifest digest")
    return content


def retry_remove_readonly_file(function, path, error):
    # Git for Windows marks loose objects read-only. Clear that attribute
    # only on regular files in the newly owned checkout that rmtree could
    # not unlink. Leave links and other cleanup failures to the caller.
    if function is not os.unlink or not isinstance(error[1], PermissionError):
        raise error[1]
    observed = os.lstat(path)
    if (not stat.S_ISREG(observed.st_mode) or observed.st_mode & stat.S_IWRITE
            or observed.st_file_attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT):
        raise error[1]
    os.chmod(path, stat.S_IWRITE)
    function(path)


def prepare_acceptance_source(argv):
    sources = json.loads(ACCEPTANCE_SOURCES.read_text(encoding="utf-8"))
    corpora = {fixture["id"]: fixture for fixture in sources["corpora"]}
    if sources["format"] != 1 or len(corpora) != len(sources["corpora"]):
        raise ValueError("unsupported or ambiguous acceptance source manifest")
    parser = argparse.ArgumentParser(description="Prepare a pinned acceptance source checkout")
    parser.add_argument("corpus", choices=corpora)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--source", type=Path, help="existing Git repository holding the pinned commit")
    parser.add_argument("--go", default="go")
    args = parser.parse_args(argv)
    go = scale.resolve_go(scale.absolute_program(args.go))
    fixture = corpora[args.corpus]
    wanted = acceptance_source_blobs(fixture)
    prepared = args.prepared.resolve()
    prepared.mkdir(parents=True)
    try:
        env = scale.environment(prepared, go, offline=True)
        Path(env["HOME"]).mkdir()
        repository = prepared / "repository"
        remote = str(args.source.resolve(strict=True)) if args.source else fixture["repository"]
        checkout_frozen_repository(repository, fixture["revision"], remote, env)
        for path, digest in sorted(wanted.items()):
            if scale.git(repository, "rev-parse", "HEAD:" + path, env=env) != digest:
                raise ValueError("source manifest does not match the pinned " + path)
        files = scale.git(repository, "ls-files", "-z", env=env).split("\0")[:-1]
        counts = {"trackedFiles": len(files), "trackedGoFiles": sum(path.endswith(".go") for path in files)}
        if counts != fixture["sourceCounts"]:
            raise ValueError("source manifest does not match the pinned file counts")
        result = {"corpus": args.corpus, "revision": fixture["revision"],
                  "sourceManifestSHA256": scale.manifest_entry_digest(ACCEPTANCE_SOURCES, args.corpus),
                  "gitBlobs": wanted, **counts}
        if checksum := fixture.get("workspaceChecksumFile"):
            if "committedWorkspace" not in fixture or "go.work.sum" in files:
                raise ValueError("workspace checksum input requires a new file beside the committed go.work")
            with (repository / "go.work.sum").open("xb") as target:
                target.write(fixture_asset(checksum, "workspace checksum input"))
            result["workspaceChecksumSHA256"] = checksum["sha256"]
        if patch := fixture.get("sourcePatch"):
            changed = patch["files"]
            if not changed or not changed.keys() <= set(files) or any(Path(file).suffix != ".go" for file in changed):
                raise ValueError("a source fixture patch must modify named tracked Go files")
            content = fixture_asset(patch, "source fixture patch")
            subprocess.run(["git", "-C", repository, "apply", "--index", "-"], input=content, env=env,
                           check=True, timeout=30)
            result["sourcePatchFiles"] = changed
        if patches := acceptance_verdict.fixture_input_digests(fixture):
            result["patches"] = patches
        verify_prepared_checkout(repository, result, env)
        query_catalog = json.loads(ACCEPTANCE_QUERIES.read_text(encoding="utf-8"))
        if query_catalog["format"] != 1 or args.corpus not in query_catalog["corpora"]:
            raise ValueError("missing or unsupported acceptance query catalog")
        queries = query_catalog["corpora"][args.corpus]["queries"]
        result["queryCatalogSHA256"] = scale.manifest_entry_digest(ACCEPTANCE_QUERIES, args.corpus)
        result["queryPoints"] = acceptance_query_points(repository, queries, set(files))
        scale.dump(prepared / "source.json", result)
    except BaseException:
        cleanup = retry_remove_readonly_file if sys.platform == "win32" else None
        shutil.rmtree(prepared, onerror=cleanup)
        raise
    return 0


def report_campaign(argv):
    parser = argparse.ArgumentParser(description="Check required cells against a frozen acceptance plan")
    parser.add_argument("--plan", type=Path, required=True)
    parser.add_argument("--cell", nargs="*", type=Path, default=[])
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args(argv)
    try:
        plan = json.loads(args.plan.read_text(encoding="utf-8"))
        records = [json.loads(path.read_text(encoding="utf-8")) for path in args.cell]
        sources = json.loads(ACCEPTANCE_SOURCES.read_text(encoding="utf-8"))
        verdict = acceptance_verdict.reduce(plan, scale.digest(args.plan), records, sources,
                                            scale.manifest_entry_digests(ACCEPTANCE_SOURCES))
    except (OSError, KeyError, TypeError, ValueError) as error:
        verdict = {"status": "BLOCKED", "reason": str(error)}
    scale.dump(args.output, verdict)
    return 0 if verdict["status"] == "PASS" else 1


def main(argv=None):
    argv = sys.argv[1:] if argv is None else argv
    if argv[:1] == ["verify-mirror"]:
        return verify_mirror(argv[1:])
    if argv[:1] == ["prepare-source"]:
        return prepare_acceptance_source(argv[1:])
    if argv[:1] == ["prepare-profile"]:
        import acceptance_profiles
        return acceptance_profiles.main(argv[1:])
    if argv[:1] == ["campaign-report"]:
        return report_campaign(argv[1:])
    if argv[:1] == ["campaign-oracle"]:
        return campaign_oracle(argv[1:])
    if argv[:1] == ["campaign-replay"]:
        return campaign_replay(argv[1:])
    if argv[:1] == ["campaign-smoke"]:
        import acceptance_smoke
        return acceptance_smoke.main(argv[1:])
    if argv[:1] == ["campaign-cell"]:
        import acceptance_cell
        return acceptance_cell.main(argv[1:])
    if argv[:1] == ["campaign-control"]:
        import acceptance_control
        return acceptance_control.main(argv[1:])
    if argv[:1] == ["campaign-suite"]:
        import acceptance_suite
        return acceptance_suite.main(argv[1:])
    if argv[:1] == ["campaign-host-run"]:
        import acceptance_suite
        return acceptance_suite.host_run(argv[1:])
    if argv[:1] == ["campaign-host-report"]:
        import acceptance_suite
        return acceptance_suite.host_report(argv[1:])
    protocol = manifest()
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("prepare", "oracle"))
    parser.add_argument("corpus", choices=protocol["corpora"])
    parser.add_argument("--go", default="go")
    parser.add_argument("--backend", type=scale.absolute_program)
    parser.add_argument("--backend-manifest", dest="manifest", type=Path)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--analysis-target", choices=ANALYSIS_TARGETS,
                        help="select a target for a separate, target-qualified fixture and oracle")
    parser.add_argument("--source", type=Path, help="local source for the pinned Ptah checkout")
    parser.add_argument("--output", type=Path)
    parser.add_argument("--timeout", type=int, default=600)
    parser.add_argument("--smoke", action="store_true", help="allow an unpinned backend binary for methodology checks")
    parser.add_argument("--layout-study", action="store_true", help="add the fixed frequent-reference probe")
    parser.add_argument("--index-tests", action="store_true",
                        help="retain selected test files and native references in the independent oracle")
    args = parser.parse_args(argv)
    qualification = protocol.get("qualification", {})
    if qualification.get("backendManifest") and (
        args.smoke or args.layout_study or args.index_tests != protocol["profile"]["tests"]
    ):
        parser.error("this qualification requires the frozen test scope, probes, and backend")
    args.prepared = args.prepared.resolve()
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    if args.action == "prepare":
        validate_tools(args, exact=False)
        prepare(args)
        return
    if not args.backend or not args.output:
        parser.error("oracle requires --backend and --output")
    record_tools = qualification.get("recordExecutableDigests", False)
    tools = validate_tools(args, exact=not args.smoke and not record_tools)
    verify_prepared(args.prepared, args.corpus, args.analysis_target, go=args.go)
    with tempfile.TemporaryDirectory(prefix="si-oracle-") as scratch:
        result = precompute(args, Path(scratch))
    output = {"tools": tools, "corpus": args.corpus, "manifestSHA256": scale.digest(MANIFEST),
              "indexTests": args.index_tests, "smoke": args.smoke, "recordedToolQualification": record_tools,
              "variants": result, "layoutProbeSHA256": scale.digest(LAYOUT_PROBE) if args.layout_study else None}
    if args.analysis_target:
        output["analysisTarget"] = args.analysis_target
    scale.dump(args.output, output)


if __name__ == "__main__":
    sys.exit(main())
