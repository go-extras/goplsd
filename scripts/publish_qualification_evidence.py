#!/usr/bin/env python3
"""Prepare measured JSON for public retention without local machine identity."""

import argparse
import gzip
import hashlib
import json
from pathlib import Path
import re


PRIVATE_PATH = re.compile(
    r"(?:^|[\s='\"(\[{,;])(?:/"
    r"|[A-Za-z]:[\\/](?:Users|Documents and Settings)[\\/])"
)
PRIVATE_KEYS = {"dockercontext", "hostname", "host_name", "sshhost"}
# The broker build path and the project status echo of the local checkout.
PUBLICATION_ONLY_FIELDS = {("broker", "build"), ("project", "root"), ("project", "resolvedRoot")}


def digest(path):
    value = hashlib.sha256()
    with path.open("rb") as source:
        for chunk in iter(lambda: source.read(1 << 20), b""):
            value.update(chunk)
    return value.hexdigest()


def private_machine_string(value):
    return PRIVATE_PATH.search(value) or "ssh://" in value or "file://" in value


def sanitize(value, path=(), redacted=None):
    if redacted is None:
        redacted = []
    if isinstance(value, dict):
        clean = {}
        for key, child in value.items():
            child_path = (*path, str(key))
            if isinstance(key, str) and private_machine_string(key):
                raise ValueError(f"private machine key at {'.'.join(path)}")
            folded = str(key).replace("-", "").replace("_", "").lower()
            if folded in PRIVATE_KEYS:
                raise ValueError(f"private machine field at {'.'.join(child_path)}")
            if (
                path
                and path[-1] in {"platform", "system"}
                and folded in {"release", "osrelease"}
            ):
                redacted.append(".".join(child_path))
                continue
            if child_path in PUBLICATION_ONLY_FIELDS:
                redacted.append(".".join(child_path))
                continue
            clean[key] = sanitize(child, child_path, redacted)
        return clean
    if isinstance(value, list):
        return [sanitize(child, (*path, str(index)), redacted) for index, child in enumerate(value)]
    if isinstance(value, str):
        if private_machine_string(value):
            raise ValueError(f"private machine value at {'.'.join(path)}")
    return value


def publish(source):
    raw = json.loads(source.read_text(encoding="utf-8"))
    redacted = []
    clean = sanitize(raw, redacted=redacted)
    if not isinstance(clean, dict):
        raise ValueError("qualification evidence must be a JSON object")
    clean["publication"] = {
        "sourceSHA256": digest(source),
        "redactedFields": sorted(redacted),
    }
    return clean


def write(result, output):
    """Write the public copy, compressed when the output name ends in .gz."""
    content = (json.dumps(result, indent=2, sort_keys=True) + "\n").encode("utf-8")
    if output.suffix == ".gz":
        # A fixed time keeps the file identical for the same record.
        content = gzip.compress(content, mtime=0)
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_bytes(content)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.output.exists():
        parser.error("select a new output file")
    result = publish(args.input)
    write(result, args.output)


if __name__ == "__main__":
    main()
