"""Freeze, pace and count the steady development mix of #341 step 2.

docs/shared-engine-qualification.md fixes the per-minute work of one agent
and one editor on each worktree. This module turns those counts into a
seeded schedule that every arm replays unchanged, runs the events at their
offsets, and counts each operation. Transport and correctness checks belong
to the caller: an executor receives one event and returns its outcome.
"""

from collections import Counter
import hashlib
import json
import math
import random
import re
import threading
import time

FORMAT = 1
MINUTE_SECONDS = 60.0
IN_FLIGHT = 8
WINDOW_REQUESTS = 10
DIAGNOSTIC_FILES = 3

# Per minute and agent. Twenty single definitions and twenty single
# references: ten one at a time and ten through one window that keeps eight
# requests in flight. Four atomic definition plus references pairs come on
# top; the baseline answers each pair with its two equivalent singles.
AGENT_MINUTE = {
    "search": 12,
    "definition": WINDOW_REQUESTS,
    "references": WINDOW_REQUESTS,
    "definition-window": 1,
    "references-window": 1,
    "batch": 4,
    "diagnostics": 4,
    "file-context": 2,
    "package-api": 1,
    "symbol-references": 1,
    "rename-proposal": 1,
}

# Per minute and editor: open one file, type twenty changes, request
# completion after every fourth change and diagnostics after every fifth,
# hover and go to definition twice, keep the buffer unsaved for thirty
# seconds after the last change, then save on even minutes and discard on
# odd ones.
ANSWERED_EDITOR_KINDS = ("completion", "editor-diagnostics", "hover", "editor-definition")
EDITOR_CHANGES = 20
EDITOR_COMPLETIONS = 5
EDITOR_DIAGNOSTICS = 4
EDITOR_HOVERS = 2
EDITOR_DEFINITIONS = 2
EDITOR_UNSAVED_SECONDS = 30.0
EDITOR_MINUTE = {"open": 1, "change": EDITOR_CHANGES, "completion": EDITOR_COMPLETIONS,
                 "editor-diagnostics": EDITOR_DIAGNOSTICS, "hover": EDITOR_HOVERS,
                 "editor-definition": EDITOR_DEFINITIONS, "save": None, "discard": None, "close": 1}

# The typed function uses only builtins and an unexported name, so saving
# it changes no navigation, search, package API or rename answer elsewhere.
EDIT_TEMPLATE = '\n\nfunc {name}() int {{\n\tvalue := len("steady")\n\treturn value\n}}\n'

OUTCOMES = ("correct", "incorrect", "stale", "cross-worktree", "wrong-route", "incomplete", "refused",
            "preregistered-refusal", "timeout", "error")
PASSING = frozenset(("correct", "preregistered-refusal"))
LATE_SECONDS = 5.0


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=True)


def digest(value):
    return hashlib.sha256(canonical(value).encode()).hexdigest()


def package_of(path):
    return path.rsplit("/", 1)[0] if "/" in path else "."


def validate_workload(workload):
    """Check a frozen corpus workload before any schedule is drawn from it."""
    required = ("navigation", "search", "files", "packages", "symbols", "renames", "editorFiles")
    if workload.get("format") != FORMAT or not isinstance(workload.get("corpus"), str) or not workload["corpus"]:
        raise ValueError("the steady-mix workload needs format 1 and a corpus")
    for key in required:
        items = workload.get(key)
        if not isinstance(items, list) or not items:
            raise ValueError(f"the steady-mix workload needs a nonempty {key} list")
        if len({canonical(item) for item in items}) != len(items):
            raise ValueError(f"the steady-mix workload repeats an entry in {key}")
    if len(workload["files"]) < DIAGNOSTIC_FILES:
        raise ValueError(f"go_diagnostics needs at least {DIAGNOSTIC_FILES} agent files")
    for key, fields in (("navigation", ("file", "anchor", "token")), ("symbols", ("file", "symbol")),
                        ("renames", ("file", "symbol", "newName"))):
        for item in workload[key]:
            if not isinstance(item, dict) or not all(isinstance(item.get(field), str) and item[field] for field in fields):
                raise ValueError(f"each {key} entry needs {', '.join(fields)}")
    profile = workload.get("profile")
    if (not isinstance(profile, dict) or not all(isinstance(profile.get(key), str) for key in ("goos", "goarch"))
            or not isinstance(profile.get("cgo"), bool) or not isinstance(workload.get("indexEligible"), bool)):
        raise ValueError("the steady-mix workload needs a profile with goos, goarch and cgo, and indexEligible")
    if profile.get("tags") or profile.get("indexTests"):
        # The headless gopls mcp text oracle takes no build tags or test scope yet.
        raise ValueError("the steady-mix workload does not support build tags or test scope")
    # Saved editor functions must not reach an agent file's package, or the
    # frozen agent answers would depend on how far the run has progressed.
    edited = {package_of(path) for path in workload["editorFiles"]}
    observed = {package_of(path) for path in workload["files"]}
    observed |= {package_of(item["file"]) for item in workload["symbols"]}
    if edited & observed:
        raise ValueError("editor files share a package with agent diagnostics, context or symbol files: "
                         + ", ".join(sorted(edited & observed)))
    sources = workload.get("sources")
    if sources is not None:
        referenced = referenced_files(workload) | {"go.mod"}
        if (not isinstance(sources, dict) or not re.fullmatch(r"[0-9a-f]{40}", str(sources.get("revision")))
                or not isinstance(sources.get("module"), str) or not isinstance(sources.get("blobs"), dict)
                or set(sources["blobs"]) != referenced
                or not all(re.fullmatch(r"[0-9a-f]{40}", str(blob)) for blob in sources["blobs"].values())):
            raise ValueError("the workload sources must pin the revision, module and the blob of every referenced file")
        if not all(package.startswith(sources["module"] + "/") for package in workload["packages"]):
            raise ValueError("every workload package must belong to the pinned module")
    return workload


def referenced_files(workload):
    return ({query["file"] for query in workload["navigation"]} | set(workload["files"]) | set(workload["editorFiles"])
            | {item["file"] for item in workload["symbols"] + workload["renames"]})


def declared(text, symbol):
    name = re.escape(symbol.split(".")[-1])
    return re.search(rf"^(?:func (?:\([^)]*\) )?{name}\(|type {name}\b|\t{name}\s)", text, re.M) is not None


def source_problems(workload, files, read):
    """Check a workload against a checkout's tracked files without running Go.

    files lists tracked paths; read returns a file's text. Anchors must be
    unique, symbols declared, packages in the root module, and editor files
    free of every probed name and of build constraints, so that saving a
    typed function cannot change an agent answer.
    """
    problems = []
    tracked = set(files)
    for path in sorted(referenced_files(workload) - tracked):
        problems.append(f"missing file: {path}")
    if problems:
        return problems
    for query in workload["navigation"]:
        text = read(query["file"])
        if text.count(query["anchor"]) != 1 or query["anchor"].count(query["token"]) != 1:
            problems.append(f"anchor is not unique: {query['file']}: {query['anchor']}")
    for item in workload["symbols"] + workload["renames"]:
        if not declared(read(item["file"]), item["symbol"]):
            problems.append(f"symbol is not declared: {item['file']}: {item['symbol']}")
    module = re.match(r"module\s+(\S+)", read("go.mod")) if "go.mod" in tracked else None
    nested = {path.rsplit("/", 1)[0] for path in tracked if path.endswith("/go.mod")}
    directories = {path.rsplit("/", 1)[0] for path in tracked if path.endswith(".go") and "/" in path}
    for package in workload["packages"]:
        relative = package.removeprefix(module.group(1) + "/") if module else None
        if (relative is None or relative == package or relative not in directories
                or any(relative == root or relative.startswith(root + "/") for root in nested)):
            problems.append(f"package is not in the root module: {package}")
    names = {query["token"] for query in workload["navigation"]}
    names |= {item["symbol"].split(".")[-1] for item in workload["symbols"] + workload["renames"]}
    for path in workload["editorFiles"]:
        text = read(path)
        hits = sorted(name for name in names if re.search(rf"\b{re.escape(name)}\b", text))
        if hits:
            problems.append(f"editor file names a probed symbol: {path}: {', '.join(hits)}")
        if "//go:build" in text or re.search(r"_(test|windows|linux|darwin|freebsd|js|wasm|plan9|wasip1)\.go$", path):
            problems.append(f"editor file is not always built: {path}")
    return problems


def agent_minute(workload, rng):
    """Draw one agent minute: events with offsets in seconds and frozen inputs."""
    kinds = [kind for kind, count in AGENT_MINUTE.items() for _ in range(count)]
    rng.shuffle(kinds)
    navigation = len(workload["navigation"])
    events = []
    slot = MINUTE_SECONDS / len(kinds)
    for index, kind in enumerate(kinds):
        event = {"kind": kind, "at": round((index + rng.random() * 0.5) * slot, 3)}
        if kind in ("definition", "references", "batch"):
            event["probe"] = rng.randrange(navigation)
        elif kind.endswith("-window"):
            event["probes"] = [rng.randrange(navigation) for _ in range(WINDOW_REQUESTS)]
        elif kind == "search":
            event["query"] = rng.randrange(len(workload["search"]))
        elif kind == "diagnostics":
            event["files"] = sorted(rng.sample(range(len(workload["files"])), DIAGNOSTIC_FILES))
        elif kind == "file-context":
            event["file"] = rng.randrange(len(workload["files"]))
        elif kind == "package-api":
            event["package"] = rng.randrange(len(workload["packages"]))
        elif kind == "symbol-references":
            event["symbol"] = rng.randrange(len(workload["symbols"]))
        else:
            event["rename"] = rng.randrange(len(workload["renames"]))
        events.append(event)
    return events


def edit_name(worktree, minute):
    return f"goplsdSteadyMixW{worktree:02d}M{minute:02d}"


def edit_chunks(text, count=EDITOR_CHANGES):
    """Split typed text into count nonempty, contiguous chunks."""
    if len(text) < count:
        raise ValueError("the typed text is shorter than the number of changes")
    bounds = [round(index * len(text) / count) for index in range(count + 1)]
    return [text[bounds[index]:bounds[index + 1]] for index in range(count)]


def editor_minute(worktree, minute, file):
    """Return the fixed editor timeline for one minute on one worktree."""
    name = edit_name(worktree, minute)
    chunks = edit_chunks(EDIT_TEMPLATE.format(name=name))
    events = [{"kind": "open", "at": 0.0, "file": file}]
    typed = 0
    for number, chunk in enumerate(chunks, 1):
        events.append({"kind": "change", "at": float(number), "file": file, "text": chunk, "offset": typed})
        typed += len(chunk)
        if number % 4 == 0:
            events.append({"kind": "completion", "at": number + 0.25, "file": file, "offset": typed})
        if number % 5 == 0:
            events.append({"kind": "editor-diagnostics", "at": number + 0.5, "file": file})
    # Hover and definition target the typed builtin call; offsets count from
    # the end of the original file.
    call = EDIT_TEMPLATE.format(name=name).index("len(")
    for number in range(EDITOR_HOVERS):
        events.append({"kind": "hover", "at": 22.0 + 4 * number, "file": file, "offset": call})
    for number in range(EDITOR_DEFINITIONS):
        events.append({"kind": "editor-definition", "at": 24.0 + 4 * number, "file": file, "offset": call})
    last_change = float(EDITOR_CHANGES)
    finish = "save" if minute % 2 == 0 else "discard"
    events.append({"kind": finish, "at": last_change + EDITOR_UNSAVED_SECONDS, "file": file, "name": name})
    events.append({"kind": "close", "at": last_change + EDITOR_UNSAVED_SECONDS + 1, "file": file})
    return events


def schedule(workload, seed, worktrees, minutes):
    """Return the frozen event list for every arm. Each worktree draws from its own stream."""
    validate_workload(workload)
    if worktrees <= 0 or minutes <= 0 or not isinstance(seed, int):
        raise ValueError("a steady-mix schedule needs a seed and positive worktree and minute counts")
    editor_files = workload["editorFiles"]
    events = []
    for worktree in range(worktrees):
        for minute in range(minutes):
            rng = random.Random(f"{seed}:{worktree}:{minute}")
            start = minute * MINUTE_SECONDS
            rows = [("agent", event) for event in agent_minute(workload, rng)]
            # Rotate editor files so each minute opens a different one where possible.
            file = editor_files[(worktree + minute) % len(editor_files)]
            rows += [("editor", event) for event in editor_minute(worktree, minute, file)]
            for sequence, (client, event) in enumerate(rows):
                events.append(dict(event, client=client, worktree=worktree, minute=minute,
                                   at=round(start + event["at"], 3),
                                   id=f"w{worktree:02d}-m{minute:02d}-{client[0]}{sequence:03d}"))
    events.sort(key=lambda event: (event["at"], event["worktree"], event["id"]))
    frozen = {"format": FORMAT, "corpus": workload["corpus"], "workloadSHA256": digest(workload), "seed": seed,
              "worktrees": worktrees, "minutes": minutes, "agentMinute": AGENT_MINUTE,
              "editorTemplate": EDIT_TEMPLATE, "events": events}
    frozen["scheduleSHA256"] = digest(frozen)
    return frozen


def verify_schedule(frozen):
    """Reject a schedule whose content no longer matches its digest."""
    body = {key: value for key, value in frozen.items() if key != "scheduleSHA256"}
    if frozen.get("format") != FORMAT or frozen.get("scheduleSHA256") != digest(body):
        raise ValueError("the steady-mix schedule differs from its digest")
    return frozen


def call_window(peer, requests, window=IN_FLIGHT):
    """Send requests on one connection keeping up to window of them in flight.

    Returns (result, elapsed ms) in request order and the largest number of
    requests that were outstanding at once, so a caller can prove overlap.
    A JSON-RPC error raises scale.RPCError like Peer.call_many.
    """
    import scale

    if window <= 0:
        raise ValueError("the request window must be positive")
    pending, results, queue = {}, {}, list(enumerate(requests))
    overlap = 0
    deadline = time.monotonic() + peer.timeout
    while queue or pending:
        while queue and len(pending) < window:
            index, (method, params) = queue.pop(0)
            peer.number += 1
            pending[peer.number] = (index, method, time.monotonic_ns())
            peer.send(id=peer.number, method=method, params=params)
        overlap = max(overlap, len(pending))
        message = peer.receive(deadline)
        mid = message.get("id")
        if mid in pending and "method" not in message:
            index, method, started = pending.pop(mid)
            if "error" in message:
                error = message["error"]
                raise scale.RPCError(method, error.get("code"), error.get("data"))
            results[index] = (message.get("result"), (time.monotonic_ns() - started) / 1e6)
            continue
        peer.observe(message)
    return [results[index] for index in range(len(requests))], overlap


def expected_counts(frozen):
    """Count scheduled events by kind."""
    counts = Counter(event["kind"] for event in frozen["events"])
    return dict(sorted(counts.items()))


def navigation_counts(frozen):
    """Count single requests by operation and concurrency, and atomic pairs."""
    counts = Counter()
    for event in frozen["events"]:
        kind = event["kind"]
        if kind in ("definition", "references"):
            counts[kind + "@1"] += 1
        elif kind.endswith("-window"):
            counts[kind.removesuffix("-window") + f"@{IN_FLIGHT}"] += len(event["probes"])
        elif kind == "batch":
            counts["pair"] += 1
    return dict(sorted(counts.items()))


class Ledger:
    """Thread-safe record of every scheduled operation's outcome."""

    def __init__(self, frozen):
        self.frozen = frozen
        self.expected = {event["id"]: event for event in frozen["events"]}
        self.rows = {}
        self.lock = threading.Lock()

    def record(self, event, outcome, elapsed_ms, started_late_s=0.0, detail=None, samples=None, routes=None,
               peak_in_flight=None):
        if outcome not in OUTCOMES:
            raise ValueError(f"unknown steady-mix outcome: {outcome}")
        if event["id"] not in self.expected:
            raise ValueError(f"unscheduled steady-mix operation: {event['id']}")
        row = {"id": event["id"], "kind": event["kind"], "client": event["client"], "worktree": event["worktree"],
               "minute": event["minute"], "outcome": outcome, "elapsedMs": elapsed_ms,
               "startedLateSeconds": round(started_late_s, 3)}
        if detail:
            row["detail"] = detail
        if samples is not None:
            # Each request in a window has its own latency. A batch has one end-to-end latency.
            row["samples"] = list(samples)
        if peak_in_flight is not None:
            row["peakInFlight"] = peak_in_flight
        if routes:
            row["routes"] = list(routes)
        with self.lock:
            if event["id"] in self.rows:
                raise ValueError(f"steady-mix operation recorded twice: {event['id']}")
            self.rows[event["id"]] = row

    def missing(self):
        with self.lock:
            return sorted(set(self.expected) - set(self.rows))


def percentile(values, fraction):
    """Nearest-rank percentile; None for an empty sample."""
    if not values:
        return None
    ordered = sorted(values)
    return ordered[max(0, math.ceil(fraction * len(ordered)) - 1)]


def measured_samples(event, row):
    """Only a window with the scheduled overlap can supply eight-in-flight latencies."""
    samples = row.get("samples")
    expected = 1
    if event["kind"].endswith("-window"):
        if row.get("peakInFlight") != IN_FLIGHT:
            return []
        expected = len(event["probes"])
    elif event["client"] == "editor" and event["kind"] not in ANSWERED_EDITOR_KINDS:
        # A notification has no reply to time. Only these events use the executor duration.
        samples = [row["elapsedMs"]]
    if not isinstance(samples, list) or len(samples) != expected:
        return []
    if any(type(ms) not in (int, float) or not math.isfinite(ms) or ms < 0 for ms in samples):
        return []
    return samples


def reduce(ledger):
    """Reduce a ledger to counts, latency percentiles and a cell verdict."""
    rows = list(ledger.rows.values())
    missing = ledger.missing()
    outcomes = Counter(row["outcome"] for row in rows)
    failures = [row for row in rows if row["outcome"] not in PASSING]
    late = [row for row in rows if row["startedLateSeconds"] > LATE_SECONDS]
    kinds = {}
    unmeasured = []
    scheduled = expected_counts(ledger.frozen)
    for kind in sorted({row["kind"] for row in rows} | set(scheduled)):
        passed = [row for row in rows if row["kind"] == kind and row["outcome"] in PASSING]
        elapsed = []
        for row in passed:
            samples = measured_samples(ledger.expected[row["id"]], row)
            if not samples:
                unmeasured.append(row["id"])
            elapsed.extend(samples)
        kinds[kind] = {"scheduled": scheduled.get(kind, 0), "recorded": sum(row["kind"] == kind for row in rows),
                       "passed": len(passed), "samples": len(elapsed),
                       "p50Ms": percentile(elapsed, .5), "p95Ms": percentile(elapsed, .95),
                       # A refused request has no route; count it rather than sort None with names.
                       "routes": dict(sorted(Counter("unanswered" if route is None else route
                                                     for row in rows if row["kind"] == kind
                                                     for route in row.get("routes", ())).items()))}
    reasons = []
    if missing:
        reasons.append(f"{len(missing)} scheduled operations were not run")
    if failures:
        reasons.append(f"{len(failures)} operations failed: "
                       + ", ".join(f"{name}={count}" for name, count in sorted(Counter(row['outcome'] for row in failures).items())))
    if late:
        reasons.append(f"{len(late)} operations started more than {LATE_SECONDS:g} s late, so the mix ran below its rate")
    status = "FAIL" if reasons else "BLOCKED" if unmeasured else "PASS"
    if unmeasured:
        reasons.append(f"{len(unmeasured)} operations lack valid request timing or concurrency evidence")
    return {"status": status, "reasons": reasons, "scheduleSHA256": ledger.frozen["scheduleSHA256"],
            "unmeasured": sorted(unmeasured)[:20], "unmeasuredCount": len(unmeasured),
            "outcomes": dict(sorted(outcomes.items())), "missing": missing[:20], "missingCount": len(missing),
            "failures": failures[:20], "lateCount": len(late), "kinds": kinds,
            "navigation": navigation_counts(ledger.frozen)}


def run(frozen, executors, ledger, clock=time.monotonic, sleep=None, stop=None, during=None, interrupt=None):
    """Run each client stream at its scheduled offsets.

    executors maps (client, worktree) to a callable that takes an event and
    returns (outcome, detail), optionally followed by samples and routes.
    A window also returns its peak number of outstanding requests. Samples
    are per-request latencies in ms and routes identify the engines that
    answered. One thread runs each stream in order, so a
    slow operation delays the next one of the same client and the delay is
    recorded; no operation is skipped. stop is an optional threading.Event
    that ends the run early. Unrun operations then fail the cell. On a
    keyboard interrupt the caller can break outstanding RPCs before we
    join the streams.
    """
    streams = {}
    for event in frozen["events"]:
        streams.setdefault((event["client"], event["worktree"]), []).append(event)
    missing = sorted(set(streams) - set(executors))
    if missing:
        raise ValueError(f"no executor for steady-mix streams: {missing}")
    origin = clock()
    errors = []
    canceled = threading.Event()
    pause = sleep if sleep is not None else canceled.wait

    def stream(key, events):
        execute = executors[key]
        for event in events:
            if canceled.is_set() or (stop is not None and stop.is_set()):
                return
            delay = origin + event["at"] - clock()
            if delay > 0:
                pause(delay)
                if canceled.is_set() or (stop is not None and stop.is_set()):
                    return
            started = clock()
            late = max(0.0, started - origin - event["at"])
            begun = time.monotonic_ns()
            samples = routes = peak = None
            try:
                outcome, detail, *extra = execute(event)
                if len(extra) == 3:
                    samples, routes, peak = extra
                elif extra:
                    samples, routes = extra
            except TimeoutError as error:
                outcome, detail = "timeout", str(error)
            except Exception as error:  # Count it and keep the rest of the schedule running.
                outcome, detail = "error", f"{type(error).__name__}: {error}"
            try:
                ledger.record(event, outcome, (time.monotonic_ns() - begun) / 1e6, late, detail, samples, routes, peak)
            except ValueError as error:
                errors.append(str(error))
                return

    threads = [threading.Thread(target=stream, args=(key, events), name=f"steady-{key[0]}-{key[1]}", daemon=True)
               for key, events in sorted(streams.items())]

    def join():
        for thread in threads:
            if thread.ident is not None:
                thread.join()

    try:
        for thread in threads:
            thread.start()
        # The foreground action runs on the caller's thread, sharing the
        # exact clock origin of all background streams.
        if during is not None:
            during(origin)
        join()
    except BaseException as error:
        # Keep collecting the scheduled background work on a failed
        # admission. On interruption, waiting out the rest of the ten
        # minutes could outlive the supervisor's shutdown deadline.
        try:
            if isinstance(error, KeyboardInterrupt):
                canceled.set()
                if interrupt is not None:
                    interrupt()
        finally:
            join()
        raise
    if errors:
        raise ValueError("; ".join(errors))
    return reduce(ledger)
