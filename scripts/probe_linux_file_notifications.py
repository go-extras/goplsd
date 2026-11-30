#!/usr/bin/env python3
"""Compare inotify and metadata observations after pwrite and mmap stores."""

import ctypes
import json
import mmap
import os
from pathlib import Path
import struct
import sys
import tempfile


def drain(fd):
    header = struct.Struct("=iIII")
    masks = []
    while True:
        try:
            data = os.read(fd, 4096)
        except BlockingIOError:
            return masks
        while data:
            _, mask, _, length = header.unpack_from(data)
            masks.append(mask)
            data = data[header.size + length:]


def stamps(path):
    info = path.stat()
    return info.st_size, info.st_mtime_ns, info.st_ctime_ns


def checked(result):
    if result < 0:
        number = ctypes.get_errno()
        raise OSError(number, os.strerror(number))
    return result


def main():
    if sys.platform != "linux":
        raise SystemExit("This probe requires Linux inotify.")
    api = ctypes.CDLL(None, use_errno=True)
    event_mask = 0x02 | 0x04 | 0x08  # IN_MODIFY, IN_ATTRIB, IN_CLOSE_WRITE
    fd = checked(api.inotify_init1(os.O_NONBLOCK | os.O_CLOEXEC))
    try:
        with tempfile.TemporaryDirectory(prefix="observer-control-") as root:
            path = Path(root) / "fixture.go"
            size = mmap.PAGESIZE
            path.write_bytes(b"x" * size)
            for monitored in (path, path.parent):
                checked(api.inotify_add_watch(fd, os.fsencode(monitored), event_mask))
            with path.open("r+b") as file:
                initial = stamps(path)
                os.pwrite(file.fileno(), b"y", 0)
                os.utime(path, ns=(path.stat().st_atime_ns, initial[1]))
                written, pwrite_events = stamps(path), drain(fd)
                with mmap.mmap(file.fileno(), size, access=mmap.ACCESS_WRITE) as view:
                    view[0] = ord("a")
                    first, first_events = stamps(path), drain(fd)
                    view[0] = ord("b")
                    view.flush()
                    second, second_events = stamps(path), drain(fd)
                    updated = os.pread(file.fileno(), 1, 0) == b"b"
            print(json.dumps({"pwriteEvents": pwrite_events, "pwritePreservedSizeAndMtime": initial[:2] == written[:2],
                              "mmapFirstEvents": first_events, "mmapSecondEvents": second_events,
                              "mmapSecondPreservedSizeMtimeAndCtime": first == second, "updatedByteObserved": updated},
                             sort_keys=True))
    finally:
        os.close(fd)


if __name__ == "__main__":
    main()
