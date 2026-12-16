"""Exercise a freshly built standalone engine ZIP before building private gopls."""

import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

import release


TEST = "TestEngineCLIStdio"


def passed(log):
    # go test also exits zero when the filter selects no test or the test skips.
    outcomes, failures = release.test_outcomes([log])
    package = "github.com/go-extras/goplsd/internal/cli"
    return not failures and all(outcomes.get((package, test)) == ["pass"]
                                for test in (TEST, TEST + "/default", TEST + "/isolated", TEST + "/shared"))


def main():
    go = shutil.which(os.environ.get("GO", "go"))
    if not go:
        raise SystemExit("Selected Go executable is unavailable")
    env = dict(os.environ, GO=go, GOFLAGS="-mod=readonly", GOENV="off", GOWORK="off",
               GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off")
    env.pop("GOPLSD_TEST_PRIVATE_GOPLS", None)
    with tempfile.TemporaryDirectory(prefix="engine-cli-") as directory:
        root = Path(directory).resolve()
        build = subprocess.check_output(
            [sys.executable, "scripts/release.py", "build", "--engine", "--version", "v0.0.0-engine",
             "--output", str(root)], cwd=release.ROOT, env=env)
        package = release.strict_json(build)
        destination = root / "standalone"
        manifest = release.extract_archive(Path(package["archive"]), package["sha256"], destination, engine=True)
        if manifest["dirty"] is not False or manifest["revision"] != release.run("git", "rev-parse", "HEAD"):
            raise SystemExit("Standalone engine package must match the clean checkout")
        broker = destination / "bin" / ("goplsd.exe" if os.name == "nt" else "goplsd")
        expected = manifest["files"]["bin/" + broker.name]["sha256"]
        if list(broker.parent.iterdir()) != [broker] or release.digest(broker) != expected:
            raise SystemExit("Expected the standalone broker alone in bin")
        env["GOPLSD_TEST_BINARY"] = str(broker)
        env["GOPLSCACHE"] = str(root / "gopls-cache")
        log = root / "cli.jsonl"
        with log.open("wb") as output:
            result = subprocess.run([go, "test", "-json", "-count=1", "-run", f"^{TEST}$", "./internal/cli"],
                                    cwd=release.ROOT, env=env, stdout=output)
        if result.returncode or not passed(log):
            sys.stderr.buffer.write(log.read_bytes())
            raise SystemExit(f"Standalone {TEST} failed, was skipped or did not run")
        print(f"{TEST} passed on {package['target']} at {manifest['revision']} (ZIP SHA-256 {package['sha256']})")


if __name__ == "__main__":
    main()
