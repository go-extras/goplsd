#!/usr/bin/env python3
"""Run the churn driver with controllable editor progress acknowledgements."""

from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
from queue import Empty, Queue
import select
import threading
import time

import scale_indexed_churn as churn


class CallbackPeer:
    def __init__(self, peer, prompt):
        self.peer = peer
        self.prompt = prompt
        self.raw_receive = peer.receive
        self.raw_send = peer.send
        self.messages = Queue()
        self.stop = threading.Event()
        self.writes = threading.Lock()
        self.progress_lock = threading.Lock()
        self.progress = {}
        self.samples = []
        self.diagnostic_payloads = {}
        self.diagnostic_publications = 0
        self.changed_diagnostic_publications = 0
        self.worker = threading.Thread(target=self.pump, daemon=True)

    def __enter__(self):
        self.peer.receive = self.receive
        self.peer.send = self.send
        self.worker.start()
        return self

    def __exit__(self, *exc):
        self.stop.set()
        self.worker.join(timeout=self.peer.timeout)
        if self.worker.is_alive():
            raise RuntimeError("editor callback reader did not stop")
        self.peer.receive = self.drain_then_receive
        self.peer.send = self.raw_send

    def pump(self):
        try:
            while not self.stop.is_set():
                if not self.peer.buffer and not select.select([self.peer.reader], [], [], .05)[0]:
                    continue
                message = self.raw_receive(time.monotonic() + self.peer.timeout)
                if message.get("method") == "window/workDoneProgress/create" and "id" in message:
                    with self.progress_lock:
                        self.progress[message["id"]] = time.monotonic()
                    if self.prompt:
                        self.peer.observe(message)
                        continue
                if message.get("method") == "textDocument/publishDiagnostics":
                    params = message["params"]
                    uri = params["uri"]
                    payload = json.dumps(params["diagnostics"], sort_keys=True).encode()
                    digest = hashlib.sha256(payload).digest()
                    with self.progress_lock:
                        self.diagnostic_publications += 1
                        if self.diagnostic_payloads.get(uri) != digest:
                            self.changed_diagnostic_publications += 1
                            self.diagnostic_payloads[uri] = digest
                self.messages.put(message)
        except Exception as error:
            self.messages.put(error)

    def send(self, **message):
        with self.writes:
            self.raw_send(**message)
        if "id" in message and "result" in message and "method" not in message:
            with self.progress_lock:
                arrived = self.progress.pop(message["id"], None)
                if arrived is not None:
                    self.samples.append((time.monotonic() - arrived) * 1000)

    def receive(self, deadline):
        try:
            message = self.messages.get(timeout=max(0, deadline - time.monotonic()))
        except Empty as error:
            raise TimeoutError("editor protocol response deadline") from error
        if isinstance(message, Exception):
            raise message
        return message

    def drain_then_receive(self, deadline):
        if not self.messages.empty():
            return self.receive(deadline)
        return self.raw_receive(deadline)

    def snapshot(self):
        with self.progress_lock:
            return {"callbackReplyMs": list(self.samples), "outstandingCallbacks": len(self.progress),
                    "diagnosticPublications": self.diagnostic_publications,
                    "changedDiagnosticPublications": self.changed_diagnostic_publications}


def descendants(pid):
    for task in (Path("/proc") / str(pid) / "task").iterdir():
        try:
            yield from map(int, (task / "children").read_text().split())
        except FileNotFoundError:
            continue


def cpu_sample(broker):
    ticks = os.sysconf("SC_CLK_TCK")
    visited = set()
    pending = [(broker, False)]
    broker_time = native_time = 0
    native_processes = []
    while pending:
        pid, native = pending.pop()
        if pid in visited:
            continue
        visited.add(pid)
        proc = Path("/proc") / str(pid)
        try:
            stat = (proc / "stat").read_text().rpartition(")")[2].split()
            if not native and pid != broker and (proc / "exe").readlink().name == "gopls":
                native = True
                native_processes.append((pid, int(stat[19])))
            pending.extend((child, native) for child in descendants(pid))
        except FileNotFoundError:
            continue
        if pid == broker:
            broker_time = sum(int(stat[i]) for i in (11, 12))
        if native:
            native_time += sum(int(stat[i]) for i in (11, 12, 13, 14))
    if len(native_processes) != 1:
        raise ValueError(f"expected one native backend, observed {len(native_processes)}")
    return {"brokerSelfCPUSeconds": broker_time / ticks, "nativeTreeCPUSeconds": native_time / ticks,
            "nativeProcessIdentity": native_processes[0]}


source_editor = churn.benchmark.editor
source_memory_phase = churn.memory_phase
source_cpu_seconds = churn.ProductTree.cpu_seconds
prompt = os.environ.get("GOPLSD_CALLBACK_MODE") == "prompt"
measurements = {}
callback = None
darwin_cpu_identities = None
darwin_cpu_boundaries = []


@contextmanager
def controlled_editor(*args, **kwargs):
    global callback
    with source_editor(*args, **kwargs) as result:
        editor, _ = result
        with CallbackPeer(editor.peer, prompt) as callback:
            yield result
            if os.environ.get("GOPLSD_CALLBACK_POST_IDLE_GC") == "1":
                # The command forces GC. Keep it after all natural samples.
                measurements["postIdleForcedGC"] = callback.peer.call("workspace/executeCommand", {
                    "command": "gopls.mem_stats",
                })
                Path(os.environ["GOPLSD_CALLBACK_RESULT"]).write_text(json.dumps(measurements) + "\n")


def capture_cpu_boundary(product):
    if not product.darwin:
        return source_cpu_seconds(product)

    tree = product.tree
    for _ in range(30):
        with tree.lock:
            roots = dict(tree.roots)
        sample = tree.reader.sample(roots, memory=False)
        if sample is not None:
            break
        time.sleep(0.01)
    else:
        raise RuntimeError("could not measure stable CPU counters at the churn boundary")

    global darwin_cpu_identities
    identities = {}
    seconds = {}
    role_names = {"broker": "brokerSelfCPUSeconds", "native-backend": "nativeSelfCPUSeconds"}
    for incarnation, (role, cpu) in sample["cpuOwnByIncarnation"].items():
        if role in role_names:
            if role in identities:
                raise ValueError(f"expected one persistent process for {role}")
            identities[role] = incarnation
            seconds[role_names[role]] = cpu
    if identities.keys() != role_names.keys():
        raise ValueError("a churn boundary lacks the broker or native backend")
    if darwin_cpu_identities is not None and identities != darwin_cpu_identities:
        raise ValueError("the broker or native backend changed process during churn")
    darwin_cpu_identities = identities
    total = sample["cpuSeconds"]
    seconds["otherTreeCPUSeconds"] = total - sum(seconds.values())
    seconds["productTreeCPUSeconds"] = total
    darwin_cpu_boundaries.append(seconds)
    return total


def capture_phase(args, tree, name, elapsed, service=None):
    result = source_memory_phase(args, tree, name, elapsed, service)
    if name in {"begin", "end", "after-idle"}:
        measurements[name] = callback.snapshot()
        if tree.darwin:
            measurements["churnCPUBoundaries"] = darwin_cpu_boundaries
        else:
            with tree.tree.lock:
                broker, = (pid for pid, role in tree.tree.roots.items() if role == "broker")
            measurements[name].update(cpu_sample(broker))
        Path(os.environ["GOPLSD_CALLBACK_RESULT"]).write_text(json.dumps(measurements) + "\n")
    return result


if __name__ == "__main__":
    churn.benchmark.editor = controlled_editor
    churn.memory_phase = capture_phase
    churn.ProductTree.cpu_seconds = capture_cpu_boundary
    churn.main()
