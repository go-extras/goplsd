#!/usr/bin/env python3
"""Select the pinned previous release package for the native upgrade cell.

research/qualification/previous-release.json names one published release and,
for every native target, its archive name and SHA-256 digest. Each target has
exactly one verdict:

- ready: the digest is pinned. The archive is fetched, checked against that
  digest and the release inventory, and extracted into a new directory.
- blocked: the release published an archive, but its digest is not pinned.
- not_applicable: the release published no archive for the target.

Only a ready target selects a package. The other verdicts carry their reason
to the native test, which reports the cell as not run. Neither is a pass.
"""

import argparse
import json
from pathlib import Path
import re
import shutil
import sys
import tempfile
import time
import urllib.error
import urllib.request

import release

RECORD = release.ROOT / "research" / "qualification" / "previous-release.json"
FIELDS = {"format", "repository", "version", "revision", "note", "targets"}
TARGET_FIELDS = {"archive", "sha256", "reason"}
READY, BLOCKED, NOT_APPLICABLE = "ready", "blocked", "not_applicable"
VERSION = re.compile(r"v[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?\Z")
REVISION = re.compile(r"[0-9a-f]{40}\Z")
REPOSITORY = re.compile(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+\Z")
DOWNLOAD_TIMEOUT = 120
DOWNLOAD_ATTEMPTS = 4
DOWNLOAD_BACKOFF = 5


def target_names():
    return sorted(target.replace("/", "-") for target in release.TARGETS)


def load(path=RECORD):
    return validate(release.read_json(path))


def validate(record):
    if not isinstance(record, dict) or set(record) != FIELDS or record["format"] != 1:
        raise ValueError("Unsupported previous-release record")
    for field, pattern in (("repository", REPOSITORY), ("version", VERSION), ("revision", REVISION)):
        if not isinstance(record[field], str) or not pattern.fullmatch(record[field]):
            raise ValueError(f"Invalid previous-release {field}")
    if not isinstance(record["note"], str):
        raise ValueError("The previous-release note must be text")
    targets = record["targets"]
    if not isinstance(targets, dict) or sorted(targets) != target_names():
        raise ValueError("The previous-release record must give every native target a verdict")
    for target in targets:
        verdict(record, target)
    return record


def verdict(record, target):
    entry = record["targets"].get(target)
    if not isinstance(entry, dict) or set(entry) != TARGET_FIELDS:
        raise ValueError(f"{target}: a target needs exactly archive, sha256 and reason")
    archive, digest, reason = entry["archive"], entry["sha256"], entry["reason"]
    explained = isinstance(reason, str) and reason.strip() != ""
    goos, goarch = target.split("-")
    selected = {"format": 1, "target": target, "version": record["version"], "revision": record["revision"],
                "archive": archive, "sha256": digest, "reason": reason}
    if archive is None:
        if digest is not None or not explained:
            raise ValueError(f"{target}: a target without a published archive needs a reason and no digest")
        return dict(selected, verdict=NOT_APPLICABLE)
    if archive != f"goplsd_{record['version']}_{goos}_{goarch}.zip":
        raise ValueError(f"{target}: the archive name does not match the release and target")
    if digest is None:
        if not explained:
            raise ValueError(f"{target}: a target without a pinned digest needs a reason")
        return dict(selected, verdict=BLOCKED)
    if not isinstance(digest, str) or not release.HEX.fullmatch(digest) or reason is not None:
        raise ValueError(f"{target}: a pinned digest must be a lowercase SHA-256 and carry no reason")
    url = f"https://github.com/{record['repository']}/releases/download/{record['version']}/{archive}"
    return dict(selected, verdict=READY, url=url)


def fetch(url, destination, sha256, attempts=DOWNLOAD_ATTEMPTS, backoff=DOWNLOAD_BACKOFF, sleep=time.sleep):
    """Download url to destination, which then holds only the pinned bytes.

    A failed, truncated or altered transfer is retried with exponential
    backoff, at most attempts times. A client error other than a timeout or
    rate limit names a wrong URL, so it is not retried.
    """
    destination = Path(destination)
    partial = destination.with_name(destination.name + ".partial")
    failures = []
    for attempt in range(attempts):
        if attempt:
            sleep(backoff * 2 ** (attempt - 1))
        try:
            download_once(url, partial)
            actual = release.digest(partial)
            if actual != sha256:
                raise ValueError(f"received SHA-256 {actual}, pinned {sha256}")
            partial.replace(destination)
            return
        except (OSError, ValueError) as error:
            failures.append(f"attempt {attempt + 1}: {error}")
            if isinstance(error, urllib.error.HTTPError) and 400 <= error.code < 500 and error.code not in (408, 429):
                break
        finally:
            partial.unlink(missing_ok=True)
    raise ValueError(f"Previous release archive {url} was not fetched: " + "; ".join(failures))


def download_once(url, destination, limit=release.MAX_TOTAL_BYTES):
    # The bound only keeps an unexpected response from filling the disk
    # before the digest check.
    with urllib.request.urlopen(url, timeout=DOWNLOAD_TIMEOUT) as response, Path(destination).open("xb") as output:
        size = 0
        while chunk := response.read(1024 * 1024):
            size += len(chunk)
            if size > limit:
                raise ValueError("Previous release archive exceeds its size bound")
            output.write(chunk)


def prepare(record, target, destination, archive=None, download=fetch):
    """Return the target's verdict, with extracted binaries when it is ready."""
    selected = verdict(record, target)
    if selected["verdict"] != READY:
        return selected
    destination = Path(destination).absolute()
    with tempfile.TemporaryDirectory(prefix="goplsd-previous-") as temporary:
        if archive is None:
            archive = Path(temporary) / selected["archive"]
            download(selected["url"], archive, selected["sha256"])
        manifest = release.extract_archive(archive, selected["sha256"], destination)
    goos, goarch = target.split("-")
    if (manifest["version"], manifest["revision"], manifest["goos"], manifest["goarch"]) != (record["version"], record["revision"], goos, goarch):
        shutil.rmtree(destination)
        raise ValueError("The pinned archive does not contain the recorded release and target")
    suffix = ".exe" if goos == "windows" else ""
    return dict(selected, goplsd=str(destination / "bin" / f"goplsd{suffix}"),
                backend=str(destination / "bin" / f"gopls{suffix}"))


def native_test_environment(selected):
    """Environment for TestNativePreviousReleaseUpgrade."""
    if selected["verdict"] == READY:
        return {"GOPLSD_TEST_PREVIOUS_GOPLSD": selected["goplsd"],
                "GOPLSD_TEST_PREVIOUS_PRIVATE_GOPLS": selected["backend"],
                "GOPLSD_TEST_PREVIOUS_VERSION": selected["version"]}
    return {"GOPLSD_TEST_PREVIOUS_UNAVAILABLE": f"{selected['verdict']}: {selected['reason']}"}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--record", type=Path, default=RECORD)
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("check", help="validate the record and print every target's verdict")
    selection = commands.add_parser("prepare", help="select, verify and extract one target's previous package")
    selection.add_argument("--target", required=True, choices=target_names())
    selection.add_argument("--destination", type=Path, required=True, help="new directory for the extracted package")
    selection.add_argument("--evidence", type=Path, required=True, help="write the verdict JSON here")
    selection.add_argument("--archive", type=Path, help="use an already downloaded archive instead of fetching it")
    selection.add_argument("--github-env", type=Path, help="append the native test environment to this file")
    selection.add_argument("--require-ready", action="store_true", help="fail unless the target is ready")
    args = parser.parse_args(argv)
    record = load(args.record)
    if args.command == "check":
        for target in target_names():
            print(json.dumps(verdict(record, target), sort_keys=True))
        return 0
    selected = prepare(record, args.target, args.destination, args.archive)
    args.evidence.write_bytes(release.encoded(selected))
    if args.github_env:
        with args.github_env.open("a", encoding="utf-8") as output:
            for key, value in native_test_environment(selected).items():
                if "\n" in value or "\r" in value:
                    raise ValueError(f"{key} cannot be written to a line-based environment file")
                output.write(f"{key}={value}\n")
    print(json.dumps(selected, sort_keys=True))
    if args.require_ready and selected["verdict"] != READY:
        print(f"previous release for {args.target} is {selected['verdict']}: {selected['reason']}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
