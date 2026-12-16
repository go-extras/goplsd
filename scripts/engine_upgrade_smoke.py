"""Run installation, migration and rollback on the exact standalone ZIP under test."""

import argparse
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

import engine_cli_smoke
import macos_release
import previous_release
import release


PACKAGE = "github.com/go-extras/goplsd/internal/userdaemon"
INSTALL = "TestNativeInstalledEngineWithoutBackend"
UPGRADE = "TestNativePreviousReleaseEngineUpgrade"


def candidate(stage, destination, target, version, revision):
    checksum = (stage / "sha256").read_text(encoding="ascii").strip()
    manifest = release.extract_archive(stage / "engine.zip", checksum, destination, engine=True)
    if manifest["signing"] != release.UNSIGNED_SIGNING:
        raise ValueError("Signed engine packages require native publisher verification")
    return candidate_report(manifest, checksum, target, version, revision)


def candidate_report(manifest, checksum, target, version, revision):
    identity = (manifest["goos"] + "-" + manifest["goarch"], manifest["version"], manifest["revision"])
    if identity != (target, version, revision) or manifest["dirty"] is not False:
        raise ValueError("The engine archive does not match the clean candidate on this runner")
    return {"target": target, "version": version, "revision": revision, "archiveSHA256": checksum,
            "brokerSHA256": manifest["files"]["bin/goplsd"]["sha256"]}


def authenticated_candidate(package, destination, target, version, revision, proof):
    """Use the same signed and quarantined ZIP for publisher, CLI and upgrade checks."""
    metadata, archive, manifest = macos_release.load_package(package, engine=True)
    checksum = metadata["sha256"]
    report = candidate_report(manifest, checksum, target, version, revision)
    if manifest["signing"] == release.UNSIGNED_SIGNING:
        raise ValueError("Expected the signed standalone macOS package")
    if proof.resolve().parent != archive.parent or proof.exists() or proof.is_symlink():
        raise ValueError("Choose a new authentication record beside the signed archive")
    release.extract_archive(archive, checksum, destination, engine=True)
    macos_release.verify_download(package, destination, proof, engine=True)
    release.verify_macos_evidence(archive.parent, manifest, archive.name, checksum,
                                  release.read_json(proof), engine=True)
    report["macosAuthentication"] = {"file": proof.name, "sha256": release.digest(proof)}
    return report


def lifecycle_env(go, root, previous, pinned):
    # The native job also has a different broker, backend and signing evidence.
    # Only the previous generation needs those older private binaries.
    if any(previous.get(k) != v for k, v in pinned.items()) or pinned["verdict"] == previous_release.BLOCKED:
        raise ValueError("Expected the pinned upgrade baseline or a target without a previous archive")
    env = {k: v for k, v in os.environ.items() if not k.startswith("GOPLSD_TEST_")}
    env.update(previous_release.native_test_environment(previous))
    env.update(GO=go, GOFLAGS="-mod=readonly", GOENV="off", GOWORK="off", GOTOOLCHAIN="local",
               GOPROXY="off", GOSUMDB="off", GOPLSCACHE=str(root / "gopls-cache"),
               GOPLSD_TEST_PLATFORM_LIFECYCLE="1", GOPLSD_TEST_ENGINE_UPGRADE="1",
               GOPLSD_TEST_PREVIOUS_REQUIRED="1", GOPLSD_TEST_GOPLSD=str(root / "standalone/bin/goplsd"))
    return env


def evidence(log, previous, pinned):
    results, failures = release.test_outcomes([log])
    if failures or results.get((PACKAGE, INSTALL)) != ["pass"]:
        raise ValueError("The standalone installation must run and pass exactly once")
    upgrade = release.previous_release_evidence(previous, pinned["target"].replace("-", "/"),
                                                results, pinned, test=(PACKAGE, UPGRADE))
    return {"install": "pass", "upgradeAndRollback": upgrade}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    inputs = parser.add_mutually_exclusive_group(required=True)
    inputs.add_argument("--stage", type=Path, help="directory staged by engine_cli_smoke.py")
    inputs.add_argument("--macos-package", type=Path, help="final notarized standalone package metadata")
    parser.add_argument("--macos-evidence", type=Path, help="native authentication record for --macos-package")
    parser.add_argument("--version", required=True)
    parser.add_argument("--target", required=True, choices=previous_release.target_names())
    parser.add_argument("--previous", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args(argv)
    if bool(args.macos_package) != bool(args.macos_evidence):
        parser.error("--macos-package and --macos-evidence must be specified together")
    go = shutil.which(os.environ.get("GO", "go"))
    if not go or "-".join(release.run(go, "env", "GOOS", "GOARCH").splitlines()) != args.target:
        raise SystemExit("A matching native SDK is required")
    pinned = previous_release.verdict(previous_release.load(), args.target)
    with tempfile.TemporaryDirectory(prefix="engine-upgrade-") as directory:
        root = Path(directory).resolve()
        revision = release.run("git", "rev-parse", "HEAD")
        env = lifecycle_env(go, root, release.read_json(args.previous), pinned)
        if args.macos_package:
            report = authenticated_candidate(args.macos_package, root / "standalone", args.target, args.version,
                                             revision, args.macos_evidence)
            engine_cli_smoke.exercise(go, root, env, release.read_json(root / "standalone/manifest.json"))
            report["cli"] = "pass"
            env["GOPLSD_TEST_MACOS_SIGNING"] = "1"
        else:
            report = candidate(args.stage, root / "standalone", args.target, args.version, revision)
        log = root / "lifecycle.jsonl"
        with log.open("xb") as output:
            result = subprocess.run([go, "test", "-json", "-count=1", "-timeout=15m", "-run",
                                     f"^({INSTALL}|{UPGRADE})$", "./internal/userdaemon"],
                                    cwd=release.ROOT, env=env, stdout=output)
        if result.returncode:
            sys.stderr.buffer.write(log.read_bytes())
            raise SystemExit("Standalone lifecycle tests failed")
        report.update(evidence(log, args.previous, pinned))
        with args.output.open("xb") as output:
            output.write(release.encoded(report))
        print(release.encoded(report).decode())


if __name__ == "__main__":
    main()
