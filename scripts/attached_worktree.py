"""Save a pinned edit in a live eleventh editor and verify the buffer and navigation."""

from contextlib import contextmanager
import hashlib
import os
import re
from pathlib import Path
import tempfile
import time

from acceptance_verdict import require
import oracle_test_scope
import scale
import scale_indexed_mcp as benchmark
import scale_shared_index as shared
import scale_worktrees
import shared_index_oracle as oracle


CONTROL = "attached-idle"
EDITS = ("attached-body", "attached-api")
CASES = (CONTROL, *EDITS)
STATES = ("identical", "body", "api")


def changed_file(fixture):
    variants = fixture["variants"]
    paths = {patch["file"] for state in STATES[1:] for patch in variants[state]}
    require(not variants["identical"] and len(paths) == 1, "expected body and API edits in one file")
    path = Path(paths.pop())
    require(not path.is_absolute() and ".." not in path.parts and path.suffix == ".go", "invalid edit path")
    return path


def sources(prepared, fixture):
    path = changed_file(fixture)
    files = {state: prepared / state / path for state in STATES}
    require(all(p.resolve() == p for p in files.values()), "linked edit target")
    data = {s: file.read_bytes() for s, file in files.items()}
    for state in STATES[1:]:
        value = data["identical"]
        for patch in fixture["variants"][state]:
            old = patch["old"].encode()
            require(value.count(old) == 1, "ambiguous edit anchor")
            value = value.replace(old, patch["new"].encode())
        require(value == data[state], "edited bytes differ from the frozen patch")
    require(len(set(data.values())) == 3, "edits must produce three different files")
    return data


def positions(data):
    # Use the same two cursors before and after each save. Each lies on
    # a shared prefix, even when one version inserts a complete line.
    result = []
    for state in STATES[1:]:
        prefix = os.path.commonprefix([data["identical"].decode(), data[state].decode()])
        line = prefix.rsplit("\n", 1)[-1]
        result.append({"line": prefix.count("\n"), "character": len(line.encode("utf-16-le")) // 2})
    return result


def selection(client, path, cursors):
    result = client.peer.call("textDocument/selectionRange", {
        "textDocument": {"uri": path.as_uri()}, "positions": cursors})
    require(isinstance(result, list) and len(result) == len(cursors)
            and all(isinstance(item, dict) and item.get("range") and item.get("parent") for item in result),
            "missing editor selection")
    return scale.semantic_digest(result)


def did_open(client, path, source):
    client.peer.send(method="textDocument/didOpen", params={"textDocument": {
        "uri": path.as_uri(), "version": 1, "languageId": "go", "text": source.decode()}})


def affected_packages(packages, file):
    """Freeze a conservative production reverse-import closure for the API edit."""
    local = {name: info for name, info in packages.items() if not info.get("DepOnly")}
    roots = [name for name, info in local.items() if Path(info["Dir"]).resolve() == file.parent
             and file.name in info.get("GoFiles", ())]
    require(len(roots) == 1, "the frozen file must belong to one selected package")
    closure = set(roots)
    while True:
        importers = {name for name, info in local.items() if closure.intersection(info.get("Imports", ()))}
        if importers <= closure:
            return {"body": roots, "api": sorted(closure)}
        closure.update(importers)


def freeze(args, plan, data):
    """Ask fresh independent gopls processes before starting either measured arm."""
    points = positions(data)
    checks = {}
    for state in STATES:
        root = args.prepared / state
        path = root / plan["file"]
        with tempfile.TemporaryDirectory(dir=args.runtime_parent) as temp:
            runtime = Path(temp).resolve()
            env = oracle.environment(runtime, args.go, runtime)
            if args.workspace:
                env.pop("GOWORK", None)
            shared.seed_caches(args.prepared, runtime)
            if state == "identical":
                build_env, patterns = oracle.workspace_patterns(args.go, root, env, args.timeout, args.workspace)
                graph = oracle_test_scope.graph(args.go, root, build_env, patterns, [], args.timeout)
                plan["affectedPackages"] = affected_packages(graph, path)
            with benchmark.agent(args, env, runtime, shared.INDEPENDENT, root, None) as client:
                client.initialize()
                did_open(client, path, data[state])
                first = selection(client, path, points)
                require(selection(client, path, points) == first, "unstable editor selection")
                checks[state] = first
    return dict(plan, selectionSHA256=checks)


def validate(plan, identity):
    require({k: plan[k] for k in identity} == identity, "different attached edit or oracle")
    checks = plan["selectionSHA256"]
    require(set(checks) == set(STATES) and all(isinstance(v, str) and re.fullmatch(r"[a-f0-9]{64}", v) for v in checks.values())
            and all(checks[state] != checks["identical"] for state in STATES[1:]),
            "the editor probes cannot distinguish a stale document")
    affected = plan["affectedPackages"]
    require(len(affected["body"]) == 1 and affected["body"][0] in affected["api"]
            and affected["api"] == sorted(set(affected["api"])), "invalid package closure")


def prepare(args, fixture, expected, info):
    data = sources(args.prepared, fixture)
    identity = {"format": 1, "fixture": info, "tools": expected["tools"], "oracleSHA256": scale.digest(args.oracle),
                "file": changed_file(fixture).as_posix(), "positions": positions(data),
                "sourceSHA256": {s: hashlib.sha256(b).hexdigest() for s, b in data.items()}}
    if args.freeze_edits:
        result = freeze(args, identity.copy(), data)
        validate(result, identity)
        scale.dump(args.output, result)
        return None
    plan = scale.read_manifest(args.attached_edits)
    validate(plan, identity)
    return Edit(plan, data, fixture, expected["variants"])


@contextmanager
def checkout(prepared, env, revision):
    # Never edit one of the prepared checkouts. The temporary root is
    # a sibling of the ten clients so relative workspace inputs agree.
    repository = prepared / "repository"
    with tempfile.TemporaryDirectory(prefix="w11-", dir=prepared) as parent:
        root = Path(parent)
        oracle.add_worktree(repository, root, revision, env)
        try:
            yield root
        finally:
            scale.git(repository, "worktree", "remove", "--force", str(root), env=env)


class Edit:
    def __init__(self, plan, data, fixture, variants):
        self.plan = plan
        self.data = data
        self.fixture = fixture
        self.variants = variants

    def attach(self, stack, args, env, runtime, arm, tree, root, case):
        path = root / self.plan["file"]
        require(path.resolve() == path and path.read_bytes() == self.data["identical"], "different initial source")
        probes = {s: shared.probes(root, self.fixture, self.variants[s]) for s in STATES}
        client = stack.enter_context(benchmark.agent(args, env, runtime, arm, root, tree))
        handshake, ready = client.initialize()
        did_open(client, path, self.data["identical"])

        def verify(state, start):
            current = selection(client, path, self.plan["positions"])
            require(current == self.plan["selectionSHA256"][state], "stale editor buffer")
            selection_ms = scale_worktrees.ms(start)
            pairs, first = benchmark.initial_queries(client, probes[state], start)
            return {"selectionSHA256": current, "pairs": pairs, "selectionMs": selection_ms,
                    "firstCorrectMs": first, "elapsedMs": scale_worktrees.ms(start)}

        initial = verify("identical", time.monotonic_ns())
        initial.update(initializeMs=handshake, workspaceReadyMs=ready)
        if case == CONTROL:
            return initial, None
        require(case in EDITS, "unexpected attached edit")
        state = case.removeprefix("attached-")
        content = self.data[state]
        uri = path.as_uri()

        def save():
            started = time.monotonic_ns()
            client.peer.send(method="textDocument/didChange", params={
                "textDocument": {"uri": uri, "version": 2}, "contentChanges": [{"text": content.decode()}]})
            path.write_bytes(content)
            client.peer.send(method="textDocument/didSave", params={"textDocument": {"uri": uri}})
            return verify(state, started)

        return initial, save
