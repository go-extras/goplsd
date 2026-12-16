"""Interrupt only a benchmark's own service or its single retained backend."""

from contextlib import contextmanager
import os
from pathlib import Path
import signal
import time

from acceptance_restart import await_rebind, socket_identity
import scale_request_path as request_path


class Unobservable(ValueError):
    """The harness cannot establish ownership or a required observation."""


def backend_identity(daemon, backend, reader):
    """Identify a direct child by the pinned executable and its process start time."""
    if daemon.poll() is not None:
        raise Unobservable("the owned broker has exited")
    target = backend.resolve(strict=True)
    found = []
    try:
        if reader is not None:
            children = reader.children(daemon.pid)
            if children is None:
                raise Unobservable("could not enumerate the owned broker's children")
            for pid in children:
                before = reader.usage(pid)
                executable = reader.executable(pid)
                after = reader.usage(pid)
                if not before or not after or before.start != after.start or not executable:
                    raise Unobservable("unstable backend process")
                if os.path.samefile(executable, target):
                    found.append((pid, before.start))
        else:
            tasks = Path("/proc") / str(daemon.pid) / "task"
            children = {int(pid) for task in tasks.iterdir() for pid in (task / "children").read_text().split()}
            for pid in children:
                proc = Path("/proc") / str(pid)
                if not (proc / "exe").samefile(target):
                    continue
                stat = (proc / "stat").read_bytes().rpartition(b")")[2].split()
                if int(stat[1]) == daemon.pid:
                    found.append((pid, int(stat[19])))
    except (OSError, IndexError, ValueError) as error:
        raise Unobservable("could not verify the owned backend process") from error
    if len(found) != 1 or daemon.poll() is not None:
        raise Unobservable("expected exactly one direct child running the oracle executable")
    return found[0]


def interrupt_backend(daemon, backend, reader, identity):
    """Recheck the target immediately before the single signal. On Linux pin it with a pidfd."""
    pid, _ = identity
    descriptor = None
    if reader is None:
        if not hasattr(os, "pidfd_open") or not hasattr(signal, "pidfd_send_signal"):
            raise Unobservable("native interruption requires pidfd support on Linux")
        descriptor = os.pidfd_open(pid)
    try:
        if backend_identity(daemon, backend, reader) != identity:
            raise Unobservable("the owned backend changed before interruption")
        started = time.monotonic_ns()
        if descriptor is None:
            os.kill(pid, signal.SIGKILL)
        else:
            signal.pidfd_send_signal(descriptor, signal.SIGKILL)
        return started
    finally:
        if descriptor is not None:
            os.close(descriptor)


@contextmanager
def interrupt(args, daemon, runtime, env, log, reader):
    """Resume over the same registry and caches. Never register the project a second time."""
    original = None if args.engine else backend_identity(daemon, args.backend, reader)
    if args.fault == "engine-kill" and not args.engine:
        # The private daemon can be interrupted without restarting its broker.
        started = interrupt_backend(daemon, args.backend, reader, original)
        yield daemon, started
        if original == backend_identity(daemon, args.backend, reader):
            raise RuntimeError("the interrupted native backend was not replaced")
        return

    listener = runtime / "broker.sock"
    stale = socket_identity(listener)
    if stale is None or daemon.poll() is not None:
        raise Unobservable("missing live service at the recovery boundary")
    started = time.monotonic_ns()
    if args.fault == "restart":
        request_path.control(args, runtime, env, "shutdown")
        expected = 0
    elif args.fault == "engine-kill" and args.engine:
        # In embedded mode the broker itself is the engine process.
        daemon.kill()
        expected = -signal.SIGKILL
    else:
        raise ValueError("unexpected recovery scenario")
    if daemon.wait(timeout=args.timeout) != expected:
        raise RuntimeError("the owned broker exited unexpectedly")
    with request_path.serve(args, runtime, env, log) as successor:
        # A killed broker may have left its socket behind. Its mere presence
        # does not mean the new process is listening.
        await_rebind(listener, stale, successor, args.timeout)
        yield successor, started
        if original is not None and original == backend_identity(successor, args.backend, reader):
            raise RuntimeError("the restarted service retained its old backend")
