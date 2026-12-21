#!/usr/bin/env python3
"""Qualify a two-hour mixed-project soak and the release of its resources.

Four prepared real projects share one owned service. Ten agents in fixed
cohorts and a live editor follow a seeded schedule that is frozen before the
run: saved-file navigation, strict batches, native diagnostics, saved edits,
branch switches, a conflicting editor overlay, reattachment, worktree
replacement and idle eviction. Every semantic answer is compared with the
frozen oracle. A saved edit only appends to a file, so no oracle location
moves, and each edit must publish a successor generation. Diagnostics are
checked against a marker that a saved edit adds and removes.

After the active window every client detaches and the service idles for at
least ten minutes and past its retention TTL. Six equivalent 30-minute
cycles follow, each with the same idle, and the broker's memory after each
idle is judged against its memory after the window's idle, each taken as the
median of the idle's last three quiet samples. A short final
sequence then proves reactivation, and the shutdown must leave no owned
process or socket.
Resource series are judged against an envelope frozen from a matched run; no
envelope means no resource verdict.
"""

import argparse
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import random
import shlex
import shutil
import signal
import statistics
import subprocess
import sys
import tempfile
import threading
import time
import traceback

import acceptance_guard as guard
import acceptance_runtime as runtime_info
import acceptance_navigation as navigation
import acceptance_overlays as overlays
import acceptance_restart as restart
import acceptance_tailscale as tailscale
import acceptance_verdict
import oracle_test_scope
import scale
import scale_indexed_churn as churn
import scale_indexed_mcp as indexed_scale
import scale_request_path
import shared_index_oracle as oracle


CORPORA = ("kubernetes", "ptah-current", "etcd", "tailscale")
# The frozen agent distribution. Kubernetes stays index-only, so the native
# residency comes from the three smaller projects.
AGENTS = (("kubernetes", "indexed"), ("kubernetes", "indexed"), ("kubernetes", "indexed"),
          ("ptah-current", "indexed"), ("ptah-current", "hybrid"), ("ptah-current", "native"),
          ("etcd", "indexed"), ("etcd", "hybrid"), ("tailscale", "indexed"), ("tailscale", "hybrid"))
# The editor shares this agent's worktree, so its overlay conflicts with the
# agent's saved edits of the same file.
EDITOR_AGENT = 3
SEED = 256
QUALIFYING_SECONDS = 7200
MIN_IDLE_SECONDS = 600
IDLE_MARGIN_SECONDS = 120
TICK_SECONDS = 5
CYCLE_SECONDS = 1800
EDITOR_SECONDS = 30
SAMPLE_SECONDS = 60
FLUSH_SECONDS = 60
RECOVERY_SECONDS = 60
# A new or evicted context may rebuild its index before it answers.
LIFECYCLE_RECOVERY_SECONDS = 300
REQUEST_SECONDS = 120
# A worker that falls behind may finish its planned events this long after the
# window; events still left then are dropped and fail the schedule gate.
GRACE_SECONDS = 900
SERVICE_REQUEST_SECONDS = 120
API_EVERY = 5
WEIGHTS = {"indexed": (("query", 12), ("batch", 4), ("edit", 3), ("branch", 1)),
           "hybrid": (("query", 12), ("diagnostics", 3), ("edit", 4), ("branch", 1)),
           "native": (("diagnostics", 12), ("edit", 6), ("branch", 2))}
LIFECYCLE = ("reattach", "worktree", "idle")
RETRYABLE = {"not_ready"}
UNDEFINED = "goplsdSoakUndefined"
# Fixed identities and dates make the soak's commits, and so the workload
# digest an envelope is bound to, the same on every run.
REVISION_ENV = {"GIT_AUTHOR_NAME": "soak", "GIT_AUTHOR_EMAIL": "soak@example.invalid",
                "GIT_COMMITTER_NAME": "soak", "GIT_COMMITTER_EMAIL": "soak@example.invalid",
                "GIT_AUTHOR_DATE": "2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE": "2000-01-01T00:00:00Z"}
# A resource envelope allows its matched run's slope times the margin plus
# this fraction of the matched plateau per hour, so a flat reference is not a
# zero-tolerance gate.
SLOPE_FLOOR_FRACTION = .02
ENVELOPE_METRICS = ("memoryBytes", "processes", "indexSnapshots")
ENVELOPE_LIMITS = ("maxSlopePerHour", "maxPlateau", "maxIdle")
# A slope needs this many equivalent cycle medians, in the matched run and in the judged one.
MIN_CYCLES = 3
ENVELOPE_FORMAT = 2
# A judged run must state the same values as the reference run that froze its envelope.
BINDING = (("workloadSHA256", "workload"), ("store", "store mode"), ("hostClass", "host class"),
           ("memoryMetric", "memory metric"))
ENGINE_BINDING = (("archiveSHA256", "engine archive"), ("candidateRevision", "engine revision"),
                  ("candidateSHA256", "broker"), ("backendSHA256", "oracle"),
                  ("backendManifestSHA256", "oracle manifest"), ("sdkSHA256", "Go SDK"))
HOST_CLASS_FIELDS = ("target", "processor", "logicalCPUs", "filesystem")
# Absolute tolerances, so that one process or snapshot more in a median, or
# ordinary memory variance between matched runs, is not growth.
ABSOLUTE_FLOORS = {"memoryBytes": 64 << 20, "processes": 2, "indexSnapshots": 4}
# Three cycle medians cannot resolve a slow leak, so the broker's own memory is
# also compared between equivalent idle states. The Go runtime keeps span and
# collector metadata sized for the largest heap the process has reached, so the
# idle after the window's peak, not the idle after the warm-up, is the reference:
# after each of STEADY_CYCLES further equivalent cycles, growth beyond this plus
# what the index reports it retains fails. Warm-up to window ("cold to idle")
# growth and the live heap are reported beside it.
BROKER_RETENTION_BYTES = 32 << 20
STEADY_CYCLES = 6
# One sample of an idle can fall on periodic work that runs with no client,
# such as the gopls file cache collector, which walks the whole cache every five
# minutes while the process is active. The steady gate therefore judges the
# median of an idle's last IDLE_POINT_SAMPLES samples that hold no context,
# editor or request, for the window's idle and for each cycle's.
IDLE_POINT_SAMPLES = 3
RETAINED_INDEX_FIELDS = ("retainedGraphBytes", "retainedExternalBytes", "dependencyDeclarationCacheChargeBytes")


class Blocked(restart.Blocked):
    """The inputs or host cannot reach the state the soak needs."""


def derived_limits():
    """Derive the service budgets from the frozen topology, with headroom so normal load never evicts."""
    indexed = sum(cohort != "native" for _, cohort in AGENTS)
    native = sum(cohort != "indexed" for _, cohort in AGENTS) + 1
    replaced = 2
    contexts = indexed + native + replaced
    return {"indexedContexts": indexed, "nativeConsumers": native, "replacedWorktrees": replaced,
            "maxContexts": contexts + 4, "maxBackends": native + replaced + 1, "maxInitializing": 4,
            "maxPending": 256, "maxConcurrent": 16, "requestTimeoutSeconds": SERVICE_REQUEST_SECONDS}


def plan(duration, idle_ttl, seed=SEED):
    """Return the frozen schedule: per agent, (seconds, kind) in time order.

    Lifecycle events rotate through reattach, worktree replacement and idle
    eviction once per cycle, staggered by agent. An idle eviction keeps the
    agent detached for the TTL plus a margin, and no regular event is planned
    in that window. The editor's agent only reattaches, so the editor's
    worktree persists.
    """
    downtime = idle_ttl + IDLE_MARGIN_SECONDS
    schedule = []
    for index, (_, cohort) in enumerate(AGENTS):
        rng = random.Random(seed * 1000 + index)
        events, windows = [], []
        start = CYCLE_SECONDS / 2 + index * CYCLE_SECONDS / (2 * len(AGENTS))
        for cycle, moment in enumerate(range(int(start), int(duration), CYCLE_SECONDS)):
            kind = "reattach" if index == EDITOR_AGENT else LIFECYCLE[(index + cycle) % len(LIFECYCLE)]
            if kind == "idle":
                if moment + downtime >= duration:
                    continue
                windows.append((moment, moment + downtime))
            events.append((float(moment), kind))
        kinds, weights = zip(*WEIGHTS[cohort])
        moment = rng.uniform(0, TICK_SECONDS)
        while moment < duration:
            if not any(begin <= moment < end for begin, end in windows):
                events.append((round(moment, 3), rng.choices(kinds, weights)[0]))
            moment += rng.uniform(.5, 1.5) * TICK_SECONDS
        events.sort()
        schedule.append(events)
    return schedule


def plan_summary(schedule, duration, idle_ttl, store, inputs=None, steady=None):
    """Summarize the frozen workload; steady is (cycles, cycle seconds, cycle schedule)."""
    counts = {}
    for index, events in enumerate(schedule):
        cohort = AGENTS[index][1]
        for _, kind in events:
            key = f"{cohort}:{kind}"
            counts[key] = counts.get(key, 0) + 1
    frozen = {"seed": SEED, "agents": AGENTS, "editorAgent": EDITOR_AGENT, "durationSeconds": duration,
              "idleTTLSeconds": idle_ttl, "store": store, "limits": derived_limits(), "schedule": schedule,
              "apiEvery": API_EVERY, "tickSeconds": TICK_SECONDS, "cycleSeconds": CYCLE_SECONDS,
              # The corpus revisions, profiles and oracles are part of the workload.
              "inputs": inputs}
    summary = {}
    if steady is not None:
        cycles, seconds, cycle = steady
        frozen["steady"] = {"cycles": cycles, "cycleSeconds": seconds, "schedule": cycle}
        summary = {"steadyCycles": cycles, "steadyCycleSeconds": seconds,
                   "steadyEventsPerCycle": sum(len(events) for events in cycle)}
    digest = hashlib.sha256(json.dumps(frozen, sort_keys=True).encode()).hexdigest()
    return {"workloadSHA256": digest, "eventCounts": dict(sorted(counts.items())),
            "events": sum(len(events) for events in schedule), "limits": frozen["limits"], "seed": SEED,
            "agents": [{"corpus": corpus, "cohort": cohort} for corpus, cohort in AGENTS],
            "editorAgent": EDITOR_AGENT, "faultInjection": False, **summary}


def state_bytes(original, state, index):
    """Return the churn file's bytes in one state; every marked state only appends."""
    if state == "original":
        return original
    body = original.rstrip(b"\n") + b"\n\n// goplsd soak " + str(index).encode() + b"\n"
    if state in ("api", "branch"):
        body += b"func GoplsdSoakA" + str(index).encode() + b"() {}\n"
    elif state == "error":
        body += b"var _ = " + UNDEFINED.encode() + b"\n"
    elif state != "comment":
        raise ValueError(f"unknown churn state {state}")
    return body


def choose_files(answers, queries):
    """Pick the churn file and the overlay query from the frozen answers.

    The overlay query's single definition lies in another file than its
    point, so an overlay that shifts that file moves the editor's answer and
    nothing else. That file is also the churn file. Without such a query the
    first single-definition file is used and the overlay is unavailable.
    """
    fallback = None
    for query in sorted(queries, key=lambda item: item["id"]):
        found = answers.get(query["id"], {}).get("definition")
        if not found or len(found) != 1 or found[0][0] != "checkout" or found[0][1].startswith("vendor/"):
            continue
        target = found[0][1]
        if target != query["file"]:
            return target, query
        fallback = fallback or target
    return fallback, None


def shifted(expected, relative):
    """The oracle locations after one line is inserted above every declaration in relative."""
    return [[name, path, line + (path == relative), column, end_line + (path == relative), end_column]
            for name, path, line, column, end_line, end_column in expected]


def diagnostics_text(result):
    return "".join(item.get("text", "") for item in (result or {}).get("content") or [] if isinstance(item, dict))


def slope_per_hour(points):
    """Least-squares slope of (seconds, value) points, per hour."""
    if len(points) < 2:
        return None
    mean_t = statistics.fmean(t for t, _ in points)
    mean_v = statistics.fmean(v for _, v in points)
    spread = sum((t - mean_t) ** 2 for t, _ in points)
    if spread == 0:
        return None
    return sum((t - mean_t) * (v - mean_v) for t, v in points) / spread * 3600


def cycle_medians(samples, metric, cycle=CYCLE_SECONDS, warmup=1, cycles=None):
    """Median of a metric per equivalent cycle, skipping the warm-up and any partial cycle after the window."""
    buckets = {}
    for sample in samples:
        value = sample.get(metric)
        if value is not None:
            buckets.setdefault(int(sample["seconds"] // cycle), []).append(value)
    return [((number + .5) * cycle, statistics.median(values)) for number, values in sorted(buckets.items())
            if number >= warmup and (cycles is None or number < cycles)]


def observed_envelope(samples, idle, cycles=None):
    rows = {}
    for metric in ENVELOPE_METRICS:
        medians = cycle_medians(samples, metric, cycles=cycles)
        idle_values = [row[metric] for row in idle if row.get(metric) is not None]
        rows[metric] = {"cycles": len(medians), "slopePerHour": slope_per_hour(medians),
                        "plateau": max((value for _, value in medians), default=None),
                        "idle": statistics.median(idle_values[-3:]) if idle_values else None}
    return rows


def series_problem(observed):
    """Why a run's resource series can neither freeze nor be judged by an envelope, or None."""
    for metric in ENVELOPE_METRICS:
        row = (observed or {}).get(metric) or {}
        if type(row.get("cycles")) is not int or row["cycles"] < MIN_CYCLES:
            return f"too few equivalent cycles in the {metric} series"
        slope = row.get("slopePerHour")
        if type(slope) not in (int, float) or not math.isfinite(slope):
            return f"the {metric} slope is missing or not finite"
        if not acceptance_verdict.metric(row.get("plateau")) or not acceptance_verdict.metric(row.get("idle")):
            return f"the {metric} plateau or idle value is missing, negative or not finite"
    return None


def host_class(system):
    """The host facts matched runs share: platform, processor, CPUs, filesystem and memory in whole GiB.

    Rounding keeps a host whose reported memory moves by a few pages after a
    reboot in the same class.
    """
    system = system if isinstance(system, dict) else {}
    memory = system.get("memoryBytes")
    if not all(system.get(field) for field in HOST_CLASS_FIELDS) or type(memory) is not int or memory <= 0:
        return None
    facts = {field: system[field] for field in HOST_CLASS_FIELDS}
    return dict(facts, memoryGiB=round(memory / (1 << 30)))


def run_identity(result, store, metric_kind):
    """What binds an envelope to the run that froze it, and a judged run to that envelope.

    The native arm takes executables. The shared arm also binds the
    standalone archive, its revision, and the independent oracle and SDK.
    """
    extra = {}
    if "arm" in result:
        extra = {key: result.get(key) for key in ("arm", "archiveSHA256", "candidateRevision", "sdkSHA256")}
    return {**extra, "startedAt": result.get("startedAt"), "store": store,
            "workloadSHA256": (result.get("plan") or {}).get("workloadSHA256"), "memoryMetric": metric_kind,
            "hostClass": host_class(result.get("system")), "system": result.get("system"),
            "candidateSHA256": result.get("candidateSHA256"), "candidateVersion": result.get("candidateVersion"),
            "backendSHA256": result.get("backendSHA256"), "backendManifestSHA256": result.get("backendManifestSHA256"),
            "revisions": {name: row.get("revision") for name, row in (result.get("projects") or {}).items()}}


def binding_fields(identity):
    return BINDING + ENGINE_BINDING if "arm" in identity else BINDING


def unbound(identity):
    """Which binding value a run's identity lacks, or None."""
    if "arm" in identity and identity["arm"] != navigation.ENGINE_ARM:
        return "the run names an unknown engine arm"
    return next((f"the run does not state its {label}" for key, label in binding_fields(identity) if not identity.get(key)), None)


def envelope_problem(envelope):
    """Why an envelope cannot judge a run, or None; it must limit exactly the envelope metrics."""
    if not isinstance(envelope, dict) or envelope.get("format") != ENVELOPE_FORMAT:
        return f"the envelope is not a format {ENVELOPE_FORMAT} envelope"
    reference = envelope.get("reference")
    if not isinstance(reference, dict) or unbound(reference):
        return "the envelope does not identify its reference run"
    metrics = envelope.get("metrics")
    if not isinstance(metrics, dict) or set(metrics) != set(ENVELOPE_METRICS):
        return "the envelope must limit exactly " + ", ".join(ENVELOPE_METRICS)
    for metric, limit in metrics.items():
        if not isinstance(limit, dict) or not all(acceptance_verdict.metric(limit.get(key)) for key in ENVELOPE_LIMITS):
            return f"the envelope's {metric} maxima are missing, negative or not finite"
    return None


def envelope_from(observed, identity, margin):
    if not acceptance_verdict.metric(margin) or margin < 1:
        raise Blocked("the envelope margin must be finite and at least one")
    problem = series_problem(observed) or unbound(identity)
    if problem:
        raise Blocked(f"the matched run cannot freeze an envelope: {problem}")
    limits = {}
    for metric in ENVELOPE_METRICS:
        row = observed[metric]
        floor = ABSOLUTE_FLOORS[metric]
        limits[metric] = {"maxSlopePerHour": max(row["slopePerHour"], 0) * margin
                          + max(row["plateau"] * SLOPE_FLOOR_FRACTION, floor),
                          "maxPlateau": row["plateau"] * margin + floor, "maxIdle": row["idle"] * margin + floor}
    return {"format": ENVELOPE_FORMAT, "reference": identity, "margin": margin,
            "slopeFloorFraction": SLOPE_FLOOR_FRACTION, "absoluteFloors": ABSOLUTE_FLOORS, "metrics": limits}


def resource_verdict(observed, envelope, identity):
    """Judge the series against a frozen envelope; anything malformed, unmatched or incomplete is BLOCKED."""
    if envelope is None:
        return "BLOCKED", "no frozen resource envelope"
    problem = envelope_problem(envelope) or unbound(identity)
    if problem:
        return "BLOCKED", problem
    if envelope["reference"].get("arm") != identity.get("arm"):
        return "BLOCKED", "the envelope was frozen for another engine arm"
    for key, label in binding_fields(identity):
        if envelope["reference"][key] != identity[key]:
            return "BLOCKED", f"the envelope was frozen for another {label}"
    problem = series_problem(observed)
    if problem:
        return "BLOCKED", problem
    problems = []
    for metric in ENVELOPE_METRICS:
        row, limit = observed[metric], envelope["metrics"][metric]
        if row["slopePerHour"] > limit["maxSlopePerHour"]:
            problems.append(f"{metric} grows {row['slopePerHour']:.0f}/h, over {limit['maxSlopePerHour']:.0f}/h")
        if row["plateau"] > limit["maxPlateau"]:
            problems.append(f"{metric} plateau {row['plateau']:.0f} exceeds {limit['maxPlateau']:.0f}")
        if row["idle"] > limit["maxIdle"]:
            problems.append(f"{metric} after idle {row['idle']:.0f} exceeds {limit['maxIdle']:.0f}")
    return ("FAIL", "; ".join(problems)) if problems else ("PASS", None)


def broker_bytes(raw):
    """The broker process's own memory, without its backends, where the sampler attributes it."""
    roles = (raw or {}).get("pssByRoleBytes") or (raw or {}).get("physicalFootprintByRoleBytes") or {}
    return roles.get("broker")


def broker_retention(baseline, settled):
    before, after = (baseline or {}).get("brokerBytes"), (settled or {}).get("brokerBytes")
    if before is None or after is None:
        return {"status": "BLOCKED", "reason": "the broker's own memory was not measured at both idle points"}
    reported = max(0, ((settled or {}).get("retainedIndexBytes") or 0) - ((baseline or {}).get("retainedIndexBytes") or 0))
    allowance = BROKER_RETENTION_BYTES + reported
    return {"status": "FAIL" if after - before > allowance else "PASS", "baselineBytes": before, "idleBytes": after,
            "growthBytes": after - before, "allowedGrowthBytes": allowance,
            "indexAfterIdle": {key: settled.get(key) for key in (
                "indexSnapshots", "artifactEntries", "recentArtifacts", "checkouts")}}


def idle_point(settled, samples):
    """Return the settled sample with the broker's memory taken as the median of the idle's last quiet samples.

    Fewer than IDLE_POINT_SAMPLES quiet, attributed samples leave the point unmeasured.
    """
    if not settled:
        return settled
    quiet = [sample for sample in samples or ()
             if not (sample.get("contexts") or sample.get("editors") or sample.get("pending") or sample.get("active"))
             and sample.get("brokerBytes") is not None][-IDLE_POINT_SAMPLES:]
    if len(quiet) < IDLE_POINT_SAMPLES:
        return {**settled, "brokerBytes": None, "idleSampleSeconds": [sample.get("seconds") for sample in quiet]}
    return {**settled, "brokerBytes": statistics.median_high(sample["brokerBytes"] for sample in quiet),
            "retainedIndexBytes": statistics.median_high(sample.get("retainedIndexBytes") or 0 for sample in quiet),
            "idleSampleSeconds": [sample.get("seconds") for sample in quiet],
            "idleSampleBytes": [sample["brokerBytes"] for sample in quiet]}


def stop_group(process):
    """Kill what is left of a process started in its own session, and reap the leader."""
    if hasattr(os, "killpg"):
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass  # the group has already exited
    elif process.poll() is None:
        process.kill()
    process.wait()


def steady_retention(reference, cycles, required=STEADY_CYCLES):
    """Judge the idle after each equivalent cycle against the idle after the window."""
    if (reference or {}).get("brokerBytes") is None:
        return {"status": "BLOCKED", "reason": "the broker's own memory was not measured after the window's idle"}
    rows, unmeasured = [], []
    for number, settled in enumerate(cycles, 1):
        row = broker_retention(reference, settled)
        if row["status"] == "BLOCKED":
            unmeasured.append(number)
            rows.append({"cycle": number, "status": "BLOCKED"})
            continue
        rows.append({"cycle": number, **{key: row[key] for key in ("status", "idleBytes", "growthBytes",
                                                                  "allowedGrowthBytes", "indexAfterIdle")},
                     **{key: settled[key] for key in ("idleSampleSeconds", "idleSampleBytes") if key in settled}})
    gate = {"baselineBytes": reference["brokerBytes"], "cycles": rows, "requiredCycles": required,
            **{"baseline" + key[0].upper() + key[1:]: reference[key]
               for key in ("idleSampleSeconds", "idleSampleBytes") if key in reference}}
    # A measured failure decides the gate even when a later cycle was not measured.
    if any(row["status"] == "FAIL" for row in rows):
        return {"status": "FAIL", **gate}
    if unmeasured:
        return {"status": "BLOCKED", "reason": f"the broker's own memory was not measured after cycles {unmeasured}",
                **gate}
    if len(rows) < required or required < 1:
        return {"status": "BLOCKED", "reason": f"{len(rows)} of {required} equivalent cycles reached their idle", **gate}
    return {"status": "PASS", **gate}


def live_heap(point, settled):
    runtime = (settled or {}).get("runtime") or {}
    return {"point": point, "brokerBytes": (settled or {}).get("brokerBytes"),
            **{key: runtime.get(key) for key in ("heapLiveBytes", "goroutines", "metadataBytes", "heapReleasedBytes",
                                                 "totalBytes")}}


def broker_memory(result, baseline_samples, window_samples):
    """Report what the retention gate does not judge: cold-to-idle growth, peaks and the live heap.

    The peaks are the highest sampled values, not process high-water marks.
    The warm-up is sampled only at its two topology checks and its idle.
    """
    cold = (result.get("idleBaseline") or {}).get("settled")
    window = result.get("idleSettled")
    cycles = result.get("steadyCycles") or []
    cold_to_idle = broker_retention(cold, window)
    status = cold_to_idle.pop("status")
    cold_to_idle["withinAllowance"] = None if status == "BLOCKED" else status == "PASS"
    peak = lambda rows: max((row.get("brokerBytes") or 0 for row in rows), default=None) or None
    warm_up = (result.get("topologies") or [])[:2] + list(baseline_samples)
    points = [live_heap("warm-up idle", cold), live_heap("window idle", window),
              *(live_heap(f"cycle {row['cycle']} idle", row.get("settled")) for row in cycles)]
    return {"coldToIdle": cold_to_idle,
            "sampledPeakBrokerBytes": {"warmUp": peak(warm_up), "window": peak(window_samples),
                                       "cycles": [row.get("peakBrokerBytes") for row in cycles]},
            "liveHeap": points}


def schedule_complete(schedule, agent_events):
    """Every agent and the editor must account for their scheduled operations."""
    agents = (schedule or {}).get("agents") or {}
    if set(agents) != {str(index) for index in range(len(AGENTS))}:
        return False
    for row in [*agents.values(), schedule.get("editor")]:
        if (not row or type(row.get("planned")) is not int or type(row.get("executed")) is not int
                or row["planned"] < 0 or row["planned"] != row["executed"]):
            return False
    return sum(row["planned"] for row in agents.values()) == agent_events


def reduce(gates):
    statuses = [gate["status"] for gate in gates.values()]
    if "FAIL" in statuses:
        return "FAIL"
    if "BLOCKED" in statuses:
        return "BLOCKED"
    return "PASS"


class Ledger:
    """Thread-safe counts, latencies and failures for the measured run."""

    def __init__(self):
        self.lock = threading.Lock()
        self.counts = {}
        self.latencies = {}
        self.failures = []
        self.events = []
        self.generations = {}

    def count(self, cohort, kind, outcome, elapsed_ms=None):
        key = f"{cohort}:{kind}"
        with self.lock:
            row = self.counts.setdefault(key, {})
            row[outcome] = row.get(outcome, 0) + 1
            if elapsed_ms is not None and outcome == "ok":
                self.latencies.setdefault(key, []).append(elapsed_ms)

    def fail(self, category, agent, kind, detail):
        with self.lock:
            self.failures.append({"category": category, "agent": agent, "kind": kind, "detail": detail,
                                  "at": time.time()})

    def event(self, row):
        with self.lock:
            self.events.append(row)

    def generation(self, agent, identity):
        """Record an identity; return False if its generation went backwards."""
        if not identity or not identity.get("contextId") or type(identity.get("generation")) is not int:
            return True
        key = (agent, identity["contextId"])
        with self.lock:
            previous = self.generations.get(key, 0)
            self.generations[key] = max(previous, identity["generation"])
        return identity["generation"] >= previous

    def report(self, seconds):
        with self.lock:
            latency = {}
            for key, values in self.latencies.items():
                ordered = sorted(values)
                latency[key] = {"count": len(ordered), "p50Ms": ordered[len(ordered) // 2],
                                "p95Ms": ordered[min(len(ordered) - 1, int(len(ordered) * .95))], "maxMs": ordered[-1]}
            throughput = {key: row.get("ok", 0) / seconds for key, row in self.counts.items()} if seconds else {}
            return {"counts": json.loads(json.dumps(self.counts)), "latency": latency,
                    "okPerSecond": throughput, "failures": list(self.failures)}


class Project:
    """One prepared corpus bound to its frozen oracle."""

    def __init__(self, soak, corpus, prepared, scope_path, oracle_path):
        self.corpus = corpus
        self.prepared = prepared.resolve(strict=True)
        self.scope_path = scope_path.resolve(strict=True)
        self.oracle_path = oracle_path.resolve(strict=True)
        self.repository = (self.prepared / "repository").resolve(strict=True)
        self.record = json.loads(self.oracle_path.read_text(encoding="utf-8"))
        self.spec = json.loads(self.scope_path.read_text(encoding="utf-8"))
        if self.spec.get("indexedAdmission"):
            raise Blocked(f"{corpus}: the profile is refused by indexed admission")
        roots = self.spec["original"]["roots"]
        if set(roots) != {"checkout"} or Path(roots["checkout"]).resolve() != self.repository:
            raise Blocked(f"{corpus}: the soak needs a profile rooted at the repository")
        args = soak.args
        args.prepared, args.oracle, args.scope = self.prepared, self.oracle_path, self.scope_path
        self.source, self.queries = restart.verify_inputs(args, self.record, self.prepared, self.scope_path)
        if self.source["corpus"] != corpus:
            raise Blocked(f"{corpus}: the prepared corpus is {self.source['corpus']}")
        self.revision = self.source["revision"]
        work = soak.work / ("env-" + corpus)
        work.mkdir()
        env, self.fixed = oracle.campaign_environment(args.go, self.spec, work, args.timeout)
        roots, env, patterns = oracle.campaign_scope(self.spec["original"], env, work / "build")
        oracle.verify_prepared_checkout(self.repository, self.source, env)
        with guard.read_only_checkout(self.repository) as observed:
            if observed["beforeSHA256"] != self.record["checkouts"]["source"]["afterSHA256"]:
                raise Blocked(f"{corpus}: source bytes do not match the independent oracle")
            scope = oracle_test_scope.Scope(roots, self.fixed)
            packages = oracle_test_scope.graph(args.go, roots["checkout"], dict(env, GOCACHE=str(work / "scope")),
                                               patterns, self.spec["tags"], args.timeout, tests=self.spec["indexTests"])
            self.selected = scope.selected_sources(packages, self.spec["indexTests"])
            # Selected files reached through an in-checkout symlink, such as
            # etcd's client/v3 examples that link into tests/, stay valid in
            # every worktree. Keep them relative so each worktree can rebind them.
            self.aliases = sorted((scope.root_relative(alias), scope.root_relative(physical))
                                  for alias, physical in scope.selected_aliases.items())
            if any(name == corpus and cohort != "indexed" for name, cohort in AGENTS):
                check_native_inputs(args.go, roots["checkout"], dict(env, GOCACHE=str(work / "native")),
                                    self.spec["tags"], args.timeout, corpus)
        self.observed = observed
        self.answers = self.record["answers"]
        self.churn, self.overlay = choose_files(self.answers, self.queries)
        if self.churn is None:
            raise Blocked(f"{corpus}: no frozen definition names a file the soak can append to")
        self.committed = self.spec["original"]["workspace"] != "off"
        self.module_cache = self.spec["moduleCache"]
        self.base = self.base_commit(soak.git_env, args.timeout)
        self.verified = False

    def base_commit(self, env, timeout):
        """Commit the prepared checkout's bytes as the worktrees' starting point.

        Preparation may stage a profile patch or add a file such as go.work.sum.
        A copy of the index takes them all, and only objects are written, so the
        prepared checkout and its index stay as the oracle saw them. A clean
        checkout yields the pinned revision itself.
        """
        def git(*words, index=None):
            extra = dict(REVISION_ENV, GIT_INDEX_FILE=str(index)) if index else REVISION_ENV
            return subprocess.run(["git", "-C", str(self.repository), *words], env=dict(env, **extra),
                                  check=True, capture_output=True, text=True, timeout=timeout).stdout.strip()

        if git("rev-parse", "HEAD") != self.revision:
            raise Blocked(f"{self.corpus}: the prepared checkout is not at the pinned revision")
        with tempfile.TemporaryDirectory(prefix="goplsd-soak-index-") as scratch:
            index = Path(scratch) / "index"
            shutil.copyfile(Path(git("rev-parse", "--absolute-git-dir")) / "index", index)
            git("add", "--all", index=index)
            tree = git("write-tree", index=index)
        if tree == git("rev-parse", "HEAD^{tree}"):
            return self.revision
        return git("commit-tree", tree, "-p", self.revision, "-m", "soak base")

    def config(self, path):
        """Register the repository; Git discovery adds the soak's worktrees to it."""
        spec = self.spec
        goos, goarch = spec["target"].split("/")
        profile = {"goos": goos, "goarch": goarch, "cgo": str(int(spec["cgo"])),
                   # A committed go.work is found per worktree; an absolute
                   # path would bind every worktree to the main checkout's.
                   "gowork": "" if self.committed else "off",
                   "indexTests": spec["indexTests"], "tags": spec["tags"],
                   "buildFlags": ["-mod=" + spec["moduleMode"]],
                   "env": dict(spec.get("compilerEnvironment", {}), GOMODCACHE=self.module_cache)}
        if "mcpTools" in spec:
            profile["settings"] = {"mcpTools": spec["mcpTools"]}
        scale.dump(path, {"root": str(self.repository), "discovery": "git",
                          "directoryFilters": spec.get("directoryFilters", []), "profiles": {"default": profile}})

    def binding(self):
        return {"corpus": self.corpus, "revision": self.revision, "scopeSHA256": scale.digest(self.scope_path),
                "oracleSHA256": scale.digest(self.oracle_path), "checkout": self.observed, "churnFile": self.churn,
                "overlayQuery": self.overlay["id"] if self.overlay else None, "queries": len(self.queries),
                "workspace": "per-worktree go.work" if self.committed else "off", "base": self.base}


class Worker:
    """One agent: its worktree, connection, churn state and schedule."""

    def __init__(self, soak, index):
        self.soak, self.index = soak, index
        self.corpus, self.cohort = AGENTS[index]
        self.project = soak.projects[self.corpus]
        self.cycle, self.edits, self.rotation = 0, 0, 0
        self.root = self.scope = self.agent = self.identity = None
        self.state = "original"
        self.branch = f"soak-a{index:02}"
        self.maximum = None
        self.retired = []
        self.planned = self.executed = 0

    @property
    def churn_path(self):
        return self.root / self.project.churn

    def git(self, *words, env=None):
        command = ["git", "-C", str(self.root), *words]
        subprocess.run(command, env=dict(self.soak.git_env, **(env or {})), check=True, timeout=self.soak.args.timeout,
                       stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)

    def create_worktree(self):
        self.root = self.soak.work / "trees" / f"a{self.index:02}-{self.cycle}"
        self.root.parent.mkdir(exist_ok=True)
        subprocess.run(["git", "-C", str(self.project.repository), "worktree", "add", "--quiet", "--detach",
                        str(self.root), self.project.base], env=self.soak.git_env, check=True,
                       timeout=self.soak.args.timeout, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        self.root = self.root.resolve(strict=True)
        if not self.project.verified:
            # Later worktrees of the same commit hold the same bytes.
            if guard.snapshot_checkout(self.root)["sha256"] != self.project.record["checkouts"]["source"]["afterSHA256"]:
                raise Blocked(f"{self.corpus}: a soak worktree differs from the checkout the oracle saw")
            self.project.verified = True
        self.scope = oracle_test_scope.Scope({"checkout": self.root}, self.project.fixed)
        self.scope.selected_aliases = worktree_aliases(self.root, self.project.aliases)
        self.original = self.churn_path.read_bytes()
        self.state = "original"
        if self.cycle == 0:
            # The branch commits the api state; switching to it and back is a
            # bounded source change that moves no oracle location.
            self.git("checkout", "--quiet", "-B", self.branch)
            self.churn_path.write_bytes(state_bytes(self.original, "branch", self.index))
            self.git("commit", "--quiet", "--no-verify", "-am", "soak branch", env=REVISION_ENV)
            self.git("checkout", "--quiet", "--detach", self.project.base)

    def remove_worktree(self):
        subprocess.run(["git", "-C", str(self.project.repository), "worktree", "remove", "--force", str(self.root)],
                       env=self.soak.git_env, check=True, timeout=self.soak.args.timeout,
                       stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)

    def selection(self):
        if self.cohort == "indexed":
            return ["--root", self.root, "--indexed"]
        if self.cohort == "hybrid":
            return ["--root", self.root, "--hybrid", "--profile", "default"]
        return ["--root", self.root, "--profile", "default"]

    def attach(self, budget=LIFECYCLE_RECOVERY_SECONDS):
        deadline = time.monotonic() + budget
        while True:
            agent = overlays.Agent(self.soak.args, self.soak.runtime, self.soak.env, self.root, self.selection())
            refused = agent.open()
            if refused is None:
                break
            agent.close()
            # docs/runtime.md: an initialization that outlasts its deadline is
            # retried through a new goplsd mcp; the daemon keeps the build.
            if refused not in ("timeout", "not_ready") or time.monotonic() >= deadline:
                raise Unexpected("refusal", f"{self.corpus} {self.cohort} attach refused: {refused}")
            self.soak.ledger.count(self.cohort, "attach", "retried")
        self.soak.own(agent.proc.pid)
        self.soak.tree.add(agent.proc.pid, "agent")
        self.agent = agent
        if self.cohort == "indexed" and self.maximum is None:
            catalog = agent.peer.call("tools/list", {})
            tools = (catalog or {}).get("tools") or []
            tool = next((item for item in tools if isinstance(item, dict) and item.get("name") == "goplsd_index_batch"),
                        None)
            maximum = ((tool or {}).get("inputSchema") or {}).get("properties", {}).get("queries", {}).get("maxItems")
            if type(maximum) is not int or maximum <= 0:
                raise Unexpected("unhandled", "the indexed catalog lacks a positive batch limit")
            self.maximum = maximum

    def detach(self):
        if self.agent is not None:
            agent, self.agent = self.agent, None
            agent.close()
            self.soak.tree.exited(agent.proc.pid, "agent")

    def write(self, state):
        self.churn_path.write_bytes(state_bytes(self.original, state, self.index))
        self.state = state

    def arguments(self, query, operation):
        offset, _ = oracle.query_point(self.root, query)
        arguments = {"uri": (self.root / query["file"]).as_uri(), "byteOffset": offset}
        if operation == "references":
            arguments["includeDeclaration"] = query["includeDeclaration"]
        return arguments

    def expected(self, query, operation):
        return self.project.answers[query["id"]][operation]

    def locations(self, found):
        if found == []:
            return []
        if not isinstance(found, list):
            raise Unexpected("wrong", "an answer lacked its locations")
        try:
            return [list(span) for span in navigation.normalized_locations(self.scope, self.project.selected, found)]
        except oracle_test_scope.TestScopeBlocked as error:
            raise Unexpected("cross-worktree", f"a location lies outside this worktree: {error}") from error
        except ValueError as error:
            raise Unexpected("wrong", f"an answer location is outside the selected profile: {error}") from error

    def call(self, name, arguments):
        """Send one tool call; return (kind, code, result, elapsed ms). A closed stream is a crash."""
        if self.agent is None:
            # A previous recovery could not attach. Fail this call and let
            # the event loop recover for the next event without retrying it.
            raise Unexpected("refusal", f"{name} was not sent because the {self.cohort} agent is not attached")
        started = time.monotonic()
        (kind, code, result), closed = self.agent.tool(name, arguments, REQUEST_SECONDS)
        elapsed = (time.monotonic() - started) * 1000
        if kind == "closed" or closed:
            raise Unexpected("crash", f"the {self.cohort} agent stream closed during {name}")
        if kind == "timeout":
            raise Unexpected("refusal", f"{name} had no reply within {REQUEST_SECONDS} s")
        return kind, code, result, elapsed

    def recovering(self, name, arguments, kind_label, budget=RECOVERY_SECONDS):
        """Retry only typed not_ready replies, within the recovery budget."""
        deadline = time.monotonic() + budget
        retries = 0
        while True:
            kind, code, result, elapsed = self.call(name, arguments)
            if kind == "ok":
                self.soak.ledger.count(self.cohort, kind_label, "ok", elapsed)
                return result, retries
            if code in RETRYABLE and time.monotonic() < deadline:
                retries += 1
                self.soak.ledger.count(self.cohort, kind_label, "retried")
                time.sleep(.5)
                continue
            self.soak.ledger.count(self.cohort, kind_label, f"refused:{code}")
            raise Unexpected("refusal", f"{name} was refused with {code}")

    def identity_of(self, result):
        context = (result.get("_meta") or {}).get(indexed_scale.CONTEXT_META) or {}
        if self.cohort == "indexed" and context.get("fresh") is not True:
            raise Unexpected("stale", "a latest saved-file answer was not marked fresh")
        return context.get("identity") or {}

    def check_identity(self, identity, after_change):
        if not self.soak.ledger.generation(self.index, identity):
            raise Unexpected("stale", f"generation went back to {identity.get('generation')}")
        previous = self.identity
        # Lifecycle events and recovery clear the identity first; any other
        # change means the context was evicted or replaced under an attached agent.
        if previous and identity and identity.get("contextId") != previous.get("contextId"):
            raise Unexpected("retention", "the attached agent's context was replaced outside a lifecycle event")
        if (after_change and previous and identity and identity.get("contextId") == previous.get("contextId")
                and identity.get("generation", 0) <= previous.get("generation", 0)):
            raise Unexpected("stale", "a saved change did not publish a successor generation")
        if identity:
            self.identity = identity

    def navigate(self, query, operation, after_change=False, budget=RECOVERY_SECONDS):
        prefix = "goplsd_index_" if self.cohort == "indexed" else "goplsd_"
        result, retries = self.recovering(prefix + operation, self.arguments(query, operation), "query", budget)
        payload = result.get("structuredContent") or {}
        engine = payload.get("engine")
        if self.cohort == "hybrid" and engine == navigation.fallback_engine(self.soak.args.engine):
            self.soak.ledger.count(self.cohort, "query", "fallback")
        elif engine != "shared-index":
            raise Unexpected("wrong", f"{operation} used engine {engine}")
        try:
            found = self.locations(payload.get("locations"))
        except Unexpected as error:
            raise Unexpected(error.category, f"{self.corpus} {self.cohort} {query['id']} {operation} "
                                             f"via {engine}: {error}") from error
        if found != self.expected(query, operation):
            overlay = self.soak.overlay_active.is_set() and self.index == EDITOR_AGENT
            raise Unexpected("wrong", f"{query['id']} {operation} differs from the oracle"
                                      + (" while the editor overlay was active" if overlay else ""))
        if engine == "shared-index":
            self.check_identity(self.identity_of(result), after_change)
        if self.index == EDITOR_AGENT and self.soak.overlay_active.is_set() and query is self.project.overlay:
            self.soak.ledger.count("editor", "isolation", "ok")
        return retries

    def next_query(self):
        queries = self.project.queries
        if self.index == EDITOR_AGENT and self.project.overlay is not None and self.rotation % 2 == 0:
            query = self.project.overlay
        else:
            query = queries[self.rotation % len(queries)]
        self.rotation += 1
        return query, query["operations"][self.rotation % len(query["operations"])]

    def verify(self, after_change, budget=RECOVERY_SECONDS):
        """The check after any change: navigation for index cohorts, diagnostics for the native one."""
        if self.cohort == "native":
            self.diagnose(expect_marker=False, budget=budget)
            return
        query, operation = self.next_query()
        self.navigate(query, operation, after_change=after_change, budget=budget)

    def batch(self):
        work = [(query, operation) for query in self.project.queries for operation in query["operations"]]
        for start in range(0, len(work), self.maximum):
            chunk = work[start:start + self.maximum]
            requests = [dict(self.arguments(query, operation), operation=operation) for query, operation in chunk]
            result, _ = self.recovering("goplsd_index_batch", {"queries": requests}, "batch")
            payload = result.get("structuredContent") or {}
            if payload.get("engine") != "shared-index" or payload.get("coverage") != "complete":
                raise Unexpected("wrong", "a strict batch lacked complete shared-index coverage")
            results = payload.get("results") or []
            if len(results) != len(chunk):
                raise Unexpected("wrong", "a strict batch returned a different number of results")
            for (query, operation), row in zip(chunk, results, strict=True):
                try:
                    found = self.locations(row.get("locations"))
                except Unexpected as error:
                    raise Unexpected(error.category, f"{self.corpus} {self.cohort} batch {query['id']} {operation}: {error}") from error
                if found != self.expected(query, operation):
                    raise Unexpected("wrong", f"batch {query['id']} {operation} differs from the oracle")
            self.check_identity(self.identity_of(result), False)

    def diagnose(self, expect_marker, budget=RECOVERY_SECONDS):
        result, _ = self.recovering("go_diagnostics", {"files": [str(self.churn_path)]}, "diagnostics", budget)
        present = UNDEFINED in diagnostics_text(result)
        if present != expect_marker:
            raise Unexpected("stale", "diagnostics " + ("lacked" if expect_marker else "still reported")
                             + " the saved undefined name")

    def diagnostics_event(self):
        before = self.state
        self.write("error")
        self.diagnose(expect_marker=True)
        self.write(before)
        self.diagnose(expect_marker=False)

    def edit(self):
        if self.state == "original":
            self.edits += 1
            self.write("api" if self.edits % API_EVERY == 0 else "comment")
        else:
            self.write("original")
        self.verify(after_change=True)

    def branch_event(self):
        if self.state != "original":
            self.write("original")
            self.verify(after_change=True)
        self.git("checkout", "--quiet", self.branch)
        self.state = "branch"
        try:
            self.verify(after_change=True)
        finally:
            # A failed check must not leave the worktree on the branch: the next
            # branch event would check out nothing and wait for a successor
            # generation that no change can publish.
            self.git("checkout", "--quiet", "--force", "--detach", self.project.base)
            self.state = "original"
        self.verify(after_change=True)

    def reattach(self):
        self.detach()
        self.identity = None
        self.attach()
        self.verify(after_change=False, budget=LIFECYCLE_RECOVERY_SECONDS)

    def replace_worktree(self):
        self.detach()
        if self.identity:
            self.retired.append((self.identity.get("contextId"), time.monotonic()))
        self.remove_worktree()
        self.cycle += 1
        self.identity = None
        self.create_worktree()
        self.attach()
        self.verify(after_change=False, budget=LIFECYCLE_RECOVERY_SECONDS)

    def idle(self):
        self.detach()
        last = (self.identity or {}).get("contextId")
        if self.soak.stop.wait(self.soak.args.idle_ttl + IDLE_MARGIN_SECONDS):
            return
        if last:
            contexts = self.soak.status()["manager"].get("contexts") or []
            if any(row.get("contextId") == last for row in contexts):
                raise Unexpected("retention", "an idle context outlived its TTL and margin")
            self.soak.ledger.count(self.cohort, "idle", "evicted")
        self.identity = None
        self.attach()
        self.verify(after_change=False, budget=LIFECYCLE_RECOVERY_SECONDS)

    def run(self, events, started, hard_stop):
        handlers = {"query": lambda: self.navigate(*self.next_query()), "batch": self.batch,
                    "diagnostics": self.diagnostics_event, "edit": self.edit, "branch": self.branch_event,
                    "reattach": self.reattach, "worktree": self.replace_worktree, "idle": self.idle}
        self.planned, self.executed = len(events), 0
        for planned, kind in events:
            if self.soak.stop.wait(max(0, started + planned - time.monotonic())) or time.monotonic() >= hard_stop:
                break
            begun = time.monotonic()
            outcome = "ok"
            try:
                handlers[kind]()
            except Unexpected as error:
                outcome = error.category
                self.soak.ledger.fail(error.category, self.index, kind, str(error))
                if error.category == "crash" or self.agent is None:
                    self.recover()
            except Exception as error:  # every failure is recorded; the schedule goes on.
                outcome = "unhandled"
                self.soak.ledger.fail("unhandled", self.index, kind,
                                      f"{scale.failure_reason(error)}; {traceback.format_exc(limit=3)}")
                self.recover()
            self.executed += 1
            self.soak.ledger.event([round(planned, 3), round(begun - started, 3), self.index, kind, outcome,
                                    round((time.monotonic() - begun) * 1000, 1)])

    def recover(self):
        """Reattach after a failure so one fault does not silence the rest of the schedule."""
        if self.soak.stop.is_set():
            return
        try:
            self.detach()
        except Exception:  # a broken connection may fail to close.
            self.agent = None
        self.identity = None
        try:
            self.attach()
        except Unexpected as error:
            self.soak.ledger.fail(error.category, self.index, "recover", str(error))
        except Exception as error:  # recorded; the next event reports the state again.
            self.soak.ledger.fail("crash", self.index, "recover", scale.failure_reason(error))


def check_native_inputs(go, root, env, tags, timeout, corpus):
    """Check offline that every package of each main module loads, as goplsd's native attach does.

    Native and hybrid agents attach through a whole-module package preflight
    (docs/development.md, --native-preflight), so a profile prepared only for
    the indexed selection would refuse them with module_inputs_unavailable
    until the setup timeout.
    """
    root = Path(root).resolve(strict=True)
    listing = ["list", "-e", "-json=ImportPath,Error,DepsErrors,Incomplete", "-tags=" + ",".join(tags), "./..."]
    try:
        modules = [Path(row["Dir"]).resolve(strict=True)
                   for row in oracle_test_scope.go_json(go, ["list", "-m", "-json"], root, env, timeout, "main modules")
                   if row.get("Main")]
        for module in modules:
            for row in oracle_test_scope.go_json(go, listing, module, env, timeout, "native package inputs"):
                if row.get("Error") or row.get("DepsErrors") or row.get("Incomplete"):
                    where = module.relative_to(root).as_posix() if module.is_relative_to(root) else module.name
                    raise Blocked(f"{corpus}: native and hybrid agents need whole-module offline inputs, which are "
                                  f"missing in {where}; prepare the profile with --native-preflight")
    except oracle_test_scope.TestScopeBlocked as error:
        raise Blocked(f"{corpus}: {error}") from error


def worktree_aliases(root, aliases):
    """Rebind the main checkout's selected symlink aliases to one worktree.

    Only aliases inside the checkout root carry over. Each must still resolve
    to the same relative file in this worktree, so a link that escapes to the
    main checkout is not accepted.
    """
    bound = {}
    for (alias_root, alias), (physical_root, physical) in aliases:
        if alias_root != "checkout" or physical_root != "checkout":
            continue
        path, target = root / alias, root / physical
        if path.resolve(strict=True) != target.resolve(strict=True):
            raise Blocked(f"a selected symlink resolves differently in a worktree: {alias}")
        bound[path] = target.resolve(strict=True)
    return bound


class Unexpected(Exception):
    def __init__(self, category, message):
        super().__init__(message)
        self.category = category


class EditorLoop:
    """The live editor: a conflicting overlay on the churn file of the agent it shares a worktree with."""

    def __init__(self, soak, worker):
        self.soak, self.worker = soak, worker
        self.project = worker.project
        self.query = self.project.overlay
        self.editor = None
        self.planned = self.executed = 0

    def open(self):
        self.editor = overlays.Editor(self.soak.args, self.soak.runtime, self.soak.env, self.worker.root, "soak-editor")
        self.soak.own(self.editor.proc.pid)
        self.soak.tree.add(self.editor.proc.pid, "editor")
        self.editor.initialize()

    def close(self):
        if self.editor is not None:
            editor, self.editor = self.editor, None
            editor.close()
            self.soak.tree.exited(editor.proc.pid, "editor")

    def definition(self):
        _, position = oracle.query_point(self.worker.root, self.query)
        reply = self.editor.peer.call("textDocument/definition", {
            "textDocument": {"uri": (self.worker.root / self.query["file"]).as_uri()}, "position": position})
        found = reply if isinstance(reply, list) else [reply] if reply else []
        rows = []
        for item in found:
            path = Path(oracle.location_path(item)).resolve()
            if not path.is_relative_to(self.worker.root):
                raise Unexpected("cross-worktree", "the editor answered from another checkout")
            interval = item.get("targetSelectionRange") or item["range"]
            rows.append(["checkout", path.relative_to(self.worker.root).as_posix(), interval["start"]["line"],
                         interval["start"]["character"], interval["end"]["line"], interval["end"]["character"]])
        return sorted(rows)

    def cycle(self):
        relative = self.project.churn
        disk = (self.worker.root / relative).read_text(encoding="utf-8")
        package_end = disk.index("\n", disk.index("package ")) + 1
        overlay = disk[:package_end] + "// goplsd soak overlay\n" + disk[package_end:]
        expected = self.worker.expected(self.query, "definition")
        self.editor.open(relative, disk)
        try:
            self.editor.change(relative, overlay)
            self.soak.overlay_active.set()
            if self.definition() != shifted(expected, relative):
                raise Unexpected("wrong", "the editor's definition ignored its own overlay")
            if self.soak.stop.wait(EDITOR_SECONDS / 2):
                return
        finally:
            self.soak.overlay_active.clear()
            if relative in self.editor.versions:
                self.editor.close_document(relative)
        if self.definition() != expected:
            raise Unexpected("stale", "the editor kept a discarded overlay")

    def run(self, started, duration, hard_stop):
        self.planned, self.executed = -(-int(duration) // EDITOR_SECONDS), 0
        moment = 0.0
        while (moment < duration and not self.soak.stop.wait(max(0, started + moment - time.monotonic()))
               and time.monotonic() < hard_stop):
            begun = time.monotonic()
            outcome = "ok"
            try:
                self.cycle()
                self.soak.ledger.count("editor", "overlay", "ok", (time.monotonic() - begun) * 1000)
            except Unexpected as error:
                outcome = error.category
                self.soak.ledger.fail(error.category, "editor", "overlay", str(error))
            except Exception as error:  # recorded; the editor reconnects.
                outcome = "crash"
                self.soak.ledger.fail("crash", "editor", "overlay", scale.failure_reason(error))
                self.soak.overlay_active.clear()
                try:
                    self.close()
                except Exception:  # a broken editor may fail to close.
                    self.editor = None
                try:
                    self.open()
                except Exception as reopen:  # recorded; the schedule gate fails.
                    self.soak.ledger.fail("crash", "editor", "reopen", scale.failure_reason(reopen))
                    return
            self.executed += 1
            self.soak.overlay_active.clear()
            self.soak.ledger.event([moment, round(begun - started, 3), "editor", "overlay", outcome,
                                    round((time.monotonic() - begun) * 1000, 1)])
            moment += EDITOR_SECONDS


class Soak:
    def __init__(self, args, work, result):
        self.args, self.work, self.result = args, work, result
        self.ledger = Ledger()
        self.stop = threading.Event()
        self.overlay_active = threading.Event()
        self.owned = {}
        self.owned_lock = threading.Lock()
        self.evictions = set()
        self.reported = set()
        self.workers = []
        self.samples, self.idle_samples, self.baseline_samples = [], [], []
        self.steady_samples = []
        # The window's measured ledger, once the steady cycles record into their own.
        self.window_ledger = None
        self.projects = {}
        self.write_lock = threading.Lock()

    def flush(self):
        with self.write_lock:
            self.collect()
            temporary = self.args.output.with_suffix(self.args.output.suffix + ".pending")
            scale.dump(temporary, self.result)
            temporary.replace(self.args.output)

    def collect(self):
        """Copy the ledgers and series into the result."""
        window = self.window_ledger or self.ledger
        self.result["ledger"] = window.report(self.result.get("activeSeconds"))
        self.result["samples"], self.result["idleSamples"] = self.samples, self.idle_samples
        self.result["baselineSamples"] = self.baseline_samples
        with window.lock:
            self.result["eventLog"] = list(window.events)
        if self.window_ledger is not None:
            seconds = sum(row.get("activeSeconds") or 0 for row in self.result.get("steadyCycles") or [])
            self.result["steadyLedger"] = self.ledger.report(seconds)
            self.result["steadySamples"] = self.steady_samples
            with self.ledger.lock:
                self.result["steadyEventLog"] = list(self.ledger.events)

    def status(self):
        return scale_request_path.control(self.args, self.runtime, self.env, "status")

    @staticmethod
    def process_table(*pids):
        """Map pid to (pgid, start time, command); the start time tells a reused pid apart."""
        command = ["ps", "-o", "pid=,pgid=,lstart=,comm="]
        command += ["-p", ",".join(map(str, pids))] if pids else ["-A"]
        listed = subprocess.run(command, capture_output=True, text=True, timeout=30,
                                env=dict(os.environ, LC_ALL="C")).stdout
        table = {}
        for line in listed.splitlines():
            fields = line.split()
            if len(fields) >= 8 and fields[0].isdigit() and fields[1].isdigit():
                table[int(fields[0])] = (int(fields[1]), " ".join(fields[2:7]), " ".join(fields[7:]))
        return table

    def own(self, pid):
        row = self.process_table(pid).get(pid)
        with self.owned_lock:
            self.owned[pid] = row[1] if row else None

    def service_env(self):
        env = scale.environment(self.work, self.args.go, offline=True)
        Path(env["HOME"]).mkdir(exist_ok=True)
        env.pop("GOWORK", None)
        if self.args.store == "default":
            # The default store opens under the owned runtime directory.
            env.pop("GOPLSD_ARTIFACT_STORE", None)
        return env

    @contextmanager
    def service(self):
        limits = derived_limits()
        command = scale_request_path.serve_command(self.args, self.runtime)
        command.extend(("--max-contexts", str(limits["maxContexts"]),
                        "--max-initializing", str(limits["maxInitializing"]), "--max-pending", str(limits["maxPending"]),
                        "--max-concurrent", str(limits["maxConcurrent"]), "--idle-ttl", f"{self.args.idle_ttl}s",
                        "--request-timeout", f"{limits['requestTimeoutSeconds']}s"))
        if self.args.engine:
            navigation.require_engine_command(command)
        else:
            command.extend(("--max-backends", str(limits["maxBackends"])))
        budgets = [project.spec["maxInventoryBytes"] for project in self.projects.values()
                   if "maxInventoryBytes" in project.spec]
        if budgets:
            command.extend(("--max-inventory-bytes", str(max(budgets))))
        if self.args.store == "memory":
            command.append("--no-artifact-store")
        log = (self.args.log_dir / "service.log").open("xb")
        proc = subprocess.Popen(command, env=self.env, cwd=self.runtime, stdin=subprocess.DEVNULL,
                                stdout=subprocess.DEVNULL, stderr=log, start_new_session=True)
        self.broker = proc
        self.own(proc.pid)
        try:
            scale.wait_for_socket(self.runtime / "broker.sock", proc, self.args.timeout)
            self.tree.add(proc.pid, "broker")
            yield proc
        finally:
            try:
                if proc.poll() is None:
                    try:
                        scale_request_path.control(self.args, self.runtime, self.env, "shutdown")
                    except scale.MEASUREMENT_ERRORS:
                        scale.stop_process(proc)
                try:
                    self.result["brokerExit"] = proc.wait(timeout=60)
                except subprocess.TimeoutExpired:
                    self.result["brokerExit"] = "killed"
                    scale.stop_process(proc, force=True)
                    proc.wait(timeout=10)
            finally:
                self.tree.exited(proc.pid, "broker")
                log.close()

    def descendants(self):
        """Every live owned process and its descendants, recorded with their start times."""
        listed = subprocess.run(["ps", "-A", "-o", "pid=,ppid="], capture_output=True, text=True, timeout=30).stdout
        children = {}
        for line in listed.splitlines():
            fields = line.split()
            if len(fields) == 2 and fields[0].isdigit() and fields[1].isdigit():
                children.setdefault(int(fields[1]), []).append(int(fields[0]))
        table = self.process_table()
        with self.owned_lock:
            pending = [pid for pid, start in self.owned.items() if pid in table and table[pid][1] == start]
        seen = set()
        while pending:
            pid = pending.pop()
            if pid not in seen and pid in table:
                seen.add(pid)
                pending.extend(children.get(pid, ()))
        with self.owned_lock:
            for pid in seen:
                self.owned.setdefault(pid, table[pid][1])
        return {pid: table[pid][2] for pid in seen}

    def descriptors(self, pids):
        if not Path("/proc/self/fd").exists():
            return None
        total = 0
        for pid in pids:
            try:
                total += len(os.listdir(f"/proc/{pid}/fd"))
            except OSError:
                pass
        return total

    def sample(self, seconds):
        status = self.status()
        manager = status.get("manager") or {}
        contexts = manager.get("contexts") or []
        index = status.get("index") or {}
        processes = self.descendants()
        memory = self.tree.memory()
        row = {"seconds": round(seconds, 1), "memoryBytes": memory["bytes"], "memoryMetric": memory["metric"],
               "cpuSeconds": self.tree.cpu_seconds(), "processes": len(processes),
               "descriptors": self.descriptors(processes) if Path("/proc/self/fd").exists()
               else (memory.get("raw") or {}).get("descriptors"),
               "goroutines": (status.get("runtime") or {}).get("goroutines"),
               # The broker's own Go runtime: live heap, metadata and released memory.
               "runtime": status.get("runtime"),
               "loadAverage": os.getloadavg() if hasattr(os, "getloadavg") else None,
               "contexts": len(contexts), "indexedContexts": sum(bool(row.get("indexed")) for row in contexts),
               "clients": sum(row.get("clients", 0) for row in contexts),
               "editors": len(status.get("editors") or []), "backends": len(status.get("backendProcesses") or []),
               "pending": manager.get("pending"), "active": manager.get("active"), "queued": manager.get("queued"),
               "deliveries": manager.get("deliveries"), "closing": manager.get("closing"),
               "lastEviction": manager.get("lastEviction"),
               "indexSnapshots": index.get("snapshots"), "artifactEntries": index.get("artifactEntries"),
               "recentArtifacts": index.get("recentArtifacts"), "recentHits": index.get("recentHits"),
               "checkouts": index.get("checkouts"), "artifactStore": index.get("artifactStore"),
               "storeFiles": self.store_files.sizes() if self.store_files else None,
               "brokerBytes": broker_bytes(memory.get("raw")),
               "retainedIndexBytes": sum(index.get(field) or 0 for field in RETAINED_INDEX_FIELDS)}
        if self.args.engine:
            # Embedded status is an object describing the engine, not a list
            # of backend processes. Count the processes actually observed.
            owned = [(pid, Path(command).name) for pid, command in processes.items()]
            row["backends"] = sum(name in navigation.BACKEND_NAMES for _, name in owned)
            if self.broker.pid not in processes:
                self.result["missingEngineSample"] = True
            try:
                row["engineCheck"] = navigation.verify_engine_session(status, owned)
                if not navigation.checked_engine(row, self.result["candidateSHA256"]):
                    raise ValueError("the running engine differs from the standalone archive")
            except ValueError as error:
                # The setup ledger is cleared before the timed window.
                self.result.setdefault("engineFailure", str(error))
                row["engineCheck"] = {"error": str(error)}
        eviction = row["lastEviction"]
        if eviction and "capacity" in str(eviction) and eviction not in self.evictions:
            self.evictions.add(eviction)
            self.ledger.fail("saturation", "service", "sample", f"capacity eviction: {eviction}")
        limits = derived_limits()
        if row["contexts"] > limits["maxContexts"] or row["backends"] > limits["maxBackends"]:
            self.ledger.fail("retention", "service", "sample", "retained contexts or backends exceed the frozen limits")
        # Every memory-only engine limits its history to one live set. The
        # sum across engines obeys the same bound, including after eviction.
        recent, live = row["recentArtifacts"], row["artifactEntries"]
        if recent is not None and (type(recent) is not int or type(live) is not int or not 0 <= recent <= live):
            self.ledger.fail("retention", "service", "sample", "recent artifact count outside the live set limit")
        # A removed worktree's context has no client left, so the idle TTL must retire it.
        present = {item.get("contextId") for item in contexts}
        now = time.monotonic()
        for worker in self.workers:
            for context, removed in list(worker.retired):
                if (context in present and context not in self.reported
                        and now - removed > self.args.idle_ttl + IDLE_MARGIN_SECONDS):
                    self.reported.add(context)
                    self.ledger.fail("retention", worker.index, "worktree",
                                     "a removed worktree's context outlived the idle TTL and margin")
        return row

    def sampler(self, started, sink, until=None, done=None):
        while not self.stop.is_set() and not (done and done.is_set()) and (until is None or time.monotonic() < until):
            try:
                sink.append(self.sample(time.monotonic() - started))
            except Exception as error:  # a lost sample is recorded and fails the run.
                self.ledger.fail("unhandled", "sampler", "sample", scale.failure_reason(error))
            (done or self.stop).wait(SAMPLE_SECONDS)

    def topology(self, attached):
        row = self.sample(0)
        limits = derived_limits()
        indexed = sum(AGENTS[worker.index][1] != "native" for worker in attached)
        if row["indexedContexts"] != indexed or row["editors"] != 1:
            raise Unexpected("topology", f"observed {row['indexedContexts']} indexed contexts and {row['editors']} "
                                         f"editors, expected {indexed} and 1")
        if row["contexts"] > limits["maxContexts"] or row["backends"] > limits["maxBackends"]:
            raise Unexpected("topology", "the initial topology exceeds the frozen limits")
        return row

    def warm(self, worker):
        """Bring each connection to a verified state outside the measured window.

        A first native load or index build may outlast one request, so any
        typed refusal is retried here until the setup timeout.
        """
        steps = []
        if worker.cohort in ("native", "hybrid"):
            steps.append(lambda: worker.diagnose(expect_marker=False))
        if worker.cohort != "native":
            steps.extend((lambda query=query, operation=operation: worker.navigate(query, operation))
                         for query in worker.project.queries for operation in query["operations"])
        deadline = time.monotonic() + self.args.timeout
        for step in steps:
            while True:
                try:
                    step()
                    break
                except Unexpected as error:
                    if error.category != "refusal" or time.monotonic() >= deadline:
                        raise
                    time.sleep(2)

    def final_sequence(self, workers, editor):
        rows = []
        for worker in workers:
            started = time.monotonic()
            try:
                worker.identity = None
                worker.attach(budget=self.args.timeout)
                worker.verify(after_change=False, budget=self.args.timeout)
                rows.append({"agent": worker.index, "status": "PASS", "seconds": time.monotonic() - started})
            except Exception as error:  # each client gets its own verdict row.
                rows.append({"agent": worker.index, "status": "FAIL", "reason": scale.failure_reason(error)})
                self.ledger.fail(getattr(error, "category", "crash"), worker.index, "final", scale.error_text(error))
        try:
            editor.open()
            if editor.query is not None and editor.definition() != editor.worker.expected(editor.query, "definition"):
                raise Unexpected("wrong", "the reopened editor answered differently from the oracle")
            rows.append({"agent": "editor", "status": "PASS"})
        except Exception as error:  # the editor gets its own verdict row.
            rows.append({"agent": "editor", "status": "FAIL", "reason": scale.failure_reason(error)})
            self.ledger.fail(getattr(error, "category", "crash"), "editor", "final", scale.error_text(error))
        return rows

    def run(self):
        args, result = self.args, self.result
        result["stage"] = "inputs"
        # Git must not inherit a caller's repository, such as GIT_DIR during a bisect.
        self.git_env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
        self.git_env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
        for corpus, prepared, scope_path, oracle_path in args.project:
            self.projects[corpus] = Project(self, corpus, prepared, scope_path, oracle_path)
        result["projects"] = {name: project.binding() for name, project in self.projects.items()}
        result["candidateVersion"] = scale.run(args.broker, "version", timeout=args.timeout)
        if self.projects["ptah-current"].overlay is None:
            raise Blocked("the ptah profile has no query whose definition lies in another file")
        try:
            result["system"] = runtime_info.observed_system(args.go, self.projects["ptah-current"].repository)
        except Exception as error:  # host facts are recorded, never guessed.
            result["system"] = {"unavailable": scale.failure_reason(error)}
        schedule = plan(args.duration_seconds, args.idle_ttl)
        steady_seconds = min(CYCLE_SECONDS, args.duration_seconds)
        steady_schedule = plan(steady_seconds, args.idle_ttl)
        result["plan"] = plan_summary(schedule, args.duration_seconds, args.idle_ttl, args.store,
                                      inputs=result["projects"],
                                      steady=(args.steady_cycles, steady_seconds, steady_schedule))
        if args.envelope:
            self.envelope, result["envelopeSHA256"] = scale.read_manifest_with_digest(args.envelope)
        else:
            self.envelope = None
        with tempfile.TemporaryDirectory(prefix="goplsd-soak-", dir=args.runtime_parent) as runtime:
            self.runtime = Path(runtime).resolve()
            self.env = self.service_env()
            self.store_files = (indexed_scale.StoreFiles(self.runtime / "artifacts")
                                if args.store == "default" else None)
            workers = [Worker(self, index) for index in range(len(AGENTS))]
            self.workers = workers
            editor = EditorLoop(self, workers[EDITOR_AGENT])
            with ExitStack() as cleanup:
                cleanup.callback(self.remove_trees, workers)
                result["stage"] = "worktrees"
                for worker in workers:
                    worker.create_worktree()
                with churn.ProductTree(args.backend) as self.tree, self.service(), ExitStack() as clients:
                    clients.callback(editor.close)
                    for worker in workers:
                        clients.callback(worker.detach)
                    for corpus, project in self.projects.items():
                        config = self.work / f"{corpus}.json"
                        project.config(config)
                        scale_request_path.control(args, self.runtime, self.env, "project", "add", "--config", config)
                    result["stage"] = "attach"
                    try:
                        self.ready(workers, editor)
                        result["stage"] = "baseline"
                        seconds, baseline, problem = self.settle(workers, editor, self.baseline_samples, "warm-up")
                        result["idleBaseline"] = {"seconds": seconds, "settled": baseline, "problem": problem}
                        result["stage"] = "attach"
                        self.ready(workers, editor)
                    except Unexpected as error:
                        raise Blocked(f"the soak could not reach its starting topology: {error}") from error
                    # Setup traffic is not part of the measured counts; generation history is.
                    measured = Ledger()
                    measured.generations = self.ledger.generations
                    self.ledger = measured
                    self.flush()
                    result["stage"] = "active"
                    self.active(workers, editor, schedule, args.duration_seconds, self.samples, result)
                    self.idle(workers, editor)
                    self.steady(workers, editor, steady_schedule, steady_seconds)
                    result["stage"] = "final"
                    self.finish(workers, editor)
                    result["stage"] = "shutdown"
                result["cleanup"] = self.cleanup()
        restart.verify_candidate(args, result)

    def guarded(self, name, target, *arguments):
        """A thread whose body dies is a recorded failure, never a quiet early stop."""
        def body():
            try:
                target(*arguments)
            except BaseException as error:  # the thread's death is evidence.
                self.ledger.fail("unhandled", name, "thread",
                                 f"{scale.failure_reason(error)}; {traceback.format_exc(limit=5)}")
        return threading.Thread(target=body, name=name, daemon=True)

    def active(self, workers, editor, schedule, duration, sink, record):
        """Run one planned period; record its active seconds and schedule in record."""
        started = time.monotonic()
        hard_stop = started + duration + GRACE_SECONDS
        done = threading.Event()
        actors = [self.guarded(f"agent-{worker.index}", worker.run, events, started, hard_stop)
                  for worker, events in zip(workers, schedule, strict=True)]
        actors.append(self.guarded("editor", editor.run, started, duration, hard_stop))
        sampler = self.guarded("sampler", self.sampler, started, sink, None, done)
        threads = [*actors, sampler]
        for thread in threads:
            thread.start()
        try:
            while any(thread.is_alive() for thread in actors):
                record["activeSeconds"] = time.monotonic() - started
                self.flush()
                for thread in actors:
                    thread.join(timeout=FLUSH_SECONDS / len(actors))
            record["activeSeconds"] = time.monotonic() - started
            done.set()
            sampler.join()
        except BaseException:
            # Workers must stop before the clients close and the worktrees go.
            self.stop.set()
            done.set()
            for thread in threads:
                thread.join(timeout=REQUEST_SECONDS + 30)
            raise
        record["schedule"] = {"agents": {str(worker.index): {"planned": worker.planned, "executed": worker.executed}
                                         for worker in workers},
                              "editor": {"planned": editor.planned, "executed": editor.executed}}
        self.flush()

    def steady(self, workers, editor, schedule, seconds):
        """Repeat one equivalent cycle after the window's idle and record the idle after each.

        The cycles have their own ledger and samples, so the window's counts,
        throughput and resource series stay those of the two-hour window.
        """
        self.window_ledger = self.ledger
        steady = Ledger()
        steady.generations = self.ledger.generations
        self.ledger = steady
        rows = self.result["steadyCycles"] = []
        for number in range(1, getattr(self.args, "steady_cycles", STEADY_CYCLES) + 1):
            self.result["stage"] = f"steady {number}"
            row = {"cycle": number}
            rows.append(row)
            # A cycle that cannot attach or idle ends the cycles, not the run:
            # the window's verdict stands, and the steady gate is BLOCKED.
            try:
                with self.setup_traffic():
                    self.ready(workers, editor)
            except (Unexpected, *scale.MEASUREMENT_ERRORS) as error:
                self.abort_cycle(workers, editor, row, "could not reach its starting topology", error)
                break
            first = len(self.steady_samples)
            self.active(workers, editor, schedule, seconds, self.steady_samples, row)
            cycle_samples = self.steady_samples[first:]
            for sample in cycle_samples:
                sample["cycle"] = number
            row["peakBrokerBytes"] = max((sample.get("brokerBytes") or 0 for sample in cycle_samples),
                                         default=0) or None
            row["idleSamples"] = []
            try:
                row["idleSeconds"], row["settled"], problem = self.settle(workers, editor, row["idleSamples"],
                                                                         f"cycle-{number}")
            except (Unexpected, *scale.MEASUREMENT_ERRORS) as error:
                self.abort_cycle(workers, editor, row, "could not measure its idle", error)
                break
            if problem:
                row["problem"] = problem
                self.ledger.fail("retention", "service", "steady-idle", f"cycle {number}: {problem}")
            self.flush()

    def finish(self, workers, editor):
        """Run the final sequence, sample the service and release the clients.

        A broker that died in a steady cycle fails these steps too; they are
        recorded, so the cleanup and the verdict still run.
        """
        with self.setup_traffic():
            self.result["finalSequence"] = self.final_sequence(workers, editor)
        # Keepers restarted by the final sequence own new backends.
        try:
            self.result["beforeShutdown"] = self.sample(0)
        except (Unexpected, *scale.MEASUREMENT_ERRORS) as error:
            self.result["beforeShutdown"] = {"error": scale.failure_reason(error)}
            self.ledger.fail(getattr(error, "category", "crash"), "service", "final",
                             f"before shutdown: {scale.failure_reason(error)}")
        for client, close in [*((worker.index, worker.detach) for worker in workers), ("editor", editor.close)]:
            try:
                close()
            except (Unexpected, *scale.MEASUREMENT_ERRORS) as error:
                self.ledger.fail(getattr(error, "category", "crash"), client, "detach",
                                 scale.failure_reason(error))
        self.flush()

    def abort_cycle(self, workers, editor, row, what, error):
        """Record a steady cycle that ended early and leave no client attached."""
        category = getattr(error, "category", "crash")
        self.ledger.fail(category, "service", "steady", f"cycle {row['cycle']}: {scale.failure_reason(error)}")
        row["problem"] = f"the cycle {what}: {scale.failure_reason(error)}"
        for worker in workers:
            try:
                worker.detach()
            except scale.MEASUREMENT_ERRORS:
                pass
        try:
            editor.close()
        except scale.MEASUREMENT_ERRORS:
            pass
        self.flush()

    @contextmanager
    def setup_traffic(self):
        """Keep attach and warm-up traffic out of the current ledger's counts and latencies.

        Its failures still count, and generation history is shared.
        """
        current = self.ledger
        scratch = Ledger()
        scratch.generations = current.generations
        self.ledger = scratch
        try:
            yield
        finally:
            self.ledger = current
            with scratch.lock, current.lock:
                current.failures.extend(scratch.failures)

    def ready(self, workers, editor):
        """Attach every client, verify each answer once, and check the topology."""
        editor.open()
        for worker in workers:
            worker.identity = None
            worker.attach()
            self.warm(worker)
        self.result.setdefault("topologies", []).append(self.topology(workers))

    def settle(self, workers, editor, sink, label):
        """Detach everything and idle past the TTL; return the seconds, the settled sample and any retention."""
        for worker in workers:
            worker.detach()
        editor.close()
        seconds = max(MIN_IDLE_SECONDS, self.args.idle_ttl + IDLE_MARGIN_SECONDS)
        started = time.monotonic()
        self.sampler(started, sink, started + seconds)
        remaining = started + seconds - time.monotonic()
        if remaining > 0:
            self.stop.wait(remaining)
        settled = self.sample(time.monotonic() - started)
        sink.append(settled)
        self.probe(label)
        # Idle unleased keepers expire after the TTL; backend processes have no
        # documented idle exit, so they are recorded and bounded, not required to stop.
        held = settled["contexts"] or settled["editors"] or settled["pending"] or settled["active"]
        return seconds, settled, "contexts, editors or requests remained after the idle TTL" if held else None

    def probe(self, label):
        """Run the diagnostic idle probe on the broker after the settled sample; it judges nothing."""
        template = getattr(self.args, "idle_probe", None)
        if not template:
            return
        command = [part.replace("{pid}", str(self.broker.pid)) for part in template]
        path = self.args.log_dir / f"idle-probe-{label}.txt"
        started = time.monotonic()
        try:
            with path.open("xb") as output:
                # Its own process group, so the probe's children stop with it.
                process = subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=output,
                                           stderr=subprocess.STDOUT, start_new_session=True)
                try:
                    code = process.wait(timeout=REQUEST_SECONDS)
                except subprocess.TimeoutExpired:
                    code = "timeout"
                finally:
                    # Also after a normal exit or an interrupt: a shell may leave children behind.
                    stop_group(process)
        except (OSError, subprocess.SubprocessError) as error:
            code = scale.failure_reason(error)
        self.result.setdefault("idleProbes", []).append(
            {"label": label, "file": path.name, "returncode": code, "seconds": round(time.monotonic() - started, 1)})

    def idle(self, workers, editor):
        self.result["stage"] = "idle"
        seconds, settled, problem = self.settle(workers, editor, self.idle_samples, "window")
        self.result["idleSeconds"], self.result["idleSettled"] = seconds, settled
        if problem:
            self.ledger.fail("retention", "service", "idle", problem)

    def remove_trees(self, workers):
        for worker in workers:
            if worker.root is not None and worker.root.exists():
                subprocess.run(["git", "-C", str(worker.project.repository), "worktree", "remove", "--force",
                                str(worker.root)], env=self.git_env, check=False, timeout=self.args.timeout,
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        for project in self.projects.values():
            subprocess.run(["git", "-C", str(project.repository), "worktree", "prune"], env=self.git_env,
                           check=False, timeout=self.args.timeout)
            for worker in workers:
                if worker.project is project:
                    subprocess.run(["git", "-C", str(project.repository), "branch", "--quiet", "-D", worker.branch],
                                   env=self.git_env, check=False, timeout=self.args.timeout,
                                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def cleanup(self):
        """After shutdown nothing the run started may remain, and only declared files may persist."""
        table = self.process_table()
        with self.owned_lock:
            owned = dict(self.owned)
        # A live pid counts only with the start time it had while owned; the
        # broker's process group also catches a backend no sample saw.
        alive = {pid: table[pid][2] for pid, start in owned.items()
                 if pid in table and start is not None and table[pid][1] == start}
        alive.update({pid: row[2] for pid, row in table.items() if row[0] == self.broker.pid})
        sockets = sorted(str(path.relative_to(self.runtime)) for path in self.runtime.rglob("*")
                         if path.is_socket())
        persisted = sorted(str(path.relative_to(self.runtime)) for path in self.runtime.rglob("*") if path.is_file())
        allowed = ("config/", "artifacts/") if self.args.store == "default" else ("config/",)
        # The service and the backend pool unlock, but never delete, their lock files.
        unexpected = [path for path in persisted if not path.startswith(allowed)
                      and path not in ("broker.lock", "backends.lock")]
        store = None
        if self.args.store == "default":
            databases = sorted((self.runtime / "artifacts").glob("artifacts-*.db"))
            store = {"files": self.store_files.sizes(),
                     "payloads": {path.name: churn.store_payloads(path, closed=True) for path in databases}}
        return {"brokerExit": self.result.get("brokerExit"), "aliveProcesses": alive, "sockets": sockets,
                "persistedFiles": persisted, "unexpectedFiles": unexpected, "store": store}

    def verdict(self):
        result = self.result
        result["stage"] = "verdict"
        window = self.window_ledger or self.ledger
        report = window.report(result.get("activeSeconds"))
        failures = report["failures"]
        if self.window_ledger is not None:
            # A wrong answer or a refusal in a steady cycle fails the run like one in the window.
            failures = failures + self.ledger.report(None)["failures"]
        by = {}
        for failure in failures:
            by.setdefault(failure["category"], []).append(failure)
        gates = {}
        semantic = [row for key in ("wrong", "stale", "cross-worktree") for row in by.get(key, [])]
        gates["semantic"] = {"status": "FAIL" if semantic else "PASS", "failures": len(semantic)}
        protocol = [row for key in ("refusal", "crash", "unhandled", "topology") for row in by.get(key, [])]
        gates["protocol"] = {"status": "FAIL" if protocol else "PASS", "failures": len(protocol)}
        retention = by.get("retention", []) + by.get("saturation", [])
        if (result.get("idleBaseline") or {}).get("problem"):
            retention.append({"category": "retention", "agent": "service", "kind": "baseline",
                              "detail": result["idleBaseline"]["problem"]})
        gates["retention"] = {"status": "FAIL" if retention else "PASS", "failures": len(retention)}
        metric = self.samples[0]["memoryMetric"] if self.samples else None
        identity = run_identity(result, self.args.store, metric)
        observed = observed_envelope(self.samples, self.idle_samples, self.args.duration_seconds // CYCLE_SECONDS)
        result["resourceSeries"] = observed
        status, reason = resource_verdict(observed, self.envelope, identity)
        envelope = self.envelope if isinstance(self.envelope, dict) else {}
        # The limits are the gate's detection limits; a slower drift passes it.
        gates["resources"] = {"status": status, "reason": reason, "limits": envelope.get("metrics"),
                              "reference": envelope.get("reference")}
        cycles = result.get("steadyCycles") or []
        # Fewer cycles than the protocol's six never pass, whatever --steady-cycles asked for.
        required = max(STEADY_CYCLES, getattr(self.args, "steady_cycles", STEADY_CYCLES))
        gates["steadyRetention"] = steady_retention(idle_point(result.get("idleSettled"), self.idle_samples),
                                                    [idle_point(row["settled"], row.get("idleSamples"))
                                                     for row in cycles if row.get("settled")],
                                                    required)
        result["brokerMemory"] = broker_memory(result, self.baseline_samples, self.samples)
        steady_idle = [sample for row in cycles for sample in row.get("idleSamples") or []]
        if result.get("arm") == navigation.ENGINE_ARM:
            if failure := result.get("engineFailure"):
                gates["engine"] = {"status": "FAIL", "reason": failure}
            elif (result.get("missingEngineSample") or not self.samples
                  or any(not navigation.checked_engine(sample, result["candidateSHA256"])
                         for series in (self.samples, self.idle_samples, self.baseline_samples,
                                        self.steady_samples, steady_idle) for sample in series)):
                gates["engine"] = {"status": "BLOCKED", "reason": "the broker was not observed in every sample"}
            else:
                gates["engine"] = {"status": "PASS"}
        cleanup = result.get("cleanup") or {}
        leaks = cleanup.get("aliveProcesses") or cleanup.get("sockets") or cleanup.get("unexpectedFiles")
        gates["shutdown"] = {"status": "FAIL" if leaks or cleanup.get("brokerExit") != 0 else "PASS"}
        final = result.get("finalSequence") or []
        gates["reactivation"] = {"status": "PASS" if final and all(row["status"] == "PASS" for row in final) else "FAIL"}
        counts = report["counts"]
        isolation = counts.get("editor:isolation", {}).get("ok", 0)
        evictions = sum(counts.get(f"{cohort}:idle", {}).get("evicted", 0) for cohort in ("indexed", "hybrid"))
        exercised = isolation > 0 and evictions > 0
        gates["coverage"] = {"status": "PASS" if exercised else "BLOCKED", "overlayIsolationChecks": isolation,
                             "verifiedIdleEvictions": evictions}
        workload = result.get("plan") or {}
        complete = schedule_complete(result.get("schedule"), workload.get("events"))
        dropped = [row["cycle"] for row in cycles
                   if not schedule_complete(row.get("schedule"), workload.get("steadyEventsPerCycle"))]
        gates["schedule"] = {"status": "PASS" if complete and not dropped else "FAIL",
                             "reason": None if complete and not dropped else
                             "planned events were not executed" + (f" in steady cycles {dropped}" if dropped else "")}
        # The plan spans the window, so a completed plan of a qualifying length
        # is a qualifying run; active time alone counts the sampler too.
        gates["duration"] = {"status": "PASS" if complete and self.args.duration_seconds >= QUALIFYING_SECONDS
                             else "BLOCKED", "activeSeconds": result.get("activeSeconds")}
        # A reference cannot judge itself. Every other gate must pass before
        # another run can use this reference's limits.
        if self.args.write_envelope:
            gates["resources"] = self.freeze_reference(gates, observed, identity)
        result["gates"] = gates
        result["status"] = reduce(gates)

    def freeze_reference(self, gates, observed, identity):
        failed = [key for key, gate in gates.items() if key != "resources" and gate["status"] != "PASS"]
        if failed:
            return {"status": "BLOCKED", "reason": "cannot freeze with nonpassing gates: " + ", ".join(failed)}
        try:
            frozen = envelope_from(observed, identity, self.args.envelope_margin)
            if problem := envelope_problem(frozen):
                raise Blocked(f"cannot freeze this envelope: {problem}")
            tailscale.write_budget(self.args.write_envelope, frozen)
        except Blocked as error:
            return {"status": "BLOCKED", "reason": str(error)}
        except OSError as error:
            return {"status": "BLOCKED", "reason": f"cannot publish the resource envelope: {error.strerror}"}
        return {"status": "BLOCKED", "reason": "this run froze an envelope and judges nothing",
                "reference": identity}


def project_argument(text):
    corpus, _, rest = text.partition("=")
    paths = rest.split(",")
    if corpus not in CORPORA or len(paths) != 3:
        raise argparse.ArgumentTypeError("use CORPUS=PREPARED,SCOPE,ORACLE for kubernetes, ptah-current, etcd and tailscale")
    return (corpus, *(Path(path) for path in paths))


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--project", type=project_argument, action="append", required=True,
                        help="CORPUS=PREPARED,SCOPE,ORACLE, once for each of the four corpora")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--log-dir", type=Path, required=True, help="a new directory for the service log")
    restart.add_candidate_options(parser)
    parser.add_argument("--go", default="go")
    parser.add_argument("--store", choices=("default", "memory"), required=True,
                        help="the default store under the runtime directory, or memory-only analysis")
    parser.add_argument("--duration-seconds", type=float, default=QUALIFYING_SECONDS)
    parser.add_argument("--idle-ttl", type=int, default=300, help="the service's --idle-ttl in seconds")
    parser.add_argument("--steady-cycles", type=int, default=STEADY_CYCLES,
                        help="equivalent cycles after the window's idle; fewer than %(default)s blocks steady retention")
    parser.add_argument("--envelope", type=Path, help="the resource envelope frozen from a matched run")
    parser.add_argument("--write-envelope", type=Path, help="freeze this run's resource series as an envelope")
    parser.add_argument("--envelope-margin", type=float, default=1.25)
    parser.add_argument("--runtime-parent", type=Path, default=Path("/tmp"),
                        help="a short local path for the runtime directory, its sockets and the default store")
    parser.add_argument("--work-parent", type=Path,
                        help="a local disk for the worktrees; tmpfs would count them as memory")
    parser.add_argument("--timeout", type=int, default=600)
    parser.add_argument("--idle-probe", help="diagnostic command run on the broker at each settled idle; "
                                             "{pid} is replaced by its process ID, and the output goes to the log directory")
    args = parser.parse_args(argv)
    corpora = sorted(project[0] for project in args.project)
    if corpora != sorted(CORPORA):
        parser.error("give --project exactly once for each of " + ", ".join(CORPORA))
    if not math.isfinite(args.duration_seconds) or not math.isfinite(args.envelope_margin):
        parser.error("duration and margin must be finite")
    if args.duration_seconds <= 0 or args.idle_ttl <= 0 or args.timeout <= 0 or args.envelope_margin < 1:
        parser.error("durations and the timeout must be positive and the margin at least 1")
    if args.steady_cycles < 0:
        parser.error("--steady-cycles must not be negative")
    if args.idle_probe is not None:
        try:
            args.idle_probe = shlex.split(args.idle_probe)
        except ValueError as error:
            parser.error(f"--idle-probe: {error}")
        if not args.idle_probe:
            parser.error("--idle-probe must name a command")
    if args.envelope and args.write_envelope:
        parser.error("a run either freezes an envelope or is judged by one")
    pending = args.output.with_suffix(args.output.suffix + ".pending")
    envelope = args.write_envelope or args.envelope
    if envelope and envelope.resolve() in (args.output.resolve(), pending.resolve()):
        parser.error("the envelope, result and pending result must use distinct paths")
    if args.output.exists() or pending.exists() or args.write_envelope and args.write_envelope.exists():
        parser.error("select new output files")
    restart.validate_candidate_options(parser, args)
    args.log_dir.mkdir(parents=True)
    args.output = args.output.resolve()
    args.frontend, args.extended, args.mode = "indexed", False, "wall"
    args.runtime_parent = args.runtime_parent.resolve(strict=True)
    if args.work_parent:
        args.work_parent = args.work_parent.resolve(strict=True)

    def interrupt(_signal, _frame):
        raise KeyboardInterrupt

    # A dropped ssh session must still stop the workers and remove the worktrees.
    for name in ("SIGTERM", "SIGHUP"):
        if hasattr(signal, name):
            signal.signal(getattr(signal, name), interrupt)
    result = {"format": 1, "status": "BLOCKED", "stage": "preflight",
              "startedAt": datetime.now(timezone.utc).isoformat(),
              "cell": {"os": platform.system(), "arch": platform.machine(), "store": args.store},
              "harnessSHA256": scale.digest(Path(__file__)),
              "logicalCPUs": os.cpu_count(), "runtimeParent": str(args.runtime_parent),
              "workParent": str(args.work_parent) if args.work_parent else None}
    soak = None
    try:
        with tempfile.TemporaryDirectory(prefix="si-soak-", dir=args.work_parent) as directory:
            work = Path(directory).resolve()
            restart.bind_candidate(args, work, result)
            soak = Soak(args, work, result)
            soak.run()
        # Removing the temporary checkout is also required before a reference can publish.
        soak.verdict()
    except KeyboardInterrupt:
        # #240 knows no interrupted verdict; an interrupted run qualifies nothing.
        result.update(status="BLOCKED", reason="the run was interrupted")
        if soak:
            soak.stop.set()
    except (restart.Blocked, EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError,
            subprocess.SubprocessError) as error:
        result.update(status="BLOCKED", reason=scale.failure_reason(error))
    if soak:
        soak.collect()
    scale.dump(args.output, dict(result, recordedAt=datetime.now(timezone.utc).isoformat()))
    pending.unlink(missing_ok=True)
    return 0 if result["status"] == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
