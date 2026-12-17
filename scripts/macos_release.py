#!/usr/bin/env python3
"""Sign reproduced macOS bundles and verify Apple's notarization of final bytes.

Credentials stay in an ephemeral keychain prepared by the organization's
setup-apple-signing action. This script neither builds binaries nor publishes.
"""

from __future__ import annotations

import argparse
import copy
from datetime import datetime
import hashlib
from pathlib import Path
import platform
import re
import shutil
import subprocess
import sys
import tempfile
import time

import release


def native_target(manifest):
    architecture = {"x86_64": "amd64", "arm64": "arm64"}.get(platform.machine())
    if sys.platform != "darwin" or manifest["goos"] != "darwin" or manifest["goarch"] != architecture:
        raise ValueError("Signing and verification require the archive's native macOS architecture")


def command(*args, timeout=180):
    completed = subprocess.run(args, check=False, capture_output=True, text=True, timeout=timeout)
    if completed.returncode:
        raise ValueError(f"{args[0]} failed: {completed.stderr.strip()}")
    return completed.stdout


def publisher_requirement(notarized=False):
    requirement = (f'anchor apple generic and certificate leaf[subject.OU] = "{release.APPLE_TEAM_ID}" '
                   'and certificate leaf[field.1.2.840.113635.100.6.1.13] exists')
    return requirement + (" and notarized" if notarized else "")


def verify_publisher(binary):
    command("codesign", "--verify", "--strict", "--all-architectures", "--verbose=4",
            "-R=" + publisher_requirement(), str(binary))
    metadata = subprocess.run(["codesign", "--display", "--verbose=4", str(binary)],
                              capture_output=True, text=True, check=True, timeout=60)
    details = metadata.stdout + metadata.stderr
    if (f"TeamIdentifier={release.APPLE_TEAM_ID}" not in details
            or f"Authority={release.APPLE_IDENTITY}" not in details
            or not re.search(r"^Timestamp=.+", details, re.MULTILINE)
            or not re.search(r"^CodeDirectory .*flags=.*\bruntime\b", details, re.MULTILINE)):
        raise ValueError("Executable lacks the expected publisher, hardened runtime or secure timestamp")


def load_package(package, *, engine):
    metadata = release.read_json(package)
    archive = Path(metadata["archive"])
    if engine and not archive.is_absolute():
        archive = release.sibling(Path(package).parent, metadata["archive"])
    archive = archive.resolve(strict=True)
    manifest = release.verify_archive(archive, metadata["sha256"], engine=engine)
    native_target(manifest)
    if metadata["target"] != manifest["goos"] + "/" + manifest["goarch"]:
        raise ValueError("Package metadata disagrees with the archive target")
    return metadata, archive, manifest


def evidence_tag(manifest, *, engine):
    prefix = "engine-" if engine else ""
    return prefix + manifest["goos"] + "-" + manifest["goarch"]


def sign_bundle(package, keychain, identity, *, engine=False):
    metadata, archive, original = load_package(package, engine=engine)
    if identity != release.APPLE_IDENTITY and not re.fullmatch(r"[A-Fa-f0-9]{40}", identity):
        raise ValueError("The configured signing identity differs from the release publisher")
    if original["signing"] != release.UNSIGNED_SIGNING or original.get("dirty") is not False or not release.reproduced_binaries(original):
        raise ValueError("Signing requires a clean independently reproduced unsigned bundle")
    unsigned = archive.with_name("unsigned-" + archive.name)
    if unsigned.exists():
        raise ValueError("Refusing to overwrite retained unsigned provenance")
    with tempfile.TemporaryDirectory(prefix="goplsd-sign-") as temporary:
        directory = Path(temporary) / "payload"
        release.extract_archive(archive, metadata["sha256"], directory, engine=engine)
        for name in release.macos_binaries(engine=engine):
            binary = directory / name
            command("codesign", "--force", "--sign", identity, "--keychain", keychain,
                    "--options", "runtime", "--timestamp", "--identifier",
                    "org.go-extras.goplsd" + (".backend" if name == "bin/gopls" else ""), str(binary))
            verify_publisher(binary)
        manifest = copy.deepcopy(original)
        if not engine:
            # The runtime rejects unknown backend manifest fields. Only replace
            # its digest; source/compiler/patch identity remains unchanged.
            manifest["backend"]["binarySHA256"] = release.digest(directory / "bin/gopls")
            (directory / "bin/gopls.manifest.json").write_bytes(release.encoded(manifest["backend"]))
        manifest["signing"] = {
            "status": "developer-id", "attestation": "none", "teamID": release.APPLE_TEAM_ID,
            "identity": release.APPLE_IDENTITY, "notarization": "external-evidence-required",
            "unsigned": {"archive": unsigned.name, "sha256": metadata["sha256"],
                         "manifestSHA256": hashlib.sha256(release.encoded(original)).hexdigest()},
        }
        manifest["reproducible"] = dict(original["reproducible"], scope="unsigned-input")
        contents = {name: (directory / name).read_bytes() for name in original["files"]}
        manifest["files"] = {name: dict(original["files"][name], sha256=hashlib.sha256(data).hexdigest(), size=len(data))
                             for name, data in contents.items()}
        release.validate_manifest(manifest, engine=engine)
        release.verify_unsigned_origin(manifest, original)
        signed = Path(temporary) / archive.name
        timestamp = int(datetime.fromisoformat(original["sourceDate"].replace("Z", "+00:00")).timestamp())
        release.write_archive(signed, contents, manifest, timestamp)
        checksum = release.digest(signed)
        release.verify_archive(signed, checksum, engine=engine)
        # Preserve the exact input before replacing its installation filename.
        # No signing/notarization timestamp is described as reproduced bytes.
        with unsigned.open("xb") as output, archive.open("rb") as source:
            shutil.copyfileobj(source, output)
        if release.digest(unsigned) != metadata["sha256"]:
            raise ValueError("Unsigned input changed while preserving provenance")
        shutil.copyfile(signed, archive)
        archive.with_suffix(".manifest.json").write_bytes(release.encoded(manifest))
        archive.with_suffix(".sha256").write_text(f"{checksum}  {archive.name}\n", encoding="utf-8")
        Path(package).write_bytes(release.encoded(dict(metadata, sha256=checksum)))


def notarize(package, keychain, profile, *, engine=False):
    metadata, archive, manifest = load_package(package, engine=engine)
    if manifest["signing"] == release.UNSIGNED_SIGNING:
        raise ValueError("Refusing to submit an unsigned bundle")
    tag = evidence_tag(manifest, engine=engine)
    authentication = ["--keychain", keychain, "--keychain-profile", profile]
    # One submission only. A timeout preserves its response/ID for diagnosis;
    # the workflow never creates repeated submissions while polling.
    response_path = archive.parent / f"notary-submission-{tag}.json"
    try:
        completed = subprocess.run(["xcrun", "notarytool", "submit", str(archive), *authentication,
                                    "--wait", "--timeout", "20m", "--output-format", "json"],
                                   capture_output=True, text=True, timeout=1260)
    except subprocess.TimeoutExpired as error:
        partial = error.stdout or b""
        response_path.write_bytes(partial.encode() if isinstance(partial, str) else partial)
        raise ValueError("Notarization command timed out; inspect the retained partial response before retrying") from error
    response_path.write_text(completed.stdout, encoding="utf-8")
    response = release.strict_json(completed.stdout)
    submission = response.get("id", "")
    release.notarization_uuid(submission)
    log_path = archive.parent / f"notary-log-{tag}.json"
    if response.get("status") in ("Accepted", "Invalid", "Rejected"):
        log_path.write_text(command("xcrun", "notarytool", "log", submission, *authentication), encoding="utf-8")
    if completed.returncode or response.get("status") != "Accepted":
        raise ValueError(f"Notarization {submission} is {response.get('status', 'unknown')}; inspect the retained submission/log")
    if release.digest(archive) != metadata["sha256"]:
        raise ValueError("Archive changed during notarization")


def verify_download(package, directory, output, *, engine=False):
    metadata, archive, manifest = load_package(package, engine=engine)
    if manifest["signing"] == release.UNSIGNED_SIGNING:
        raise ValueError("Native download verification requires a signed archive")
    tag = evidence_tag(manifest, engine=engine)
    response = release.read_json(archive.parent / f"notary-submission-{tag}.json")
    log_path = archive.parent / f"notary-log-{tag}.json"
    quarantine = release.read_download_quarantine(archive)
    if not quarantine:
        raise ValueError("Native download verification requires quarantine on the final ZIP")
    checks = {}
    for name in release.macos_binaries(engine=engine):
        binary = Path(directory) / name
        if release.digest(binary) != manifest["files"][name]["sha256"] or release.read_download_quarantine(binary) != quarantine:
            raise ValueError("Extracted executable changed or lost download quarantine")
        # Reject publisher/signature errors immediately. Only Apple's ticket
        # propagation is retried, with a fixed two-minute upper bound.
        verify_publisher(binary)
        failure = None
        deadline = time.monotonic() + 120
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise ValueError("Apple's notarization ticket was unavailable after 120 seconds") from failure
            try:
                command("codesign", "--verify", "--strict", "--all-architectures", "--verbose=4",
                        "-R=" + publisher_requirement(notarized=True), "--check-notarization", str(binary),
                        timeout=min(20, remaining))
                break
            except (ValueError, subprocess.TimeoutExpired) as error:
                failure = error
                remaining = deadline - time.monotonic()
                if remaining > 0:
                    time.sleep(min(10, remaining))
        command(str(binary), "version")
        if (release.digest(binary) != manifest["files"][name]["sha256"]
                or not release.read_download_quarantine(binary)):
            raise ValueError("Native execution changed signed bytes or removed quarantine")
        checks[name] = {"sha256": manifest["files"][name]["sha256"], "publisherVerified": True,
                        "notarizationVerified": True, "quarantineRetained": True, "executed": True}
    evidence = {"format": 1, "archive": archive.name, "sha256": metadata["sha256"],
                "target": metadata["target"], "identity": release.APPLE_IDENTITY,
                "teamID": release.APPLE_TEAM_ID, "binaries": checks,
                "notarization": {"id": response["id"], "status": response["status"],
                                 "log": log_path.name, "logSHA256": release.digest(log_path)}}
    release.verify_macos_evidence(archive.parent, manifest, archive.name, metadata["sha256"], evidence, engine=engine)
    Path(output).write_bytes(release.encoded(evidence))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for name in ("sign", "notarize", "verify"):
        command_parser = commands.add_parser(name)
        command_parser.add_argument("--package", required=True)
        command_parser.add_argument("--engine", action="store_true", help="require the standalone engine archive")
        if name in ("sign", "notarize"):
            command_parser.add_argument("--keychain", required=True)
        if name == "sign":
            command_parser.add_argument("--identity", required=True)
        if name == "notarize":
            command_parser.add_argument("--profile", required=True)
        if name == "verify":
            command_parser.add_argument("--directory", required=True)
            command_parser.add_argument("--output", required=True)
    args = parser.parse_args()
    if args.command == "sign":
        sign_bundle(args.package, args.keychain, args.identity, engine=args.engine)
    elif args.command == "notarize":
        notarize(args.package, args.keychain, args.profile, engine=args.engine)
    else:
        verify_download(args.package, args.directory, args.output, engine=args.engine)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, KeyError, subprocess.SubprocessError) as error:
        print(f"macos-release: {error}", file=sys.stderr)
        raise SystemExit(1)
