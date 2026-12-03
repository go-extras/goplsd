#!/usr/bin/env python3
"""Advisably evict regular fixture files from the Linux page cache."""

import argparse
import os
from pathlib import Path
import stat


def raise_traversal_error(error: OSError) -> None:
    raise error


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("roots", nargs="+", type=Path)
    args = parser.parse_args()
    if not hasattr(os, "posix_fadvise") or not hasattr(os, "POSIX_FADV_DONTNEED"):
        parser.error("POSIX_FADV_DONTNEED is unavailable on this platform")

    files = 0
    bytes_total = 0
    skipped = 0
    nofollow = getattr(os, "O_NOFOLLOW", 0)
    for root in args.roots:
        for directory, _, names in os.walk(root, onerror=raise_traversal_error):
            for name in names:
                path = Path(directory, name)
                metadata = path.lstat()
                if not stat.S_ISREG(metadata.st_mode):
                    skipped += 1
                    continue
                descriptor = os.open(path, os.O_RDONLY | os.O_CLOEXEC | nofollow)
                try:
                    current = os.fstat(descriptor)
                    if not stat.S_ISREG(current.st_mode):
                        skipped += 1
                        continue
                    os.posix_fadvise(descriptor, 0, 0, os.POSIX_FADV_DONTNEED)
                    files += 1
                    bytes_total += current.st_size
                finally:
                    os.close(descriptor)
    print(f"advised_files={files} advised_bytes={bytes_total} skipped={skipped}")


if __name__ == "__main__":
    main()
