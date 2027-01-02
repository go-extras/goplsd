#!/usr/bin/env python3
"""Measure MCP attachment and the steady development mix of #341 steps 1 through 5.

`freeze` computes every expected answer with independent private gopls
sessions before either arm is timed: navigation through LSP, agent tools
through a headless `gopls mcp`, and editor answers by replaying each
worktree's editor timeline at its buffer states. `run` replays the frozen
schedule against one arm, compares every answer offline, and reports the
ledger verdict, routes, topology and the sampled process tree. `attach`
measures a separate fresh broker up to the last verified MCP pair.
`edits` checks saved edits against the frozen package closure.
`boundary` compares a mid-run admission or save with the ten-client control.
`recover` times LSP answers after a restart or one engine interruption.
No oracle work runs while an arm is timed.
"""

import argparse
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
from itertools import groupby
import json
import os
from pathlib import Path
import re
import signal
import statistics
import subprocess
import sys
import tempfile
import threading
import time

import acceptance_guard
import acceptance_navigation
import acceptance_overlays
from acceptance_restart import owned_runtime
import acceptance_runtime
import acceptance_verdict
from darwin_process_tree import DarwinProcessTree
import scale
import scale_request_path as request_path
from scale_indexed_mcp import CONTEXT_META, ERROR_META
from scale_shared_index import ProductTree, seed_caches
import shared_index_oracle as oracle
import steady_admission
import steady_edits
import steady_mix
import steady_recovery

FORMAT = 1
NATIVE = "native"
ENGINE = "shared-engine"
ARMS = (NATIVE, ENGINE)
ROUTES = {NATIVE: ("shared-index", "native-gopls"), ENGINE: ("shared-index", "goplsd-engine")}
NAVIGATION_TOOLS = {"definition": "goplsd_definition", "references": "goplsd_references"}
BATCH_TOOL = "goplsd_index_batch"
TEXT_TOOLS = {"search": "go_search", "diagnostics": "go_diagnostics", "file-context": "go_file_context",
              "package-api": "go_package_api", "symbol-references": "go_symbol_references",
              "rename-proposal": "go_rename_symbol"}
BACKEND_NAMES = frozenset({"gopls", "gopls.exe"})
EDITOR_CAPABILITIES = {
    "window": {"workDoneProgress": True},
    "textDocument": {"synchronization": {"didSave": True},
                     "completion": {"completionItem": {"snippetSupport": False}},
                     "hover": {"contentFormat": ["markdown", "plaintext"]},
                     "definition": {"linkSupport": True}, "diagnostic": {"dynamicRegistration": False}},
}


class Blocked(ValueError):
    """The workload, oracle or arm cannot produce a valid measurement."""


@contextmanager
def measurement_signals():
    """Unwind the CLI's owned sessions on the first stop signal."""
    if os.name != "posix" or threading.current_thread() is not threading.main_thread():
        yield
        return
    requested = None

    def interrupt(number, _frame):
        nonlocal requested
        # A second signal must not interrupt the cleanup of an earlier one.
        if requested is None:
            requested = number
            raise KeyboardInterrupt

    with ExitStack() as handlers:
        for number in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
            handlers.callback(signal.signal, number, signal.signal(number, interrupt))
        try:
            yield
        except KeyboardInterrupt:
            if requested is None:
                raise
        if requested is not None:
            raise Blocked(f"measurement interrupted by {signal.Signals(requested).name}")


def prepare_darwin_cli():
    # Go can raise the soft limit at startup. Lower the hard limit too,
    # only in the standalone driver and its descendants.
    import resource
    limits = resource.getrlimit(resource.RLIMIT_NOFILE)
    capped = tuple(4096 if n == resource.RLIM_INFINITY else min(n, 4096) for n in limits)
    resource.setrlimit(resource.RLIMIT_NOFILE, capped)
    # Background jobs can inherit SIG_IGN from the launching shell.
    if signal.getsignal(signal.SIGINT) == signal.SIG_IGN:
        signal.signal(signal.SIGINT, signal.default_int_handler)


@contextmanager
def descriptor_guard():
    if sys.platform != "darwin":
        yield
        return
    from scale_agent_worktrees_darwin import descriptor_headroom

    def available():
        try:
            return descriptor_headroom()
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            raise Blocked("cannot measure system file-descriptor headroom") from error

    start = available()
    if start < 50_000:
        raise Blocked(f"insufficient system file-descriptor headroom: {start} free, need 50000")
    stop = threading.Event()
    failure = None

    def monitor():
        nonlocal failure
        try:
            while not stop.wait(0.5):
                free = available()
                if free < 40_000 or start - free >= 10_000:
                    raise Blocked(f"system descriptor pressure: {free} free, started with {start}")
        except Blocked as error:
            failure = error
            # Unwind the active oracle or product context, including its clients.
            os.kill(os.getpid(), signal.SIGINT)

    thread = threading.Thread(target=monitor, daemon=True)
    try:
        try:
            thread.start()
            yield
        finally:
            stop.set()
            if thread.ident is not None:
                thread.join()
    except KeyboardInterrupt:
        if failure is None:
            raise
    if failure is not None:
        raise failure


def load(path):
    return json.loads(Path(path).read_text(encoding="utf-8"))


def qualification_manifest(corpus):
    try:
        return oracle.engine_manifest(corpus)
    except ValueError as error:
        raise Blocked(str(error)) from error


def backend_identity(tools):
    return {key: tools[key] for key in ("backendExecutableSHA256", "backendManifestSHA256")}


def check_backend(args, tools):
    """Check outside the measured interval, including after the last client exits."""
    try:
        observed = dict(backendExecutableSHA256=scale.digest(args.backend),
                        backendManifestSHA256=scale.digest(args.manifest))
    except OSError as error:
        raise Blocked("the private backend or its manifest is unavailable") from error
    if observed != backend_identity(tools):
        raise Blocked("the private backend or its manifest differs from the oracle inputs")
    return observed


def freeze_inputs(args, work, workload):
    # The private build is platform specific. Check the recipe here and
    # require the exact measured executables on every subsequent replay.
    corpus = workload["corpus"]
    if load(oracle.MANIFEST) != qualification_manifest(corpus):
        raise Blocked("set GOPLSD_QUALIFICATION_MANIFEST to the steady mix manifest for this corpus")
    prepared = oracle.verify_prepared(args.prepared, corpus, go=args.go)
    # Even "go version" can write local counters. Use the same private home
    # as the oracle from the first SDK probe onward.
    env = run_environment(args, work, workload)
    tools = oracle.validate_tools(args, exact=False, env=env)
    return prepared, env, tools


# Answer normalization ---------------------------------------------------


def spellings(names):
    """Map each placeholder to every spelling a path can take in an answer."""
    pairs = []
    for name, value in names.items():
        for path in {str(value), os.path.realpath(value)}:
            pairs += [(Path(path).as_uri(), name + "-uri"), (path, name), (Path(path).as_posix(), name)]
    return sorted(set(pairs), key=lambda pair: -len(pair[0]))


def normalize_text(text, pairs):
    for value, name in pairs:
        text = text.replace(value, name)
    return text


def search_group(line):
    # Equal displayed names and kinds can occur in two versions of a
    # dependency as well as in two workspace packages. Keep the scope in
    # the key so a dependency cannot trade places with a workspace hit.
    hit = re.fullmatch(r"(\t[^\n]+ \(\w+ in `<(?:root|modcache|goroot)>/)[^`\n]+`\)\n", line)
    return hit[1] if hit else line


def tool_answer(tool, text, pairs):
    """Normalize paths without changing the source lines of a rename proposal."""
    if tool == TEXT_TOOLS["symbol-references"]:
        # Since goplsd.22 the embedded core also names the declaration around
        # each reference. The private oracle does not.
        text = re.sub(r"(?m)^(The reference is located on line .*\n)The reference is .*\n", r"\1", text)
    if tool == TEXT_TOOLS["file-context"]:
        # gopls ranges over a map keyed by file URI. Two calls can happen to
        # agree on the order even when the next call returns a permutation.
        # Keep each declaration block intact and bound to its file and package.
        intro, *blocks = re.split(r"(?m)^Referenced declarations from ", normalize_text(text, pairs))
        files = {}
        for block in blocks:
            heading, _, body = block.partition("\n")
            match = re.fullmatch(r'(.+) \(package "(.+)"\):', heading)
            if (not match or match[1] in files or not body.startswith("```go\n")
                    or not body.endswith("```\n\n")):
                return None
            files[match[1]] = {"package": match[2], "body": body}
        return {"intro": intro, "files": files}
    if tool == TEXT_TOOLS["search"] and text.startswith("Top symbol matches:\n"):
        # gopls breaks score ties by symbol length and name, without a
        # final file ordering. Keep each run of equal names and
        # kinds together. A structured answer also prevents the general
        # line comparator from discarding the ranking of distinct hits.
        lines = normalize_text(text, pairs).splitlines(keepends=True)[1:]
        groups = groupby(lines, key=search_group)
        return {"matches": [sorted(hits) for _, hits in groups]}
    if tool != TEXT_TOOLS["rename-proposal"]:
        return normalize_text(text, pairs)
    # gopls iterates a map of documents. A blank line separates files, while
    # even empty context lines inside hunks have a leading space.
    introduction, _, body = text.partition("\n")
    if not introduction or not body.endswith("\n\n\n"):
        return None
    changes = {}
    for block in body[:-3].split("\n\n"):
        old, _, rest = block.partition("\n")
        new, _, hunks = rest.partition("\n")
        path = normalize_text(old[4:], pairs)
        if (not old.startswith("--- ") or new != "+++ " + old[4:] or not path.startswith("<root>/")
                or path == old[4:] or path in changes
                or not hunks.startswith("@@ -") or "\n-" not in hunks or "\n+" not in hunks):
            return None
        changes[path] = hunks
    return {"introduction": introduction, "edits": changes}


def counted_from_one(expected):
    """Derive the diagnostics of goplsd.23 from the answer of the private oracle.

    The oracle counts lines and columns from zero and can repeat a diagnostic.
    """
    seen, lines = set(), []
    for line in expected["answer"].splitlines(keepends=True):
        position = re.match(r"([0-9]+):([0-9]+)-([0-9]+):([0-9]+)(?=: \[)", line)
        if position:
            line = "{}:{}-{}:{}".format(*(int(field) + 1 for field in position.groups())) + line[position.end():]
            if line in seen:
                continue
            seen.add(line)
        elif line.startswith("File `"):
            seen.clear()
        lines.append(line)
    return dict(expected, answer="".join(lines))


def corrected_rename_headers(diff):
    """Derive the v0.25 new-file coordinates from a pinned v0.24 proposal."""
    # golang/go#81453. The private oracle did not advance its output cursor
    # over unchanged lines between edits in one hunk. It counted context at
    # the edges. The discrepancy carries into every subsequent hunk.
    lines = diff.split("\n")
    delta = joined = previous_end = i = 0
    while i < len(lines):
        header = re.fullmatch(r"@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@", lines[i])
        if not header:
            raise Blocked("malformed frozen rename hunk")
        old, removed, new, added = (int(field or "1") for field in header.groups())
        if old <= previous_end or new != old + delta - joined:
            raise Blocked("unexpected frozen rename coordinates")
        lines[i] = lines[i][:header.start(3)] + str(old + delta) + lines[i][header.end(3):]
        i += 1
        markers = []
        while i < len(lines) and not lines[i].startswith("@@ "):
            line = lines[i]
            i += 1
            if line == r"\ No newline at end of file":
                continue
            if not line or line[0] not in " +-":
                raise Blocked("malformed frozen rename body")
            markers.append(line[0])
        body = "".join(markers)
        if (len(body) - body.count("+") != removed or len(body) - body.count("-") != added
                or "+" not in body or "-" not in body):
            raise Blocked("inconsistent frozen rename counts")
        joined += body.strip(" ").count(" ")
        delta += added - removed
        previous_end = old + removed - 1
    return "\n".join(lines)


def rename_expectations(expected, arm, modules):
    """Adapt only the oracle. The measured proposal still compares exactly."""
    if arm != ENGINE or not modules["github.com/go-extras/golang-tools/gopls"].startswith("v0.25.0-"):
        return expected
    text = expected["text"].copy()
    for key, entry in text.items():
        if key.startswith("rename-proposal:"):
            answer = entry["answer"]
            edits = {path: corrected_rename_headers(diff) for path, diff in answer["edits"].items()}
            text[key] = dict(entry, answer=dict(answer, edits=edits))
    return dict(expected, text=text)


def diagnostic_expectations(expected, arm, modules):
    """Since goplsd.23 the engine counts diagnostics from one, and since
    goplsd.25 it shows no fix without an edit. Its answers must then differ from
    those of the oracle in this way, and only in this way."""
    fork = re.fullmatch(r"v0\.25\.0-goplsd\.([0-9]+)", modules["github.com/go-extras/golang-tools/gopls"])
    if arm != ENGINE or not fork or int(fork[1]) < 23:
        return expected

    def derived(entry):
        entry = counted_from_one(entry)
        return dict(entry, answer=entry["answer"].replace("\nFix:\n\n", "\n")) if int(fork[1]) >= 25 else entry
    return dict(expected, text={key: derived(entry) if key.startswith("diagnostics:") else entry
                                for key, entry in expected["text"].items()})


def compare_mode(first, second):
    """Choose how two oracle answers for the same state must be compared."""
    if first == second:
        return "exact"
    if isinstance(first, str) and isinstance(second, str) and sorted(first.split("\n")) == sorted(second.split("\n")):
        return "lines"
    return None


def comparable(answer, mode):
    return sorted(answer.split("\n")) if mode == "lines" else answer


def matches(expected, answer):
    return comparable(answer, expected["mode"]) == comparable(expected["answer"], expected["mode"])


def contains_other_root(text, others):
    return any(value in text for value, _ in others)


# Agent tools --------------------------------------------------------------


def text_request(workload, event, root):
    """Return (key, tool, arguments) for an agent text tool event."""
    kind = event["kind"]
    if kind == "search":
        return f"search:{event['query']}", "go_search", {"query": workload["search"][event["query"]]}
    if kind == "diagnostics":
        files = [str(root / workload["files"][index]) for index in event["files"]]
        return "diagnostics:" + ",".join(map(str, event["files"])), "go_diagnostics", {"files": files}
    if kind == "file-context":
        return f"file-context:{event['file']}", "go_file_context", {"file": str(root / workload["files"][event["file"]])}
    if kind == "package-api":
        return f"package-api:{event['package']}", "go_package_api", {"packagePaths": [workload["packages"][event["package"]]]}
    if kind == "symbol-references":
        item = workload["symbols"][event["symbol"]]
        return f"symbol-references:{event['symbol']}", "go_symbol_references", {"file": str(root / item["file"]),
                                                                                "symbol": item["symbol"]}
    item = workload["renames"][event["rename"]]
    return f"rename-proposal:{event['rename']}", "go_rename_symbol", {"file": str(root / item["file"]),
                                                                      "symbol": item["symbol"], "new_name": item["newName"]}


def text_keys(workload, frozen, root):
    keys = {}
    for event in frozen["events"]:
        if event["client"] == "agent" and event["kind"] in TEXT_TOOLS:
            key, tool, arguments = text_request(workload, event, root)
            keys.setdefault(key, (tool, arguments))
    return keys


def tool_text(result):
    return "\n".join(block.get("text", "") for block in result.get("content") or () if block.get("type") == "text")


def navigation_arguments(root, query, operation):
    offset, _ = oracle.query_point(root, query)
    arguments = {"uri": (root / query["file"]).as_uri(), "byteOffset": offset}
    if operation == "references":
        arguments["includeDeclaration"] = query.get("includeDeclaration", True)
    return arguments


class SourceLines:
    """Lines of the files an answer may name, read once before timing.

    Reading a checkout file while an arm is timed registers as a client open
    in the Linux snapshot journal and can force a full revalidation (#242),
    so the run reads nothing from the worktrees after setup except the file
    an editor opens.
    """

    def __init__(self, root, relatives):
        self.root = root
        self.lines = {relative: (root / relative).read_bytes().decode("utf-8").split("\n") for relative in relatives}
        self.canonical = {relative: (root / relative).resolve() for relative in relatives}


def check_locations(source, expected, locations):
    """Classify navigation locations against the frozen spans without reading files."""
    if not isinstance(locations, list) or not locations:
        return "incomplete", "the answer has no locations"
    spans = set()
    try:
        for item in locations:
            path = oracle.location_path(item)
            try:
                relative = path.relative_to(source.root).as_posix()
            except ValueError:
                return "cross-worktree", f"a location leaves the worktree: {path.name}"
            if relative not in expected["selected"] or source.canonical.get(relative) != path:
                return "incorrect", f"a location is outside the expected files: {relative}"
            interval = item.get("targetSelectionRange") or item["range"]
            start = oracle.checked_position(interval["start"], source.lines[relative])
            end = oracle.checked_position(interval["end"], source.lines[relative])
            spans.add((relative, *start, *end))
    except (KeyError, TypeError, ValueError) as error:
        return "incorrect", f"an invalid location: {error}"
    observed = [list(span) for span in sorted(spans)]
    return ("correct", None) if observed == expected["spans"] else ("incorrect", "locations differ from the oracle")


def decode_navigation(result):
    """Return (payload, refusal code) from a hybrid navigation result."""
    if result.get("isError"):
        return None, result.get("_meta", {}).get(ERROR_META, {}).get("code", "unknown")
    return result.get("structuredContent") or {}, None


class Agent:
    """Execute agent events on one hybrid MCP connection."""

    def __init__(self, peer, root, workload, expectations, arm, others):
        self.peer, self.root, self.workload, self.arm = peer, root, workload, arm
        self.expectations = expectations
        self.pairs = spellings({"<root>": root, **expectations["placeholders"]})
        self.others = others
        # Offsets and answer files are read here, before the mix is timed.
        self.arguments = {(probe, operation): navigation_arguments(root, query, operation)
                          for probe, query in enumerate(workload["navigation"]) for operation in oracle.OPERATIONS}
        self.source = SourceLines(root, sorted({relative for expected in expectations["navigation"].values()
                                                for relative in expected["selected"]}))

    def navigation(self, probe, operation, result):
        payload, refusal = decode_navigation(result)
        if refusal:
            return "refused", refusal, None
        if payload.get("engine") not in ROUTES[self.arm]:
            return "wrong-route", "unexpected navigation engine for this arm", None
        expected = self.expectations["navigation"][f"{probe}:{operation}"]
        meta = result.get("_meta", {}).get(CONTEXT_META, {})
        if meta.get("fresh") is not True:
            return "stale", "the answer lacks a fresh generation", payload.get("engine")
        outcome, detail = check_locations(self.source, expected, payload.get("locations"))
        return outcome, detail, payload.get("engine")

    def request(self, probe, operation):
        return self.peer.call("tools/call", {"name": NAVIGATION_TOOLS[operation],
                                             "arguments": self.arguments[probe, operation]})

    def single(self, probe, operation):
        started = time.monotonic_ns()
        result = self.request(probe, operation)
        elapsed = (time.monotonic_ns() - started) / 1e6
        return self.navigation(probe, operation, result) + (elapsed,)

    def attach(self, stack, connection):
        """Time the client launch through the second reply, then verify both answers."""
        required = {*NAVIGATION_TOOLS.values(), *TEXT_TOOLS.values()}
        if self.arm == ENGINE and self.workload["indexEligible"]:
            required.add(BATCH_TOOL)
        started = time.monotonic_ns()
        self.peer = stack.enter_context(connection)
        initialized = time.monotonic_ns()
        listed_tools = list_tools(self.peer)
        missing = required - {tool["name"] for tool in listed_tools["tools"]}
        if missing:
            raise Blocked(f"{self.root.name} lacks required tools: {', '.join(sorted(missing))}")
        listed = time.monotonic_ns()
        definition = self.request(0, "definition")
        defined = time.monotonic_ns()
        references = self.request(0, "references")
        finished = time.monotonic_ns()
        profile = dict(self.workload["profile"], hybridIndexAvailable=self.workload["indexEligible"])
        verified = acceptance_navigation.verify_mcp_catalog(listed_tools, profile, "hybrid")
        self.catalog = catalog_signature(verified)
        routes = []
        for operation, reply in (("definition", definition), ("references", references)):
            outcome, detail, route = self.navigation(0, operation, reply)
            if outcome != "correct":
                raise RuntimeError(f"{self.root.name} did not attach with a correct {operation}: {outcome} {detail}")
            routes.append(route)
        return {"initializeMs": (initialized - started) / 1e6, "catalogMs": (listed - initialized) / 1e6,
                "definitionMs": (defined - listed) / 1e6, "referencesMs": (finished - defined) / 1e6,
                "firstCorrectMs": (finished - started) / 1e6, "routes": routes}

    def __call__(self, event):
        kind = event["kind"]
        if kind in ("definition", "references"):
            outcome, detail, route, elapsed = self.single(event["probe"], kind)
            return outcome, detail, [elapsed], [route]
        if kind.endswith("-window"):
            operation = kind.removesuffix("-window")
            requests = [("tools/call", {"name": NAVIGATION_TOOLS[operation], "arguments": self.arguments[probe, operation]})
                        for probe in event["probes"]]
            # call_window keeps IN_FLIGHT requests outstanding on the connection; the
            # server may still serialize them, which the latencies then show.
            replies, overlap = steady_mix.call_window(self.peer, requests, steady_mix.IN_FLIGHT)
            if len(replies) != len(requests):
                return "incomplete", f"received {len(replies)} responses for {len(requests)} requests"
            rows = [self.navigation(probe, operation, result) for probe, (result, _) in zip(event["probes"], replies)]
            failed = [row for row in rows if row[0] != "correct"]
            outcome = failed[0][0] if failed else "correct"
            return outcome, failed[0][1] if failed else None, [ms for _, ms in replies], [row[2] for row in rows], overlap
        if kind == "batch":
            return self.batch(event["probe"])
        key, tool, arguments = text_request(self.workload, event, self.root)
        started = time.monotonic_ns()
        result = self.peer.call("tools/call", {"name": tool, "arguments": arguments})
        samples = [(time.monotonic_ns() - started) / 1e6]
        if result.get("isError"):
            return "refused", result.get("_meta", {}).get(ERROR_META, {}).get("code", "tool-error"), samples, None
        raw = tool_text(result)
        if contains_other_root(raw, self.others):
            return "cross-worktree", "the answer names another worktree", samples, None
        expected = self.expectations["text"][key]
        answer = tool_answer(tool, raw, self.pairs)
        agrees = answer is not None and matches(expected, answer)
        if not agrees:
            return "incorrect", f"{tool} differs from the oracle", samples, None
        return "correct", None, samples, None

    def batch(self, probe):
        """Run one atomic pair, or its two equivalent singles in the baseline."""
        if self.arm == ENGINE and self.workload["indexEligible"]:
            arguments = {"queries": [{"operation": operation, **self.arguments[probe, operation]}
                                     for operation in oracle.OPERATIONS]}
            started = time.monotonic_ns()
            result = self.peer.call("tools/call", {"name": BATCH_TOOL, "arguments": arguments})
            elapsed = (time.monotonic_ns() - started) / 1e6
            payload, refusal = decode_navigation(result)
            if refusal:
                return "refused", refusal, [elapsed], None
            if result.get("_meta", {}).get(CONTEXT_META, {}).get("fresh") is not True:
                return "stale", "the batch lacks a fresh generation", [elapsed], [payload.get("engine")]
            if payload.get("engine") != "shared-index":
                return "wrong-route", "atomic batch did not use the index", [elapsed], None
            results = payload.get("results") or []
            if len(results) != len(oracle.OPERATIONS):
                return "incomplete", "the batch did not answer both operations", [elapsed], None
            for operation, item in zip(oracle.OPERATIONS, results):
                outcome, detail = check_locations(self.source, self.expectations["navigation"][f"{probe}:{operation}"],
                                                  item.get("locations"))
                if outcome != "correct":
                    return outcome, detail, [elapsed], [payload.get("engine")]
            return "correct", None, [elapsed], [payload.get("engine")]
        parts = [self.single(probe, operation) for operation in oracle.OPERATIONS]
        failed = [part for part in parts if part[0] != "correct"]
        total = sum(part[3] for part in parts)
        return (failed[0][0] if failed else "correct"), (failed[0][1] if failed else None), [total], [part[2] for part in parts]


# Editor -------------------------------------------------------------------


def lsp_position(text, offset):
    prior = text[:offset]
    return {"line": prior.count("\n"), "character": len(prior.rsplit("\n", 1)[-1].encode("utf-16-le")) // 2}


def editor_lsp(*args, **kwargs):
    """Keep reading progress requests between keystrokes, including in the oracle."""
    return scale.lsp(*args, **kwargs, editor_peer=acceptance_overlays.EditorPeer)


def initialize_editor(peer, root, options):
    uri = root.as_uri()
    peer.call("initialize", {"processId": os.getpid(), "rootUri": uri,
                             "workspaceFolders": [{"uri": uri, "name": "steady"}],
                             "capabilities": EDITOR_CAPABILITIES,
                             # textDocument/diagnostic needs no opt-in setting in the pinned gopls or goplsd.
                             # An unlimited completion budget keeps deep completion from narrowing under load.
                             "initializationOptions": dict({"verboseWorkDoneProgress": True, "diagnosticsDelay": "0s",
                                                            "completionBudget": "0s"}, **options)})
    peer.send(method="initialized", params={})
    deadline = time.monotonic() + peer.timeout
    while not peer.loaded:
        peer.observe(peer.receive(deadline))


class EditorSession:
    """Drive one editor's buffer through the frozen timeline.

    The same code replays the timeline in the oracle at freeze time and in
    the measured arm, so both see the same buffer state at each event.
    """

    def __init__(self, peer, root, pairs):
        self.peer, self.root, self.pairs = peer, root, pairs
        self.document = None
        self.elapsed_ms = None

    def answer(self, kind, result):
        if kind == "completion":
            items = result.get("items", []) if isinstance(result, dict) else (result or [])
            return canonical_json([[item.get("label"), item.get("kind")] for item in items])
        if kind == "editor-diagnostics":
            items = (result or {}).get("items") or []
            return canonical_json(sorted([[item["range"]["start"]["line"], item["range"]["start"]["character"],
                                           item["range"]["end"]["line"], item["range"]["end"]["character"],
                                           item.get("severity"), item.get("source"), str(item.get("code")),
                                           normalize_text(item.get("message", ""), self.pairs)] for item in items]))
        if kind == "hover":
            contents = (result or {}).get("contents") or {}
            value = contents.get("value", "") if isinstance(contents, dict) else json.dumps(contents)
            return normalize_text(value, self.pairs)
        links = result if isinstance(result, list) else [result] if result else []
        return canonical_json(sorted([normalize_text(item.get("targetUri") or item.get("uri"), self.pairs),
                                      (item.get("targetSelectionRange") or item["range"])["start"]["line"]]
                                     for item in links))

    def step(self, event, repeat=1):
        """Apply one event; return the normalized answers of an answered kind."""
        kind, path = event["kind"], self.root / event["file"]
        uri = path.as_uri()
        if kind == "open":
            base = path.read_bytes().decode("utf-8")
            self.document = {"file": event["file"], "base": base, "text": base, "version": 1}
            self.peer.send(method="textDocument/didOpen", params={"textDocument": {
                "uri": uri, "languageId": "go", "version": 1, "text": base}})
            return None
        document = self.document
        if document is None or document["file"] != event["file"]:
            raise ValueError("the editor event does not match the open buffer")
        if kind in ("change", "discard"):
            if kind == "change":
                if len(document["text"]) != len(document["base"]) + event["offset"]:
                    raise ValueError("the editor buffer is out of step with the timeline")
                document["text"] += event["text"]
            else:
                document["text"] = document["base"]
            document["version"] += 1
            self.peer.send(method="textDocument/didChange", params={
                "textDocument": {"uri": uri, "version": document["version"]},
                "contentChanges": [{"text": document["text"]}]})
            return None
        if kind == "save":
            path.write_bytes(document["text"].encode("utf-8"))
            document["base"] = document["text"]
            self.peer.send(method="textDocument/didSave", params={"textDocument": {"uri": uri}})
            return None
        if kind == "close":
            self.peer.send(method="textDocument/didClose", params={"textDocument": {"uri": uri}})
            self.document = None
            return None
        identifier = {"textDocument": {"uri": uri}}
        if kind == "editor-diagnostics":
            method, params = "textDocument/diagnostic", identifier
        else:
            position = lsp_position(document["text"], len(document["base"]) + event["offset"])
            method = {"completion": "textDocument/completion", "hover": "textDocument/hover",
                      "editor-definition": "textDocument/definition"}[kind]
            params = dict(identifier, position=position)
        answers = []
        for _ in range(repeat):
            started = time.monotonic_ns()
            result = self.peer.call(method, params)
            self.elapsed_ms = (time.monotonic_ns() - started) / 1e6
            answers.append(self.answer(kind, result))
        return answers


def canonical_json(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"))


class Editor:
    """Execute editor events in a measured arm and compare them offline."""

    def __init__(self, session, expectations):
        self.session, self.expectations = session, expectations

    def __call__(self, event):
        answers = self.session.step(event)
        if answers is None:
            return "correct", None, None, None
        samples = [self.session.elapsed_ms]
        expected = self.expectations["editor"][event["id"]]
        if not matches(expected, answers[0]):
            return "incorrect", f"{event['kind']} differs from the oracle", samples, None
        return "correct", None, samples, None


# Workspace --------------------------------------------------------------


def checkouts(prepared, work, count, env, timeout):
    """Clone the prepared repository and add linked worktrees that editor saves may change."""
    repository = work / "repository"
    scale.run("git", "-c", "advice.detachedHead=false", "clone", "-q", "--no-local", str(prepared / "repository"),
              str(repository), env=env, timeout=timeout)
    revision = scale.run("git", "-C", str(repository), "rev-parse", "HEAD", env=env)
    roots = []
    for number in range(count):
        root = work / f"w{number:02d}"
        scale.run("git", "-C", str(repository), "worktree", "add", "-q", "--detach", str(root), revision,
                  env=env, timeout=timeout)
        roots.append(root.resolve())
    return repository.resolve(), roots, revision


def check_sources(workload, root, env):
    """Refuse a checkout whose files differ from the workload's pinned sources."""
    sources = workload.get("sources")
    if sources:
        if scale.run("git", "-C", str(root), "rev-parse", "HEAD", env=env) != sources["revision"]:
            raise Blocked("the checkout is not at the workload's pinned revision")
        for path, blob in sorted(sources["blobs"].items()):
            if scale.run("git", "-C", str(root), "hash-object", "--", path, env=env) != blob:
                raise Blocked(f"{path} differs from the workload's pinned source")
    files = scale.run("git", "-C", str(root), "ls-files", "-z", env=env, timeout=600).split("\0")
    problems = steady_mix.source_problems(workload, [path for path in files if path],
                                          lambda path: (root / path).read_bytes().decode("utf-8"))
    if problems:
        raise Blocked("the workload does not fit the checkout: " + "; ".join(problems[:5]))


ATTACH_EDITS = oracle.ATTACH_EDITS
ATTACH_COUNTS = (1, 5, 10)


def apply_attach_edits(root, corpus, number):
    try:
        oracle.apply_attach_edits(root, corpus, number)
    except ValueError as error:
        raise Blocked(str(error)) from error


def freeze_attach_edits(root, corpus, work):
    """Pin the bytes of every planned edit before either arm runs, leaving the oracle tree clean."""
    markers, new_file, _ = ATTACH_EDITS[corpus]
    sources = {}
    for path, _ in markers:
        if (root / path).resolve() != root / path:
            raise Blocked("a divergence source crosses a symlink")
        sources[path] = (root / path).read_bytes()
    changes = []
    for number in range(1, max(ATTACH_COUNTS) + 1):
        staged = work / f"edits-{number}"
        for path, data in sources.items():
            (staged / path).parent.mkdir(parents=True, exist_ok=True)
            (staged / path).write_bytes(data)
        (staged / new_file).parent.mkdir(parents=True, exist_ok=True)
        apply_attach_edits(staged, corpus, number)
        changes.append({path: scale.digest(staged / path) for path in (*sources, new_file)})
    return changes


def attach_changes(roots, env, corpus, state, *, prepare=False):
    """Check exact tracked and untracked paths, and retain only their content identities."""
    changes = []
    markers, new_file, _ = ATTACH_EDITS[corpus]
    diverged = state == "diverged"
    paths = [name for name, _ in markers] + [new_file] if diverged else []
    wanted = {f"M {path}" for path in paths[:-1]}
    if diverged:
        wanted.add(f"?? {new_file}")
    for number, root in enumerate(roots, 1):
        if prepare and diverged:
            apply_attach_edits(root, corpus, number)
        status = scale.git(root, "status", "--porcelain", "--untracked-files=all", env=env)
        if {line.strip() for line in status.splitlines()} != wanted:
            raise Blocked("unexpected checkout changes in the attachment workload")
        if any((root / path).resolve() != root / path for path in paths):
            raise Blocked("a changed file crosses a symlink")
        changes.append({path: scale.digest(root / path) for path in paths})
    if prepare:
        # Keep files outside the young-file window in both states.
        time.sleep(2.1)
    return changes


def run_environment(args, work, workload, *, cold=False):
    # Even offline, gopls can create cache/lock in GOMODCACHE. Give the
    # oracle and each arm their own copies of both prepared caches.
    work.mkdir(parents=True, exist_ok=True)
    seed_caches(args.prepared, work, build=not cold)
    if cold:
        (work / "gocache").mkdir()
    env = oracle.environment(work, args.go, work)
    # gopls reads its telemetry mode from the private home. An environment
    # variable alone still allows a second gopls process for telemetry.
    if Path(env["HOME"]) != work / "home" or "XDG_CONFIG_HOME" in env:
        raise Blocked("the mix needs an isolated home for telemetry settings")
    scale.run(args.go, "telemetry", "off", cwd=work, env=env, timeout=args.timeout)
    if scale.run(args.go, "telemetry", cwd=work, env=env, timeout=args.timeout) != "off":
        raise Blocked("Go telemetry is still enabled in the mix home")
    profile = workload["profile"]
    env.update(GOOS=profile["goos"], GOARCH=profile["goarch"], CGO_ENABLED="1" if profile["cgo"] else "0",
               GOCACHE=str(work / "gocache"))
    return env


def cache_digest(path, *, allow_empty=False):
    """Use the same path and content manifest on every copy of a cache."""
    if allow_empty and not path.exists():
        return acceptance_guard.manifest_digest({})
    if not path.is_dir():
        raise Blocked(f"missing prepared cache: {path.name}")
    snapshot = acceptance_guard.snapshot_checkout(path)
    if not allow_empty and not snapshot["entries"]:
        raise Blocked(f"empty prepared cache: {path.name}")
    return snapshot["sha256"]


def module_cache_digest(path, corpus):
    # The synthetic fixture has no external modules.
    return cache_digest(path, allow_empty=corpus == "small")


def go_tool_names(cgo):
    return ("compile", "asm", "link", "cgo") if cgo else ("compile", "asm", "link")


def go_tool_digests(args, env):
    """Fingerprint host tools selected by this Go executable, even for a cross-target profile."""
    directory = Path(scale.run(args.go, "env", "GOTOOLDIR", env=env, cwd=env["HOME"], timeout=args.timeout))
    if not directory.is_absolute():
        raise Blocked("the SDK returned an invalid host tool directory")
    digests = {}
    for name in go_tool_names(env["CGO_ENABLED"] == "1"):
        path = directory / (name + ".exe" if os.name == "nt" else name)
        try:
            path = path.resolve(strict=True)
            if not path.is_file():
                raise Blocked(f"expected a regular Go tool: {name}")
            digests[name] = acceptance_guard.hash_file(path, path.stat())
        except (OSError, acceptance_guard.EvidenceError) as error:
            raise Blocked(f"could not fingerprint the Go tool {name}") from error
    return digests


def initial_caches(env, corpus, *, cold=False):
    return {"goBuildSHA256": cache_digest(Path(env["GOCACHE"]), allow_empty=cold),
            "goModuleSHA256": module_cache_digest(Path(env["GOMODCACHE"]), corpus),
            "module": "prepared", "analysis": "fresh", "sqlite": env["GOPLSD_ARTIFACT_STORE"]}


def expected_caches(frozen, cold):
    if cold:
        return dict(frozen, goBuildSHA256=acceptance_guard.manifest_digest({}))
    return frozen


def placeholders(args, env):
    return {"<goroot>": scale.run(str(args.go), "env", "GOROOT", env=env), "<modcache>": env["GOMODCACHE"]}


def profile_environment(workload, root):
    """The oracle's per-root environment, keeping the profile's cgo setting."""
    return dict(scale.profile(root), CGO_ENABLED="1" if workload["profile"]["cgo"] else "0")


def oracle_options(workload, root):
    tags = workload["profile"].get("tags") or []
    return {"env": profile_environment(workload, root), "buildFlags": ["-tags=" + ",".join(tags)]}


@contextmanager
def mcp_peer(command, env, cwd, timeout, tree=None, role="mcp-launcher"):
    with scale.process(command, env, cwd, role, tree) as process:
        peer = scale.Peer(process.stdout.fileno(), process.stdin.fileno(), timeout, lsp=False)
        peer.initialize(cwd)
        yield peer


def list_tools(peer):
    listed = peer.call("tools/list", {})
    if not isinstance(listed, dict) or listed.get("nextCursor") or not isinstance(listed.get("tools"), list):
        raise ValueError("the MCP catalog must be complete in one response")
    names = set()
    for tool in listed["tools"]:
        name = tool.get("name") if isinstance(tool, dict) else None
        if not isinstance(name, str) or not name or name in names:
            raise ValueError("the MCP catalog has a missing or duplicate tool name")
        names.add(name)
    return listed


def catalog_signature(tools):
    """Retain the schema and annotation identities without copying server-supplied prose."""
    result = {}
    for tool in tools:
        hints = tool.get("annotations", {})
        if not isinstance(hints, dict) or "readOnlyHint" in hints and type(hints["readOnlyHint"]) is not bool:
            raise ValueError("invalid MCP catalog annotations")
        schemas = {key: tool.get(key) for key in ("inputSchema", "outputSchema")}
        result[tool["name"]] = {"schemaSHA256": steady_mix.digest(schemas),
                                "annotationsSHA256": steady_mix.digest(hints),
                                "readOnlyHint": hints.get("readOnlyHint")}
    return result


def default_catalog():
    tools = acceptance_guard.native_catalog()
    return catalog_signature([tools[name] for name in acceptance_guard.default_hybrid_tools()])


def hybrid_defaults(arm, modules):
    """Match the seven oracle schemas and the exact annotations for this arm.

    Since goplsd.22 the embedded core also has tools of its own. The captured
    schemas are those of goplsd.28. Runs with the tags before it need the
    driver of their revision.
    """
    root = "github.com/go-extras/golang-tools"
    if not isinstance(modules, dict) or not isinstance(modules.get(root + "/gopls"), str):
        raise Blocked("missing fork tags")
    core = re.fullmatch(r"v0\.(24|25)\.0-goplsd\.([0-9]+)", modules[root + "/gopls"])
    if not core:
        raise Blocked("missing or unsupported fork tags")
    tools = {"24": "v0.51.1", "25": "v0.53.1"}[core[1]]
    if modules.get(root) != f"{tools}-goplsd.{core[2]}":
        raise Blocked("mismatched fork tags")
    defaults = default_catalog()
    if arm == ENGINE and core[1] == "25":
        # The embedded server advertises read-only proposals. The private
        # oracle and native arm still use the captured v0.24 catalog.
        hints = steady_mix.digest({"idempotentHint": False, "readOnlyHint": True})
        for entry in defaults.values():
            entry.update(annotationsSHA256=hints, readOnlyHint=True)
        if 22 <= int(core[2]) < 28:
            raise Blocked("no captured engine catalog for these fork tags")
        if int(core[2]) >= 28:
            for path in (acceptance_guard.ENGINE_CATALOG, acceptance_guard.ENGINE_OVERRIDES):
                defaults.update(catalog_signature(acceptance_guard.native_catalog(path).values()))
    return defaults


def oracle_catalog(peer):
    # The unfiltered private oracle also lists go_vulncheck. It is never called
    # or admitted by the hybrid profile. Only compare the seven default tools.
    expected = default_catalog()
    actual = catalog_signature([tool for tool in list_tools(peer)["tools"] if tool["name"] in expected])
    if actual != expected or not set(TEXT_TOOLS.values()) <= actual.keys():
        raise Blocked("the oracle catalog differs from the frozen default tool contract")
    return actual


# Freeze -------------------------------------------------------------------


def freeze_text(peer, keys, pairs):
    expected = {}
    for key, (tool, arguments) in sorted(keys.items()):
        answers = []
        for _ in range(2):
            result = peer.call("tools/call", {"name": tool, "arguments": arguments})
            if result.get("isError"):
                raise Blocked(f"the oracle refused {key}: {tool_text(result)[:200]}")
            answer = tool_answer(tool, tool_text(result), pairs)
            if answer is None:
                raise Blocked(f"the oracle returned an invalid answer for {key}")
            answers.append(answer)
        mode = compare_mode(*answers)
        if mode is None:
            raise Blocked(f"the oracle answers {key} differently on repeat")
        expected[key] = {"mode": mode, "answer": answers[0]}
    return expected


def freeze_navigation(native, root, workload):
    expected = {}
    for index, query in enumerate(workload["navigation"]):
        _, point = oracle.query_point(root, query)
        answer = oracle.project_answer(root, native.query(query, point))
        for operation in oracle.OPERATIONS:
            locations = answer[operation]
            try:
                selected = sorted({oracle.location_path(item).relative_to(root).as_posix() for item in locations or ()})
                spans = oracle.normalize(root, set(selected), locations)
            except ValueError as error:
                raise Blocked(f"navigation probe {index} {operation} has no answer inside the checkout: {error}") from None
            if set(selected) & set(workload["editorFiles"]):
                raise Blocked(f"navigation probe {index} {operation} answers in an editor file")
            expected[f"{index}:{operation}"] = {"selected": selected, "spans": spans}
    return expected


def freeze_editor(session, events):
    expected = {}
    for event in events:
        answers = session.step(event, repeat=2)
        if answers is None:
            continue
        mode = compare_mode(*answers)
        if mode is None:
            raise Blocked(f"the oracle answers editor event {event['id']} differently on repeat")
        expected[event["id"]] = {"mode": mode, "answer": answers[0]}
    return expected


def freeze_edits(args, work, env, workload, revision, names, name="edit-oracle"):
    root = work / name
    oracle.add_worktree(work / "repository", root, revision, env)
    corpus = workload["corpus"]
    profile = profile_environment(workload, root)
    steady_edits.preflight(args, root, dict(env, **profile), steady_edits.recipe(corpus))
    with editor_lsp(args, env, root, "independent", work, None, profile_env=profile) as peer:
        initialize_editor(peer, root, oracle_options(workload, root))
        editor = EditorSession(peer, root, spellings({"<root>": root, **names}))
        samples = steady_edits.replay([editor], corpus)
    return {sample["state"]: sample["answers"] for sample in samples}


def freeze_engine_edits(args, work, env, workload, revision, names):
    """Ask the upstream release behind the engine. The engine never supplies its own answers."""
    program = args.engine_gopls
    # Take the digest first. It then covers the reading of the release as well.
    digest = scale.digest(program)
    try:
        identity = steady_edits.release_identity(scale.run(args.go, "version", "-m", program, env=env),
                                                 scale.run(args.go, "env", "GOVERSION", env=env).strip())
    except ValueError as error:
        raise Blocked(str(error)) from None
    peer = argparse.Namespace(**dict(vars(args), backend=program))
    answers = freeze_edits(peer, work, env, workload, revision, names, "engine-edit-oracle")
    if scale.digest(program) != digest:
        raise Blocked("the engine oracle changed during capture")
    return dict(identity, executableSHA256=digest, answers=answers)


def freeze_admission(args, work, env, workload, revision):
    """Ask the independent oracle about the exported call in each clean variant."""
    corpus = workload["corpus"]
    plan = steady_edits.recipe(corpus)
    target = steady_admission.caller_workload(workload)
    results = {}
    for state in steady_admission.STATES:
        root = work / ("admit-" + state)
        oracle.add_worktree(work / "repository", root, revision, env)
        if state != "base":
            data = steady_edits.variants(root, corpus, plan)[state]
            (root / plan["file"]).write_bytes(data)
        with scale.lsp(args, env, root, "independent", work, None,
                       profile_env=profile_environment(workload, root)) as peer:
            native = oracle.Native(peer, root, (), False)
            native.initialize()
            answer = freeze_navigation(native, root, target)
            if answer != freeze_navigation(native, root, target):
                raise Blocked(f"unstable navigation for the {state} admission")
            results[state] = answer
    return results


def freeze(args):
    workload = steady_mix.validate_workload(load(args.workload))
    frozen = steady_mix.schedule(workload, args.seed, args.worktrees, args.minutes)
    with tempfile.TemporaryDirectory(prefix="steady-freeze-") as directory:
        work = Path(directory).resolve()
        prepared, env, tools = freeze_inputs(args, work, workload)
        tools["goToolSHA256"] = go_tool_digests(args, env)
        caches = initial_caches(env, workload["corpus"])
        _, roots, revision = checkouts(args.prepared, work, args.worktrees, env, args.timeout)
        check_sources(workload, roots[0], env)
        changes = freeze_attach_edits(roots[0], workload["corpus"], work)
        names = placeholders(args, env)
        pairs = spellings({"<root>": roots[0], **names})
        include_tests = bool(workload["profile"].get("indexTests"))
        with scale.lsp(args, env, roots[0], "independent", work, None,
                       profile_env=profile_environment(workload, roots[0])) as peer:
            native = oracle.Native(peer, roots[0], tuple(workload["profile"].get("tags") or ()), include_tests)
            native.initialize()
            navigation = freeze_navigation(native, roots[0], workload)
        keys = text_keys(workload, frozen, roots[0])
        with mcp_peer([str(args.backend), "mcp"], dict(env, **profile_environment(workload, roots[0])), roots[0], args.timeout) as peer:
            catalog = oracle_catalog(peer)
            text = freeze_text(peer, keys, pairs)
        editor = {}
        for number, root in enumerate(roots):
            events = [event for event in frozen["events"] if event["client"] == "editor" and event["worktree"] == number]
            with editor_lsp(args, env, root, "independent", work, None,
                            profile_env=profile_environment(workload, root)) as peer:
                initialize_editor(peer, root, oracle_options(workload, root))
                editor.update(freeze_editor(EditorSession(peer, root, spellings({"<root>": root, **names})), events))
        # Saved editor functions must leave every agent answer unchanged.
        with mcp_peer([str(args.backend), "mcp"], dict(env, **profile_environment(workload, roots[0])), roots[0], args.timeout) as peer:
            if oracle_catalog(peer) != catalog:
                raise Blocked("the oracle catalog changed after editor saves")
            after = freeze_text(peer, keys, pairs)
        changed = sorted(key for key in text if not matches(text[key], after[key]["answer"]))
        if changed:
            raise Blocked(f"editor saves change agent answers: {', '.join(changed[:5])}")
        admission = freeze_admission(args, work, env, workload, revision) if args.boundary else None
        edits = freeze_edits(args, work, env, workload, revision, names) if args.edits or args.boundary else None
        engine_edits = freeze_engine_edits(args, work, env, workload, revision, names) if args.engine_gopls else None
        check_backend(args, tools)
        if (scale.digest(args.go) != tools["goExecutableSHA256"]
                or go_tool_digests(args, env) != tools["goToolSHA256"]):
            raise Blocked("the Go toolchain changed during oracle capture")
        if module_cache_digest(args.prepared / "modcache", workload["corpus"]) != caches["goModuleSHA256"]:
            raise Blocked("the prepared module cache changed during oracle capture")
    captured = {"engineEdits": engine_edits} if engine_edits else {}
    return frozen, {
        **captured, "cacheState": caches, "divergedChanges": changes, "editAnswers": edits,
        "admissionNavigation": admission,
        "format": FORMAT, "corpus": workload["corpus"], "revision": revision,
        "preparedManifestSHA256": prepared["manifestSHA256"], "scheduleSHA256": frozen["scheduleSHA256"],
        "maxReferenceLoad1Before": args.max_reference_load1,
        "workloadSHA256": steady_mix.digest(workload), "tools": tools,
        "backendManifestSHA256": tools["backendManifestSHA256"], **harness_digests(),
        "profile": workload["profile"], "indexEligible": workload["indexEligible"],
        "oracleCatalog": catalog, "placeholders": {}, "navigation": navigation, "text": text, "editor": editor,
        "frozenAt": datetime.now(timezone.utc).isoformat(timespec="seconds"),
    }


# Run ----------------------------------------------------------------------


def darwin_descendants(reader, root):
    """Bracket executable lookup with the same live process identities."""
    for _ in range(3):
        before = reader.sample({root: "broker"}, memory=False)
        if before is None:
            continue
        processes = before["cpuOwnByIncarnation"].keys()
        names = [reader.executable(pid) for pid, _ in processes if pid != root]
        after = reader.sample({root: "broker"}, memory=False)
        if after is not None and processes == after["cpuOwnByIncarnation"].keys() and all(names):
            return [os.path.basename(os.fsdecode(path)) for path in names]
    return None


def descendants(root):
    """Return descendant names, or None if the tree could not be observed."""
    if sys.platform == "darwin":
        return darwin_descendants(DarwinProcessTree(), root)
    proc = Path("/proc")
    if not (proc / "self/stat").exists():
        return None
    children, names = {}, {}
    for entry in proc.iterdir():
        if not entry.name.isdigit():
            continue
        try:
            stat = (entry / "stat").read_text(encoding="utf-8", errors="replace")
            names[int(entry.name)] = (entry / "comm").read_text(encoding="utf-8", errors="replace").strip()
        except OSError:
            continue
        children.setdefault(int(stat[stat.rindex(")") + 2:].split()[1]), []).append(int(entry.name))
    found, pending = [], list(children.get(root, []))
    while pending:
        pid = pending.pop()
        found.append(names.get(pid, ""))
        pending.extend(children.get(pid, []))
    return found


def verify_attachment_topology(observed, report):
    """An indexed first answer need not have started a native backend."""
    def count(key):
        value = observed.get(key)
        if type(value) is not int or value < 0:
            raise Blocked(f"invalid {key} count at attach")
        return value

    # Hybrid keeps one lease per indexed client. It borrows a fallback
    # lease only for the duration of a request, even on a native-only profile.
    indexed = BATCH_TOOL in report["hybridCatalog"]
    expected = len(report["attachments"]) if indexed else 0
    routes = {route for item in report["attachments"] for route in item["routes"]}
    if (count("editorSessions") or count("indexedContexts") != expected
            or count("indexedClients") != expected or ("shared-index" in routes and not indexed)):
        raise Blocked("unexpected indexed clients or editors at attach")
    backends = count("backendProcesses")
    if report["arm"] == ENGINE:
        if not steady_admission.valid_work(observed.get("work")):
            raise Blocked("missing or invalid engine work counters at attach")
        opens = count("embeddedOpens")
        if (observed.get("engine") != "embedded" or backends or count("embeddedEditors")
                or ("goplsd-engine" in routes and not opens)):
            raise Blocked("unexpected engine or editor at attach")
    elif (count("nativeBackends") != backends or backends > 1
          or (count("nativeSessions") and not backends)):
        raise Blocked("unexpected native backend count at attach")


def client_counts(status):
    contexts = [c for c in status.get("manager", {}).get("contexts") or [] if c.get("indexed")]
    return dict(indexedContexts=len(contexts), indexedClients=sum(c["clients"] for c in contexts),
                editorSessions=len(status.get("editors") or []))


def topology(args, runtime, env, arm, broker_pid, *, attach_report=None):
    """Observe the broker once at each boundary, before or after editors connect."""
    status = request_path.control(args, runtime, env, "status")
    processes = status.get("backendProcesses")
    names = descendants(broker_pid)
    if names is None:
        raise Blocked("could not observe the broker process tree")
    backends = sum(name in BACKEND_NAMES for name in names)
    if arm == ENGINE:
        if not isinstance(processes, dict) or processes.get("engine") != "embedded" or backends:
            raise Blocked(f"the shared-engine arm runs {backends} backend processes or no embedded engine")
        digest = acceptance_navigation.embedded_binary(status.get("backend"))
        if not digest:
            raise Blocked("the embedded engine did not report a tagged build and executable digest")
        sessions = processes.get("sessions")
        if attach_report is None:
            return {"engine": "embedded", "backendProcesses": backends, "sessions": sessions, "brokerSHA256": digest,
                    "work": processes.get("work"), **client_counts(status)}
        if not isinstance(sessions, dict):
            raise Blocked("missing embedded sessions at attach")
        observed = {"engine": "embedded", "embeddedOpens": sessions.get("opened"), "brokerSHA256": digest,
                    "embeddedEditors": sessions.get("editors"), "backendProcesses": backends,
                    "work": processes.get("work")}
    else:
        if not isinstance(processes, list):
            raise Blocked("missing native backend list")
        observed = {"nativeBackends": len(processes), "nativeSessions": sum(p["sessions"] for p in processes),
                    "backendProcesses": backends}
        if attach_report is None:
            if len(processes) != 1 or backends != 1:
                raise Blocked(f"the native arm has {len(processes)} retained backends and {backends} backend processes")
            return dict(observed, **client_counts(status))
    observed.update(client_counts(status))
    verify_attachment_topology(observed, attach_report)
    return observed


def matching_engine_build(report, *, attach=False, recovery=False):
    """Check all measured lifetimes, including both sides of a deliberate restart."""
    stages = ["topologyAfterAttach"]
    if recovery:
        stages.extend(("topologyBeforeFault", "topologyAfterRecovery"))
    elif not attach:
        stages.extend(("topologyBefore", "topologyAfter"))
    digest = report.get("brokerSHA256")
    return (isinstance(digest, str) and bool(re.fullmatch(r"[a-f0-9]{64}", digest))
            and all(isinstance(report.get(key), dict) and report[key].get("brokerSHA256") == digest
                    for key in stages))


def harness_digests():
    return {"harnessSHA256": scale.digest(Path(__file__)),
            "editorPeerSHA256": scale.digest(Path(acceptance_overlays.__file__)),
            "ledgerSHA256": scale.digest(Path(steady_mix.__file__)),
            "admissionDriverSHA256": scale.digest(Path(steady_admission.__file__)),
            "editDriverSHA256": scale.digest(Path(steady_edits.__file__)),
            "editManifestSHA256": scale.digest(steady_edits.MANIFEST),
            "editGraphDriverSHA256": scale.digest(Path(steady_edits.oracle_test_scope.__file__)),
            "recoveryDriverSHA256": scale.digest(Path(steady_recovery.__file__)),
            "socketDriverSHA256": scale.digest(Path(__file__).with_name("acceptance_restart.py")),
            "oracleDriverSHA256": scale.digest(Path(oracle.__file__)),
            "launcherSHA256": scale.digest(Path(scale.__file__)),
            "serviceDriverSHA256": scale.digest(Path(request_path.__file__)),
            "catalogGuardSHA256": scale.digest(Path(acceptance_guard.__file__)),
            "navigationGuardSHA256": scale.digest(Path(acceptance_navigation.__file__)),
            "nativeCatalogSHA256": scale.digest(acceptance_guard.NATIVE_CATALOG),
            "hybridSourceSHA256": scale.digest(acceptance_guard.HYBRID_SOURCE),
            "processTreeSHA256": scale.digest(Path(__file__).with_name("scale_shared_index.py")),
            "darwinProcessTreeSHA256": scale.digest(Path(__file__).with_name("darwin_process_tree.py"))}


def verify_freeze(args, frozen, expectations):
    steady_mix.verify_schedule(frozen)
    if (expectations.get("format") != FORMAT or expectations["scheduleSHA256"] != frozen["scheduleSHA256"]
            or expectations["corpus"] != frozen["corpus"]):
        raise Blocked("the expectations belong to a different schedule")
    if any(expectations.get(key) != value for key, value in harness_digests().items()):
        raise Blocked("the workload driver, sampler or ledger changed since the oracle run")
    if scale.digest(args.go) != expectations["tools"].get("goExecutableSHA256"):
        raise Blocked("the run must use the Go executable the oracle used")
    try:
        prepared = oracle.verify_prepared(args.prepared, expectations["corpus"], go=args.go)
    except (OSError, ValueError, KeyError) as error:
        raise Blocked(f"the prepared fixture does not verify: {error}") from None
    if prepared["manifestSHA256"] != expectations["preparedManifestSHA256"]:
        raise Blocked("the prepared fixture differs from the frozen one")
    if args.arm == NATIVE:
        if expectations["backendManifestSHA256"] != expectations["tools"]["backendManifestSHA256"]:
            raise Blocked("inconsistent private backend manifest in the oracle inputs")
        check_backend(args, expectations["tools"])


def run_identity(args, env):
    """Keep only public version fields, never absolute build paths or flags."""
    build = scale.run(args.go, "version", "-m", args.broker, env=env)
    fork = {}
    for line in build.splitlines():
        fields = line.split()
        if len(fields) >= 3 and fields[0] == "=>" and fields[1] in (
                "github.com/go-extras/golang-tools", "github.com/go-extras/golang-tools/gopls"):
            fork[fields[1]] = fields[2]
    return {"brokerVersion": scale.run(args.broker, "version", env=env), "forkModules": fork}


class Admission:
    """Hold the extra MCP and editor clients until the CPU window closes."""

    def __init__(self, args, root, workload, expected):
        self.args, self.root, self.expected = args, root, expected
        self.workload = steady_admission.caller_workload(workload)
        self.plan = steady_edits.recipe(workload["corpus"])
        self.path = root / self.plan["file"]
        self.state = steady_admission.phase(args.scenario)
        self.attached = args.scenario.startswith("attached-")
        self.initial = "base" if self.attached else self.state
        self.sources = steady_edits.variants(root, workload["corpus"], self.plan)
        self.warm = None
        if self.initial != "base":
            self.path.write_bytes(self.sources[self.initial])
        self.agent = self.new_agent(self.initial)
        # Cache the post-save positions and source lines before timing. The
        # query is at an unchanged call site in a separate package.
        self.after = self.new_agent(self.state) if self.attached else self.agent
        if self.attached:
            self.after.source.lines[self.plan["file"]] = self.sources[self.state].decode().split("\n")
        caller = self.plan["caller"]
        self.hover = steady_edits.request(root, caller["file"], position=oracle.query_point(root, caller)[1])

    def new_agent(self, state):
        answers = self.expected["admissionNavigation"][state]
        return Agent(None, self.root, self.workload, dict(self.expected, navigation=answers), self.args.arm, [])

    def connect(self, runtime, env, tree, stack, catalog):
        args = self.args
        command = [str(args.broker), "mcp", "--hybrid", "--root", str(self.root), "--runtime-dir", str(runtime)]
        result = self.agent.attach(stack, mcp_peer(command, env, self.root, args.timeout, tree))
        if self.agent.catalog != catalog:
            raise ValueError("the admitted worktree has a different tool catalog")
        self.attachment = dict(result, worktree=10, catalogSHA256=steady_mix.digest(catalog))
        self.after.peer = self.agent.peer
        peer = stack.enter_context(editor_lsp(args, env, self.root, "broker", runtime, tree))
        initialize_editor(peer, self.root, {})
        self.session = EditorSession(peer, self.root, spellings({"<root>": self.root, **self.expected["placeholders"]}))
        peer.send(method="textDocument/didOpen", params={"textDocument": {
            "uri": self.path.as_uri(), "version": 1, "languageId": "go", "text": self.sources[self.initial].decode()}})

    def verify_editor(self, state):
        requests = steady_edits.edit_requests(self.session, self.plan, state, self.hover)
        replies, _ = steady_edits.collect(self.session, requests, state, time.monotonic_ns())
        if replies != self.expected["editAnswers"][state]:
            raise ValueError(f"incorrect editor answers at admission for {state}")
        return replies

    def prepare(self, runtime, env, tree, stack, catalog):
        def connect():
            self.connect(runtime, env, tree, stack, catalog)

        if self.attached:
            connect()
            self.warm = self.verify_editor("base")

        def admit():
            started = time.monotonic_ns()
            if self.attached:
                data = self.sources[self.state]
                self.session.peer.send(method="textDocument/didChange", params={
                    "textDocument": {"uri": self.path.as_uri(), "version": 2},
                    "contentChanges": [{"text": data.decode()}]})
                self.path.write_bytes(data)
                self.session.peer.send(method="textDocument/didSave", params={"textDocument": {"uri": self.path.as_uri()}})
            else:
                connect()
            answers = self.verify_editor(self.state)
            replies = [(operation, self.after.request(0, operation)) for operation in oracle.OPERATIONS]
            elapsed = (time.monotonic_ns() - started) / 1e6
            routes = []
            for operation, reply in replies:
                outcome, _, route = self.after.navigation(0, operation, reply)
                if outcome != "correct":
                    raise ValueError(f"incorrect {operation} after admission")
                routes.append(route)
            navigation = self.expected["admissionNavigation"]
            return dict(state=self.state, sourceSHA256=self.plan["sha256"][self.state],
                        answers=answers, warmAnswers=self.warm, attachment=self.attachment,
                        probes=steady_edits.probes(self.plan, self.state), routes=routes, firstCorrectMs=elapsed,
                        initialNavigationSHA256=steady_mix.digest(navigation[self.initial]),
                        navigationSHA256=steady_mix.digest(navigation[self.state]))

        return admit


def run_arm(args, report):
    started_at = datetime.now(timezone.utc).isoformat()
    frozen = load(args.freeze / "schedule.json")
    expectations = load(args.freeze / "expectations.json")
    verify_freeze(args, frozen, expectations)
    workload = load(args.workload)
    if steady_mix.digest(workload) != expectations["workloadSHA256"]:
        raise Blocked("the workload differs from the frozen one")
    if frozen != steady_mix.schedule(workload, frozen["seed"], frozen["worktrees"], frozen["minutes"]):
        raise Blocked("the frozen events do not match the seeded workload")
    if expectations.get("oracleCatalog") != default_catalog():
        raise Blocked("the oracle catalog differs from the frozen default tool contract")
    args.engine = args.arm == ENGINE
    report.update(format=FORMAT, arm=args.arm, scheduleSHA256=frozen["scheduleSHA256"],
                  startedAt=started_at, host=scale.host_info(), brokerSHA256=scale.digest(args.broker),
                  expectationsSHA256=scale.digest(args.freeze / "expectations.json"), **harness_digests())
    attach = args.command == "attach"
    recovery = args.command == "recover"
    edits = args.command == "edits"
    boundary = args.command == "boundary"
    if boundary:
        if frozen["worktrees"] != 10 or not expectations.get("admissionNavigation"):
            raise Blocked("admission requires a ten-worktree freeze with --boundary")
        try:
            steady_admission.check_freeze(expectations)
        except (ValueError, KeyError, TypeError, AttributeError) as error:
            raise Blocked("invalid frozen admission answers") from error
        report["admissionCase"] = args.scenario
    if edits:
        if not expectations.get("editAnswers"):
            raise Blocked("the edits command needs a freeze captured with --edits")
        try:
            steady_edits.check_frozen(expectations)
        except (ValueError, KeyError, TypeError) as error:
            raise Blocked("invalid frozen edit answers") from error
    if recovery:
        report["fault"] = args.fault
    cold = attach and args.build_cache == "cold"
    count = args.worktrees if attach else frozen["worktrees"]
    if attach:
        report["attachCell"] = dict(worktrees=count, worktreeState=args.worktree_state, buildCache=args.build_cache)
    problems = []
    report["limits"] = {"maxContexts": 24, "maxInitializing": 6}
    # Keep both arms' sockets out of the potentially long checkout and cache path.
    with (tempfile.TemporaryDirectory(prefix="steady-run-") as directory,
          owned_runtime() as runtime, tempfile.TemporaryFile() as log):
        work = Path(directory).resolve()
        env = run_environment(args, work, workload, cold=cold)
        report["goToolSHA256"] = go_tool_digests(args, env)
        if report["goToolSHA256"] != expectations["tools"].get("goToolSHA256"):
            raise Blocked("the Go tools differ from the frozen oracle inputs")
        report["cacheState"] = initial_caches(env, workload["corpus"], cold=cold)
        if report["cacheState"] != expected_caches(expectations["cacheState"], cold):
            raise Blocked("the starting caches differ from the frozen oracle inputs")
        report.update(run_identity(args, env))
        defaults = hybrid_defaults(args.arm, report["forkModules"])
        expectations = diagnostic_expectations(steady_edits.for_arm(expectations, report), args.arm, report["forkModules"])
        if args.command == "run" or boundary:
            expectations = rename_expectations(expectations, args.arm, report["forkModules"])
        # Keep Git discovery identical in the control. Only the clients and
        # the source state in the final worktree vary between scenarios.
        repository, roster, revision = checkouts(args.prepared, work, count + int(boundary), env, args.timeout)
        roots = roster[:count]
        if revision != expectations["revision"]:
            raise Blocked("the prepared checkout differs from the frozen revision")
        check_sources(workload, roots[0], env)
        if attach:
            report["changes"] = attach_changes(roots, env, workload["corpus"], args.worktree_state, prepare=True)
            if args.worktree_state == "diverged" and report["changes"] != expectations["divergedChanges"][:count]:
                raise Blocked("the worktree edits differ from the frozen changes")
        names = placeholders(args, env)
        expectations = dict(expectations, placeholders=names)
        addition = None
        if boundary and args.scenario != steady_admission.CONTROL:
            addition = Admission(args, roster[count], workload, expectations)
        # Cache every offset and expected source line before launching the broker.
        executors = {}
        for number, root in enumerate(roots):
            others = spellings({f"<w{other:02d}>": path for other, path in enumerate(roster) if other != number})
            executors["agent", number] = Agent(None, root, workload, expectations, args.arm, others)
        if recovery:
            query = workload["navigation"][0]
            for agent in executors.values():
                _, position = oracle.query_point(agent.root, query)
                agent.recovery_query = {"textDocument": {"uri": (agent.root / query["file"]).as_uri()},
                                        "position": position}
        reader = DarwinProcessTree() if sys.platform == "darwin" else None
        try:
            report["loadBefore"] = list(acceptance_runtime.reference_start(
                expectations.get("maxReferenceLoad1Before"), args.timeout, args.arm))
        except ValueError as error:
            raise Blocked(str(error)) from None
        tree = ProductTree(resources=True, darwin=reader, backend_names=BACKEND_NAMES)
        report["memoryMetric"] = tree.memory_key
        if cold and any(Path(env["GOCACHE"]).iterdir()):
            raise Blocked("the cold build cache was populated before launch")
        with request_path.serve(args, runtime, env, log) as daemon, ExitStack() as stack:
            tree.add(daemon.pid, "broker")
            config = runtime / "project.json"
            profile = dict(workload["profile"], cgo="1" if workload["profile"]["cgo"] else "0")
            scale.dump(config, {"root": str(repository), "discovery": "git", "profiles": {"default": profile}})
            project = request_path.control(args, runtime, env, "project", "add", "--config", config)
            with tree:
                report["attachments"] = []
                if attach:
                    cpu_before = tree.cpu_seconds()
                for number, root in enumerate(roots):
                    command = [str(args.broker), "mcp", "--hybrid", "--root", str(root), "--runtime-dir", str(runtime)]
                    connection = mcp_peer(command, env, root, args.timeout, tree)
                    agent = executors["agent", number]
                    sample = agent.attach(stack, connection)
                    if any(agent.catalog.get(k) != v for k, v in defaults.items()):
                        raise ValueError("the default hybrid tools differ from the expected catalog for this arm")
                    if report.setdefault("hybridCatalog", agent.catalog) != agent.catalog:
                        raise ValueError("the hybrid catalog changed between worktrees")
                    report["attachments"].append({"worktree": number, "catalogSHA256": steady_mix.digest(agent.catalog),
                                                  **sample})
                if attach:
                    cpu_after = tree.cpu_seconds()
                    report["attachCPUSeconds"] = None if None in (cpu_before, cpu_after) else cpu_after - cpu_before
                # Editor initialization can load packages. Keep it out of every MCP attach.
                report["topologyAfterAttach"] = checked_topology(
                    args, runtime, env, daemon.pid, problems, before=True, attach_report=report)
                if not attach and not recovery:
                    for number, root in enumerate(roots):
                        editor = stack.enter_context(editor_lsp(args, env, root, "broker", runtime, tree))
                        initialize_editor(editor, root, {})
                        executors["editor", number] = Editor(EditorSession(editor, root, spellings(
                            {"<root>": root, **names})), expectations)
                    action = addition.prepare(runtime, env, tree, stack, report["hybridCatalog"]) if addition else None
                    report["topologyBefore"] = checked_topology(args, runtime, env, daemon.pid, problems, before=True)
                if edits:
                    sessions = [executors["editor", number].session for number in range(count)]
                    report["loadAtEdits"] = list(os.getloadavg())
                    cpu_before = tree.cpu_seconds()
                    report["edits"] = steady_edits.replay(sessions, workload["corpus"], expectations["editAnswers"])
                    cpu_after = tree.cpu_seconds()
                    report["editCPUSeconds"] = None if None in (cpu_before, cpu_after) else cpu_after - cpu_before
                    report["loadAfterEdits"] = list(os.getloadavg())
                    report["topologyAfter"] = checked_topology(args, runtime, env, daemon.pid, problems)
                if args.command == "run" or boundary:
                    report["loadAtMix"] = list(os.getloadavg())
                    ledger = steady_mix.Ledger(frozen)
                    cpu_before = tree.cpu_seconds()
                    report["setupSampledPeakMemoryBytes"], report["setupSampledResources"] = restart_sampling(tree, record=True)
                    started = time.monotonic_ns()
                    def during(origin):
                        report["admissionWindow"] = steady_admission.during_mix(
                            origin, frozen["minutes"], action, tree.cpu_seconds)

                    try:
                        report["mix"] = steady_mix.run(frozen, executors, ledger, during=during if boundary else None,
                                                       interrupt=daemon.terminate)
                        report["mixWallMs"] = (time.monotonic_ns() - started) / 1e6
                        report["sampledPeakMemoryBytes"], report["sampledResources"] = restart_sampling(tree)
                        cpu_after = tree.cpu_seconds()
                        if boundary:
                            report.update(cpuBeforeSeconds=cpu_before, cpuAfterSeconds=cpu_after)
                        report["loadAfterMix"] = list(os.getloadavg())
                        report["mixCPUSeconds"] = None if None in (cpu_before, cpu_after) else cpu_after - cpu_before
                    finally:
                        # A descriptor guard can interrupt even the worker join.
                        with ledger.lock:
                            report["ledger"] = sorted(ledger.rows.values(), key=lambda row: row["id"])
                    report["topologyAfter"] = checked_topology(args, runtime, env, daemon.pid, problems)

            if recovery:
                stack.close()
                agents = [executors["agent", i] for i in range(count)]
                recover(args, runtime, env, log, daemon, agents, reader, report, project)
            if attach or edits:
                # The sampler has joined but all clients are still live. Even
                # a short one-worktree run needs a complete resource sample.
                tree.sample_resources()
                report["sampledPeakMemoryBytes"], report["sampledResources"] = tree.peak, tree.resources
                if attach:
                    report["loadAfterAttach"] = list(os.getloadavg())
        report["finishedAt"] = datetime.now(timezone.utc).isoformat()
        if addition and addition.path.read_bytes() != addition.sources[addition.state]:
            raise Blocked("the admission did not preserve the intended file")
        if attach and report["changes"] != attach_changes(roots, env, workload["corpus"], args.worktree_state):
            raise Blocked("the attachment workload changed its inputs")
        report["goToolAfterSHA256"] = go_tool_digests(args, env)
    report["goModuleAfterSHA256"] = module_cache_digest(args.prepared / "modcache", workload["corpus"])
    if scale.digest(args.broker) != report["brokerSHA256"]:
        raise Blocked("the measured broker changed during replay")
    if args.arm == NATIVE:
        report["nativeBackendAfter"] = check_backend(args, expectations["tools"])
    if args.engine and not matching_engine_build(report, attach=attach, recovery=recovery):
        problems.append("the running engine did not match the measured broker at every stage")
    if attach or recovery or edits:
        finish_short_run(report, problems)
    else:
        finish_report(report, problems)
    if boundary and report["status"] == "PASS":
        try:
            steady_admission.check_result(report, expectations, frozen["minutes"], count, ROUTES[args.arm])
        except (ValueError, KeyError, TypeError) as error:
            report.update(status="FAIL", reason=str(error))
    if report["status"] == "PASS" and (report["goToolAfterSHA256"] != report["goToolSHA256"]
                                       or scale.digest(args.go) != expectations["tools"]["goExecutableSHA256"]):
        report.update(status="BLOCKED", reason="the Go toolchain changed during replay")
    if report["status"] == "PASS" and report["goModuleAfterSHA256"] != report["cacheState"]["goModuleSHA256"]:
        report.update(status="BLOCKED", reason="the prepared module cache changed during replay")


def read_definitions(args, env, runtime, agents, stack, tree, started):
    """Keep clients live in attach order. Stop each clock on receipt, before comparison."""
    answers = []
    for number, agent in enumerate(agents):
        launch = time.monotonic_ns()
        peer = stack.enter_context(scale.lsp(args, env, agent.root, "broker", runtime, tree))
        peer.initialize(agent.root)
        ready = time.monotonic_ns()
        reply = peer.call("textDocument/definition", agent.recovery_query)
        received = time.monotonic_ns()
        if isinstance(reply, dict):
            reply = [reply]
        expected = agent.expectations["navigation"]["0:definition"]
        outcome, detail = check_locations(agent.source, expected, reply)
        if outcome != "correct":
            raise RuntimeError(f"worktree {number} recovery definition: {outcome} {detail}")
        answers.append({"worktree": number, "outcome": outcome, "answerSHA256": steady_mix.digest(expected["spans"]),
                        "launchedAtMs": (launch - started) / 1e6, "initializeMs": (ready - launch) / 1e6,
                        "definitionMs": (received - ready) / 1e6, "firstCorrectMs": (received - started) / 1e6})
    return answers


def recovery_topology(args, runtime, env, daemon, count):
    observed = topology(args, runtime, env, args.arm, daemon.pid)
    if args.engine:
        if not isinstance(observed.get("sessions"), dict) or observed["sessions"].get("editors", 0) < count:
            raise RuntimeError("missing embedded editor sessions during recovery")
    elif observed["nativeSessions"] < count:
        raise Blocked("missing native editor sessions during recovery")
    return observed


def recover(args, runtime, env, log, daemon, agents, reader, report, project):
    # The first Hybrid answers may come entirely from the index. Require
    # actual editor answers on every root before interrupting the engine.
    with ExitStack() as warm:
        report["warmDefinitions"] = read_definitions(args, env, runtime, agents, warm, None, time.monotonic_ns())
        report["topologyBeforeFault"] = recovery_topology(args, runtime, env, daemon, len(agents))
    retained = args.fault == "engine-kill" and not args.engine
    tree = ProductTree(resources=True, darwin=reader, backend_names=BACKEND_NAMES)
    # A native engine kill keeps the broker. Count the delta for this
    # lifetime, or the complete CPU of the new tree after a broker restart.
    before = 0
    if retained:
        tree.add(daemon.pid, "broker")
        before = tree.cpu_seconds()
    report["loadBeforeFault"] = list(os.getloadavg())
    try:
        with (steady_recovery.interrupt(args, daemon, runtime, env, log, reader) as (live, started),
              ExitStack() as clients):
            if not retained:
                tree.add(live.pid, "broker")
            report["brokerRestarted"] = live is not daemon
            with tree:
                report["recoveredDefinitions"] = read_definitions(args, env, runtime, agents, clients, tree, started)
                after = tree.cpu_seconds()
                report["recoveryCPUSeconds"] = None if None in (before, after) else after - before
            tree.sample_resources()
            report["sampledPeakMemoryBytes"], report["sampledResources"] = tree.peak, tree.resources
            report["loadAfterRecovery"] = list(os.getloadavg())
            report["topologyAfterRecovery"] = recovery_topology(args, runtime, env, live, len(agents))
            if request_path.control(args, runtime, env, "project", "list") != [project]:
                raise RuntimeError("recovery changed or lost the registered project")
            report["registrationPreserved"] = True
    except steady_recovery.Unobservable as error:
        raise Blocked(str(error)) from error


def finish_short_run(report, problems):
    resources = report["sampledResources"]
    phase = resource_phase(report)
    # Hybrid can answer both requests through the index without starting gopls.
    if resources["validBackendSamples"] and resources["maxSampledBackends"] > int(report["arm"] == NATIVE):
        problems.append(f"unexpected backend processes during {phase}")
    report["status"] = "PASS"
    if not measured_resources(report):
        report.update(status="BLOCKED", reason=f"incomplete {phase} resource measurements")
    if problems:
        report["topologyProblems"] = problems
        report["status"] = "BLOCKED" if report["arm"] == NATIVE else "FAIL"


def finish_report(report, problems):
    resources = report["sampledResources"]
    samples = [v for v in resources["memorySamplesBytes"] if v is not None]
    report["steadyMemoryBytes"] = statistics.median(samples) if samples else None
    expected = 1 if report["arm"] == NATIVE else 0
    low, high = resources["minSampledBackends"], resources["maxSampledBackends"]
    if resources["validBackendSamples"] and (low != expected or high != expected):
        problems.append(f"observed {low} to {high} backend processes during the mix, expected {expected}")
    report["status"] = report["mix"]["status"]
    if report["status"] == "PASS" and not measured_resources(report):
        report.update(status="BLOCKED", reason="incomplete process-tree resource measurements")
    if problems:
        # A broken baseline cannot be compared; a candidate that breaks its topology fails.
        report["topologyProblems"] = problems
        report["status"] = "BLOCKED" if report["arm"] == NATIVE else "FAIL"
    return report


def resource_phase(report):
    if "fault" in report:
        return "recovery"
    if "edits" in report:
        return "edit"
    return "attach" if "attachCell" in report else "mix"


def measured_resources(report):
    """A correct ledger alone cannot qualify an unmeasured workload."""
    resources = report["sampledResources"]
    cpu = report[f"{resource_phase(report)}CPUSeconds"]
    return (cpu is not None and cpu >= 0 and (report["sampledPeakMemoryBytes"] or 0) > 0
            and resources["validProductSamples"] > 0 and resources["validDiskSamples"] > 0
            and resources["validBackendSamples"] > 0
            and (resources["peakSampledProductFDs"] or 0) > 0)


def checked_topology(args, runtime, env, broker_pid, problems, before=False, *, attach_report=None):
    """Return topology evidence, keeping a broken promise as a problem rather than losing the ledger.

    A baseline without its retained backend stops before the mix; a candidate
    that breaks its promise still runs it, so the report shows what it did.
    """
    try:
        return topology(args, runtime, env, args.arm, broker_pid, attach_report=attach_report)
    except Blocked as error:
        if before and args.arm == NATIVE:
            raise
        problems.append(str(error))
        return {"problem": str(error)}


def restart_sampling(tree, *, record=False):
    """Return the sampled peaks so far and start a new sampling window."""
    with tree.lock:
        peak, resources = tree.peak, tree.resources
        tree.peak = None
        if resources is not None:
            tree.resources = {key: 0 if key.startswith(("valid", "missing")) else None
                              for key in resources if key != "memorySamplesBytes"}
            if record:
                tree.resources["memorySamplesBytes"] = []
    return peak, resources


def check(args):
    """Check a workload against the prepared repository without Go or gopls."""
    args.output.mkdir()
    try:
        workload = steady_mix.validate_workload(load(args.workload))
        env = scale.environment(args.output, args.go, True)
        check_sources(workload, args.prepared / "repository", env)
        report = {"status": "PASS", "workloadSHA256": steady_mix.digest(workload)}
    except (Blocked, ValueError, OSError, subprocess.SubprocessError) as error:
        report = {"status": "BLOCKED", "reason": str(error)}
    scale.dump(args.output / "report.json", report)
    return 0 if report["status"] == "PASS" else 1


def main(argv=None):
    # goplsd refuses group-writable runtime and checkout directories, and some
    # hosts default to umask 002.
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    manifest = commands.add_parser("manifest", help="pin the current oracle build to a frozen corpus")
    manifest.add_argument("corpus", choices=("small", "ptah", "x-tools", "tailscale", "kubernetes"))
    manifest.add_argument("--output", type=Path, required=True)
    for name in ("check", "freeze", "run", "attach", "recover", "edits", "boundary"):
        command = commands.add_parser(name)
        command.add_argument("--workload", type=Path, required=True)
        command.add_argument("--prepared", type=Path, required=True)
        command.add_argument("--go", type=scale.absolute_program, default=scale.absolute_program("go"))
        command.add_argument("--backend", type=scale.absolute_program)
        command.add_argument("--backend-manifest", dest="manifest", type=Path)
        command.add_argument("--output", type=Path, required=True, help="new directory for the result")
        command.add_argument("--timeout", type=int, default=120)
    freezer = commands.choices["freeze"]
    freezer.add_argument("--worktrees", type=int, default=10)
    freezer.add_argument("--minutes", type=int, default=10)
    freezer.add_argument("--seed", type=int, required=True)
    freezer.add_argument("--boundary", action="store_true", help="include the worktree 11 oracle and edit probes")
    commands.choices["boundary"].add_argument("--scenario", required=True,
                                             choices=(steady_admission.CONTROL, *steady_admission.CELLS))
    freezer.add_argument("--edits", action="store_true", help="capture diagnostics, selection and caller hover for step 3")
    freezer.add_argument("--engine-gopls", type=scale.absolute_program,
                         help="unmodified upstream gopls of the release behind the engine; it supplies the engine's edit answers")
    freezer.add_argument("--max-reference-load1", type=float, help="frozen starting load limit for a paired comparison")
    attach = commands.choices["attach"]
    attach.add_argument("--worktrees", type=int, choices=ATTACH_COUNTS, required=True)
    attach.add_argument("--worktree-state", choices=("identical", "diverged"), required=True)
    attach.add_argument("--build-cache", choices=("warm", "cold"), required=True)
    recovery = commands.choices["recover"]
    recovery.add_argument("--fault", choices=("restart", "engine-kill"), required=True)
    for runner in (commands.choices["run"], attach, recovery, commands.choices["edits"], commands.choices["boundary"]):
        runner.add_argument("--arm", choices=ARMS, required=True)
        runner.add_argument("--freeze", type=Path, required=True, help="directory written by freeze")
        runner.add_argument("--broker", type=scale.absolute_program, required=True)
    args = parser.parse_args(argv)
    if args.command == "manifest":
        data = oracle.engine_manifest_bytes(qualification_manifest(args.corpus))
        with args.output.open("xb") as output:
            output.write(data)
        return 0
    if (args.command == "freeze" and args.max_reference_load1 is not None
            and not acceptance_verdict.metric(args.max_reference_load1)):
        parser.error("--max-reference-load1 needs a finite nonnegative limit")
    if args.command == "freeze" and args.engine_gopls and not (args.edits or args.boundary):
        parser.error("--engine-gopls needs --edits or --boundary")
    args.prepared = args.prepared.resolve()
    # Ten hybrid agents lease ten indexed contexts and ten editors hold native ones;
    # the default of eight contexts would refuse attaches as overloaded.
    args.extended, args.mode = True, "wall"
    if args.command == "check":
        return check(args)
    if (args.command == "freeze" or args.arm == NATIVE) and not (args.backend and args.manifest):
        parser.error("the oracle and the native arm need --backend and --backend-manifest")
    if args.command in ("run", "attach", "recover", "edits", "boundary") and args.arm == ENGINE and (args.backend or args.manifest):
        parser.error("the shared-engine arm takes no backend")
    args.output.mkdir()
    # Keep completed measurements visible to the error handlers while clients unwind.
    report = {}
    try:
        with measurement_signals(), descriptor_guard():
            if args.command == "freeze":
                frozen, expectations = freeze(args)
            else:
                run_arm(args, report)
        if args.command == "freeze":
            scale.dump(args.output / "schedule.json", frozen)
            scale.dump(args.output / "expectations.json", expectations)
            return 0
    except Blocked as error:
        report.update(status="BLOCKED", reason=str(error))
    except scale.MEASUREMENT_ERRORS as error:
        report.update(status="BLOCKED" if args.command == "freeze" else "FAIL",
                      reason=f"{type(error).__name__}: {error}")
    scale.dump(args.output / "report.json", report)
    return 0 if report["status"] == "PASS" else 1


if __name__ == "__main__":
    if sys.platform == "darwin":
        prepare_darwin_cli()
    raise SystemExit(main())
