#!/usr/bin/env python3
"""Package pre-signed Windows executables and record fresh native verification."""

import argparse
from datetime import datetime
import hashlib
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import zipfile

import release
from pe_signature import verify_signing_delta


def native_verification(directory, publisher):
    if sys.platform != "win32":
        raise ValueError("Authenticode verification requires a native Windows runner")
    result = subprocess.run(
        ["pwsh", "-NoProfile", "-NonInteractive", "-File", str(Path(__file__).with_name("verify-windows-publisher.ps1")),
         "-BinDirectory", str(directory), "-PublisherSubject", publisher],
        check=True, stdout=subprocess.PIPE, encoding="utf-8", timeout=60,
    )
    return release.strict_json(result.stdout)


def seal_bundle(package, signed_bin, publisher, output):
    metadata = release.read_json(package)
    archive = Path(metadata["archive"]).resolve(strict=True)
    output = Path(output).absolute()
    if output.exists() or output.is_symlink():
        raise ValueError("Select a new output directory for the signed Windows package")

    with release.archive_snapshot(archive, metadata["sha256"]) as snapshot:
        manifest = release.verify_snapshot(snapshot)
        if (manifest["goos"] != "windows" or manifest["signing"] != release.UNSIGNED_SIGNING
                or metadata.get("target") != "windows/amd64" or manifest.get("dirty") is not False
                or not release.reproduced_binaries(manifest)):
            raise ValueError("Signing requires a clean independently reproduced unsigned Windows bundle")
        original_digest = hashlib.sha256(release.encoded(manifest)).hexdigest()
        with zipfile.ZipFile(snapshot) as original:
            contents = {name: original.read(name) for name in manifest["files"]}
        with tempfile.TemporaryDirectory(prefix="goplsd-win-sign-", dir=output.parent) as temp:
            temporary = Path(temp)
            for name in release.WINDOWS_BINARIES:
                with (Path(signed_bin) / Path(name).name).open("rb") as source:
                    signed = source.read(release.MAX_FILE_BYTES + 1)
                if len(signed) > release.MAX_FILE_BYTES:
                    raise ValueError("Signed executable exceeds its size bound")
                verify_signing_delta(contents[name], signed)
                contents[name] = signed
                (temporary / Path(name).name).write_bytes(signed)
            native_verification(temporary, publisher)
            backend = "bin/gopls.exe"
            manifest["backend"]["binarySHA256"] = hashlib.sha256(contents[backend]).hexdigest()
            contents[backend + ".manifest.json"] = release.encoded(manifest["backend"])
            for name, data in contents.items():
                manifest["files"][name].update(sha256=hashlib.sha256(data).hexdigest(), size=len(data))
            unsigned_name = "unsigned-" + archive.name
            manifest["signing"] = {
                "status": "authenticode", "attestation": "none", "publisherSubject": publisher,
                "unsigned": {"archive": unsigned_name, "sha256": metadata["sha256"], "manifestSHA256": original_digest},
            }
            manifest["reproducible"]["scope"] = "unsigned-input"
            release.validate_manifest(manifest)
            staged = temporary / "staged"
            staged.mkdir()
            target = staged / archive.name
            timestamp = int(datetime.fromisoformat(manifest["sourceDate"].replace("Z", "+00:00")).timestamp())
            release.write_archive(target, contents, manifest, timestamp)
            checksum = release.digest(target)
            release.verify_snapshot(target)
            shutil.copyfile(snapshot, staged / unsigned_name)
            target.with_suffix(".manifest.json").write_bytes(release.encoded(manifest))
            target.with_suffix(".sha256").write_bytes(f"{checksum}  {archive.name}\n".encode())
            (staged / "package-windows-amd64.json").write_bytes(release.encoded(
                dict(metadata, archive=str(output / archive.name), sha256=checksum)
            ))
            staged.rename(output)


def verify_download(package, directory, publisher, output):
    metadata = release.read_json(package)
    archive = Path(metadata["archive"]).resolve(strict=True)
    manifest = release.verify_archive(archive, metadata["sha256"])
    if manifest["signing"]["status"] != "authenticode" or manifest["signing"]["publisherSubject"] != publisher:
        raise ValueError("Windows package does not declare the independently configured Authenticode publisher")
    evidence = native_verification(Path(directory) / "bin", publisher)
    evidence.update(format=1, target="windows/amd64", archive=archive.name, sha256=metadata["sha256"])
    release.verify_windows_evidence(archive.parent, manifest, archive.name, metadata["sha256"], evidence, publisher)
    Path(output).write_bytes(release.encoded(evidence))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    seal = commands.add_parser("seal")
    seal.add_argument("--signed-bin", required=True)
    verify = commands.add_parser("verify")
    verify.add_argument("--directory", required=True)
    for command in (seal, verify):
        command.add_argument("--package", required=True)
        command.add_argument("--publisher-subject", required=True)
        command.add_argument("--output", required=True)
    args = parser.parse_args()
    if args.command == "seal":
        seal_bundle(args.package, args.signed_bin, args.publisher_subject, args.output)
    else:
        verify_download(args.package, args.directory, args.publisher_subject, args.output)


if __name__ == "__main__":
    main()
