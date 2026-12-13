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
PREFIX_NAME = re.compile(r"[a-z][a-z0-9-]*")
PATH_END = r"(?=[/\\]|$|[\s\"'`),;\]}]|:(?:\s|$))"


def digest(path):
    value = hashlib.sha256()
    with path.open("rb") as source:
        for chunk in iter(lambda: source.read(1 << 20), b""):
            value.update(chunk)
    return value.hexdigest()


def private_machine_string(value):
    return PRIVATE_PATH.search(value) or "ssh://" in value or "file://" in value


def prefix_replacer(prefixes):
    """Return a function that names each local directory in prefixes.

    prefixes maps an absolute directory to a logical name. The directory
    itself becomes <name>, and a path below it <name> followed by the rest of
    the path, so equal paths stay equal and the name says what the directory
    was. The directory must end where a path ends: at a separator, at the end
    of the string, or before whitespace, a quote, a closing bracket or a
    diagnostic separator, so a sibling such as <directory>+other keeps its
    local path and stops the publication.
    """
    rules = []
    for directory, name in sorted(prefixes.items(), key=lambda item: -len(item[0])):
        if not PREFIX_NAME.fullmatch(name):
            raise ValueError(f"invalid prefix name {name!r}")
        directory = directory.rstrip("/\\")
        if not directory:
            raise ValueError(f"empty directory for prefix name {name!r}")
        rules.append((re.compile(re.escape(directory) + PATH_END), f"<{name}>"))

    def replace(value):
        for pattern, replacement in rules:
            value = pattern.sub(lambda _: replacement, value)
        return value

    return replace


def sanitize(value, path=(), redacted=None, replace=None):
    if redacted is None:
        redacted = []
    if replace is None:
        replace = prefix_replacer({})
    if isinstance(value, dict):
        clean = {}
        for key, child in value.items():
            if isinstance(key, str):
                named = replace(key)
                if named in clean:
                    raise ValueError(f"two keys at {'.'.join(path)} name {named}")
                key = named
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
            clean[key] = sanitize(child, child_path, redacted, replace)
        return clean
    if isinstance(value, list):
        return [sanitize(child, (*path, str(index)), redacted, replace) for index, child in enumerate(value)]
    if isinstance(value, str):
        value = replace(value)
        if private_machine_string(value):
            raise ValueError(f"private machine value at {'.'.join(path)}")
    return value


def publish(source, prefixes=None):
    raw = json.loads(source.read_text(encoding="utf-8"))
    redacted = []
    clean = sanitize(raw, redacted=redacted, replace=prefix_replacer(prefixes or {}))
    if not isinstance(clean, dict):
        raise ValueError("qualification evidence must be a JSON object")
    clean["publication"] = {
        "sourceSHA256": digest(source),
        "redactedFields": sorted(redacted),
    }
    if prefixes:
        clean["publication"]["namedPrefixes"] = sorted(set(prefixes.values()))
    return clean


def named_prefix(text):
    directory, separator, name = text.rpartition("=")
    if not separator or not directory:
        raise argparse.ArgumentTypeError("use DIRECTORY=NAME")
    return directory, name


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
    parser.add_argument(
        "--name-prefix", type=named_prefix, action="append", default=[], metavar="DIRECTORY=NAME",
        help="write paths at or below a local directory as <NAME>/rest; repeat for each directory",
    )
    args = parser.parse_args()
    if args.output.exists():
        parser.error("select a new output file")
    prefixes = {}
    for directory, name in args.name_prefix:
        if prefixes.setdefault(directory, name) != name:
            parser.error(f"{directory} has two names")
    try:
        result = publish(args.input, prefixes)
    except ValueError as error:
        parser.error(str(error))
    write(result, args.output)


if __name__ == "__main__":
    main()
