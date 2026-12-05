#!/usr/bin/env python3
"""Build the pinned, narrowly patched private gopls backend and its provenance."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

VERSION = "v0.24.0"
REVISION = "1f9922d1dcc5836d5c5bcb552c8fed230f885372"
MODULE_SUM = "h1:nPO/LffYa4sP62Ueuema5PPnZPGaZjGl+vZGvbTek4g="
VARIANT = "v0.24.0-goplsd.4"
PATCH_SUM = "8c96a272be5739d29cf0b841008bc779777c71b04d525f30e5e62f4dede6b8d9"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", default=".tools/private-gopls/gopls" + (".exe" if os.name == "nt" else ""))
    parser.add_argument("--skip-tests", action="store_true", help="build only; release qualification must omit this option")
    args = parser.parse_args()
    root = Path(__file__).resolve().parent.parent
    output = Path(args.output).absolute()
    output.parent.mkdir(parents=True, exist_ok=True)
    patch = root / "patches/gopls-v0.24.0-private-mcp.patch"
    if hashlib.sha256(patch.read_bytes()).hexdigest() != PATCH_SUM:
        raise SystemExit("Private backend patch differs from its qualified digest")
    go = shutil.which(os.environ.get("GO", "go")) or os.environ.get("GO", "go")
    env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", GOPLSD_QUALIFICATION_GO=go)
    downloaded = json.loads(subprocess.check_output(
        [go, "mod", "download", "-json", "golang.org/x/tools/gopls@" + VERSION], env=env))
    if downloaded.get("Sum") != MODULE_SUM or downloaded.get("Origin", {}).get("Hash") != REVISION:
        raise SystemExit("Downloaded backend does not match its qualified upstream identity")
    with tempfile.TemporaryDirectory(prefix="goplsd-build-") as temporary:
        source = Path(temporary) / "source"
        shutil.copytree(downloaded["Dir"], source)
        source.chmod(0o700)
        for path in source.rglob("*"):
            if path.is_file():
                path.chmod(0o600)
            elif path.is_dir():
                path.chmod(0o700)
        if not args.skip_tests:
            for package, name in (("mcp", "mcp_lifecycle"), ("server", "server_lifecycle"), ("cache", "cache_freshness"), ("cache", "worksum_readonly"),
                                  ("server", "signature_imports")):
                shutil.copyfile(root / ("patches/testdata/" + name + "_test.go"), source / ("internal/" + package + "/goplsd_" + name + "_test.go"))
            subprocess.run([go, "test", "-tags=goplsd_backend_qualification", "-count=1", "-timeout=60s", "-v",
                            "./internal/mcp", "./internal/server", "-run", "^TestGoplsdNative"], cwd=source, env=env, check=True)
            baseline = subprocess.run([go, "test", "-tags=goplsd_backend_qualification", "-count=1", "-timeout=60s",
                                       "./internal/cache", "-run", "^TestGoplsdCacheSameTimestamp$"], cwd=source, env=env,
                                      text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            if baseline.returncode == 0 or "same-mtime stale content" not in baseline.stdout:
                raise SystemExit("Stock freshness regression did not fail for its intended cause:\n" + baseline.stdout)
            print("Stock regression: confirmed same-mtime stale content before patch", flush=True)
            baseline = subprocess.run([go, "test", "-tags=goplsd_backend_qualification", "-count=1", "-timeout=60s",
                                       "./internal/cache", "-run", "^TestGoplsdLiveEditorDiskRefresh$"], cwd=source, env=env,
                                      text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            if baseline.returncode == 0 or "live editor disk stale content" not in baseline.stdout:
                raise SystemExit("Stock live-editor freshness regression did not fail for its intended cause:\n" + baseline.stdout)
            print("Stock regression: confirmed live-editor same-mtime stale content before patch", flush=True)
            baseline = subprocess.run([go, "test", "-tags=goplsd_backend_qualification", "-count=1", "-timeout=60s",
                                       "./internal/cache", "-run", "^TestGoplsdWorkspaceChecksumReadOnly$"], cwd=source, env=env,
                                      text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            if baseline.returncode == 0 or "workspace checksum mutation" not in baseline.stdout:
                raise SystemExit("Stock checksum regression did not fail for its intended cause:\n" + baseline.stdout)
            print("Stock regression: confirmed workspace checksum mutation before patch", flush=True)
            baseline = subprocess.run([go, "test", "-tags=goplsd_backend_qualification", "-count=1", "-timeout=60s",
                                       "./internal/server", "-run", "^TestGoplsdChangeSignatureUsesManagedImports$"], cwd=source, env=env,
                                      text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            if baseline.returncode == 0 or "started an unmanaged go command" not in baseline.stdout:
                raise SystemExit("Stock change-signature regression did not fail for its intended cause:\n" + baseline.stdout)
            print("Stock regression: confirmed unmanaged go command in change_signature before patch", flush=True)
        subprocess.run(["git", "apply", "--check", str(patch)], cwd=source, check=True)
        subprocess.run(["git", "apply", str(patch)], cwd=source, check=True)
        if not args.skip_tests:
            for package, name in (("mcp", "private_mcp"), ("mcp", "private_bounds"), ("cache", "worksum_bounds"),
                                  ("cache", "worksum_fifo"), ("server", "watch_progress")):
                shutil.copyfile(root / ("patches/testdata/" + name + "_test.go"), source / ("internal/" + package + "/goplsd_" + name + "_test.go"))
            subprocess.run([go, "test", "-tags=goplsd_backend_qualification", "-count=1", "-timeout=60s", "-v",
                            "./internal/mcp", "./internal/server", "./internal/cache", "-run", "^TestGoplsd"],
                           cwd=source, env=env, check=True)
        binary = Path(temporary) / ("gopls.exe" if os.name == "nt" else "gopls")
        subprocess.run([go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-ldflags",
                        "-X main.version=" + VARIANT,
                        "-o", str(binary), "."], cwd=source, env=env, check=True)
        manifest = {"format": 1, "variant": VARIANT, "upstreamVersion": VERSION,
                    "upstreamRevision": REVISION, "upstreamModuleSum": MODULE_SUM,
                    "patchSHA256": PATCH_SUM,
                    "binarySHA256": hashlib.sha256(binary.read_bytes()).hexdigest(),
                    "goVersion": subprocess.check_output([go, "version"], env=env, text=True).strip()}
        staged = output.with_name(output.name + ".new")
        shutil.copyfile(binary, staged)
        staged.chmod(0o700)
        os.replace(staged, output)
        manifest_path = output.with_name(output.name + ".manifest.json")
        temporary_manifest = manifest_path.with_name(manifest_path.name + ".new")
        temporary_manifest.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
        temporary_manifest.chmod(0o600)
        os.replace(temporary_manifest, manifest_path)
        shutil.copyfile(source / "LICENSE", output.parent / "LICENSE.upstream")
        shutil.copyfile(root / "LICENSE", output.parent / "LICENSE.goplsd")
        print(output)
        print(manifest_path)


if __name__ == "__main__":
    main()
