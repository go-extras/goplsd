#!/usr/bin/env python3
"""Prepare measured JSON for public retention without local machine identity."""

import argparse
import hashlib
import json
from pathlib import Path
import re


PRIVATE_PATH = re.compile(
    r"(?:^|[\s='\"])(?:/(?:Users|Volumes|private|home|tmp|var/folders)/"
    r"|[A-Za-z]:[\\/](?:Users|Documents and Settings)[\\/])"
)
PRIVATE_KEYS = {"dockercontext", "hostname", "host_name", "sshhost"}


def digest(path):
    value = hashlib.sha256()
    with path.open("rb") as source:
        for chunk in iter(lambda: source.read(1 << 20), b""):
            value.update(chunk)
    return value.hexdigest()


def sanitize(value, path=()):
    if isinstance(value, dict):
        clean = {}
        for key, child in value.items():
            folded = str(key).replace("-", "").replace("_", "").lower()
            if folded in PRIVATE_KEYS:
                raise ValueError(f"private machine field at {'.'.join((*path, str(key)))}")
            if path and path[-1] in {"platform", "system"} and key == "release":
                continue
            clean[key] = sanitize(child, (*path, str(key)))
        return clean
    if isinstance(value, list):
        return [sanitize(child, (*path, str(index))) for index, child in enumerate(value)]
    if isinstance(value, str):
        if PRIVATE_PATH.search(value) or "ssh://" in value or "file://" in value:
            raise ValueError(f"private machine value at {'.'.join(path)}")
    return value


def publish(source):
    raw = json.loads(source.read_text(encoding="utf-8"))
    clean = sanitize(raw)
    if not isinstance(clean, dict):
        raise ValueError("qualification evidence must be a JSON object")
    clean["publication"] = {
        "sourceSHA256": digest(source),
        "redactedFields": ["platform.release", "system.release"],
    }
    return clean


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.output.exists():
        parser.error("select a new output file")
    result = publish(args.input)
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(result, indent=2, sort_keys=True) + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
