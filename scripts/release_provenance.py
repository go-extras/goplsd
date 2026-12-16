#!/usr/bin/env python3
"""Attest and verify the exact public archives and qualification inventory."""

import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess

from release import HEX, STANDALONE_TARGETS, TARGETS, digest, read_json, release_checksums, standalone_name, strict_json


BUNDLE = "qualification.intoto.jsonl"
WORKFLOW = ".github/workflows/release-qualification.yml"


def qualified_subjects(inventory, revision):
    data = Path(inventory).read_bytes()
    accepted = strict_json(data.decode("utf-8"))
    if not isinstance(accepted, dict) or accepted.get("qualified") is not True:
        raise ValueError("Provenance requires a qualified release inventory")
    if not re.fullmatch(r"[0-9a-f]{40}", revision) or accepted.get("revision") != revision:
        raise ValueError("Provenance requires the qualified source revision")
    version = accepted.get("version")
    if not isinstance(version, str) or not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?", version):
        raise ValueError("Provenance requires a qualified release version")
    expected = {f"goplsd_{version}_{target.replace('/', '_')}.zip" for target in TARGETS}
    if "standalone" in accepted:
        standalone = accepted["standalone"]
        targets = standalone.get("targets") if isinstance(standalone, dict) else None
        if not isinstance(targets, dict) or set(targets) != STANDALONE_TARGETS or any(
            not isinstance(row, dict) or row.get("archive") != standalone_name(version, target)
            for target, row in targets.items()
        ):
            raise ValueError("Provenance requires the complete standalone target set")
        expected.update(standalone_name(version, target) for target in targets)
    archives = accepted.get("artifacts")
    if not isinstance(archives, dict) or set(archives) != expected or any(
        not isinstance(value, str) or not HEX.fullmatch(value)
        for value in archives.values()
    ):
        raise ValueError("Provenance requires the exact qualified archive set and SHA-256 digests")
    return {**archives, "acceptance.json": hashlib.sha256(data).hexdigest(),
            "SHA256SUMS": hashlib.sha256(release_checksums(accepted)).hexdigest()}


def write_subjects(inventory, revision, output):
    subjects = qualified_subjects(inventory, revision)
    with Path(output).open("x", encoding="utf-8", newline="\n") as stream:
        for name, checksum in sorted(subjects.items()):
            stream.write(f"{checksum}  {name}\n")


def verify_staged(staged, bundle, repository, branch, revision):
    staged = Path(staged)
    report = read_json(staged)
    output = Path(report["notes"]).parent
    assets = output / "assets"
    subjects = qualified_subjects(assets / "acceptance.json", revision)
    reported = set(report["assets"])
    snapshot = assets / BUNDLE
    if not {str(assets / name) for name in subjects} <= reported or str(snapshot) in reported:
        raise ValueError("Release staging is missing qualified subjects or already includes a provenance bundle")
    for name, checksum in subjects.items():
        if digest(assets / name) != checksum:
            raise ValueError(f"Staged provenance subject changed: {name}")
    with snapshot.open("xb") as stream:
        stream.write(Path(bundle).read_bytes())
    ref = f"refs/heads/{branch}"
    identity = f"https://github.com/{repository}/{WORKFLOW}@{ref}"
    try:
        for name in sorted(subjects):
            subprocess.run(
                ["gh", "attestation", "verify", str(assets / name),
                 "--bundle", str(snapshot), "--repo", repository,
                 "--cert-identity", identity,
                 "--source-ref", ref, "--source-digest", revision,
                 "--signer-digest", revision, "--deny-self-hosted-runners"],
                check=True,
            )
    except (OSError, subprocess.SubprocessError):
        snapshot.unlink()
        raise
    report["assets"] = sorted(reported | {str(snapshot)})
    staged.write_text(json.dumps(report, sort_keys=True) + "\n", encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    subjects = commands.add_parser("subjects")
    subjects.add_argument("--inventory", required=True)
    subjects.add_argument("--revision", required=True)
    subjects.add_argument("--output", required=True)
    verify = commands.add_parser("verify")
    verify.add_argument("--staged", required=True)
    verify.add_argument("--bundle", required=True)
    verify.add_argument("--repository", required=True)
    verify.add_argument("--branch", required=True)
    verify.add_argument("--revision", required=True)
    args = parser.parse_args()
    if args.command == "subjects":
        write_subjects(args.inventory, args.revision, args.output)
    else:
        verify_staged(args.staged, args.bundle, args.repository, args.branch, args.revision)


if __name__ == "__main__":
    main()
