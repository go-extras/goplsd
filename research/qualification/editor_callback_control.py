#!/usr/bin/env python3
"""Run the churn driver with controllable editor progress acknowledgements."""

from contextlib import contextmanager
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
            return {"callbackReplyMs": list(self.samples), "outstandingCallbacks": len(self.progress)}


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
prompt = os.environ.get("GOPLSD_CALLBACK_MODE") == "prompt"
measurements = {}
callback = None


@contextmanager
def controlled_editor(*args, **kwargs):
    global callback
    with source_editor(*args, **kwargs) as result:
        editor, _ = result
        with CallbackPeer(editor.peer, prompt) as callback:
            yield result


def capture_phase(args, tree, name, elapsed, service=None):
    result = source_memory_phase(args, tree, name, elapsed, service)
    if name in {"begin", "end", "after-idle"}:
        with tree.tree.lock:
            broker, = (pid for pid, role in tree.tree.roots.items() if role == "broker")
        measurements[name] = cpu_sample(broker) | callback.snapshot()
        Path(os.environ["GOPLSD_CALLBACK_RESULT"]).write_text(json.dumps(measurements) + "\n")
    return result


if __name__ == "__main__":
    churn.benchmark.editor = controlled_editor
    churn.memory_phase = capture_phase
    churn.main()
