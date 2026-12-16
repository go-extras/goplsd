"""Run installation, migration and rollback on the ZIP exercised by engine_cli_smoke."""

import argparse
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

import previous_release
import release


PACKAGE = "github.com/go-extras/goplsd/internal/userdaemon"
INSTALL = "TestNativeInstalledEngineWithoutBackend"
UPGRADE = "TestNativePreviousReleaseEngineUpgrade"


def candidate(stage, destination, target, version, revision):
    checksum = (stage / "sha256").read_text(encoding="ascii").strip()
    manifest = release.extract_archive(stage / "engine.zip", checksum, destination, engine=True)
    identity = (manifest["goos"] + "-" + manifest["goarch"], manifest["version"], manifest["revision"])
    if identity != (target, version, revision) or manifest["dirty"] is not False:
        raise ValueError("The engine archive does not match the clean candidate on this runner")
    return {"target": target, "version": version, "revision": revision, "archiveSHA256": checksum,
            "brokerSHA256": manifest["files"]["bin/goplsd"]["sha256"]}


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


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--stage", type=Path, required=True)
    parser.add_argument("--version", required=True)
    parser.add_argument("--target", required=True, choices=previous_release.target_names())
    parser.add_argument("--previous", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    go = shutil.which(os.environ.get("GO", "go"))
    if not go or "-".join(release.run(go, "env", "GOOS", "GOARCH").splitlines()) != args.target:
        raise SystemExit("A matching native SDK is required")
    pinned = previous_release.verdict(previous_release.load(), args.target)
    with tempfile.TemporaryDirectory(prefix="engine-upgrade-") as directory:
        root = Path(directory).resolve()
        report = candidate(args.stage, root / "standalone", args.target, args.version,
                           release.run("git", "rev-parse", "HEAD"))
        env = lifecycle_env(go, root, release.read_json(args.previous), pinned)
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
