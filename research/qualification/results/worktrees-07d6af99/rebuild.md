# Reproduce the three measured packages

This is a checksum test for the [historical A11 measurements](README.md).
It reconstructs the inputs to revision
`07d6af9915f9ea39e2c76789429ae767e9670556` and its macOS Kubernetes
successor `e841fc106d5b2d281f154328c8da75d6e6b42d1f`. It compiles the broker with
the version, commit and date from each original inventory, then verifies
both the executable and the complete ZIP. The inventory includes the
original build's clean-tree and reproducibility fields. The replay uses
that inventory as input. For a new release, use the normal
[release procedure](../../../../docs/releases.md) and qualify the new artifacts.

We ran this on Apple Silicon with Go 1.27.5, Python 3.15.2 and zlib 1.2.12.
A different compressor can change the archive digest even if all the
payload hashes match. Use a full clone of goplsd including
[edcf11bf](https://github.com/go-extras/goplsd/commit/edcf11bf1b3c7bd6bbe60458e22f6c28a6ba4940),
[c2ac9396](https://github.com/go-extras/goplsd/commit/c2ac939655128e3c8c3cade8602e4aa7c41a93d9)
and the Kubernetes results. The second source tree adds only the
[descriptor reservation](https://github.com/go-extras/goplsd/pull/599)
and its tests outside `docs/`. Fetch that change with
`git fetch origin refs/pull/599/head` if it is missing. Run the following in one shell at the root.

## Source

The temporary index follows the [Kubernetes source check](../worktrees-linux-kubernetes/admission.md).
It reconstructs the original module list from `edcf11bf` with the `.21`
versions and checks every tracked file outside `docs/`. It then restores the only
document copied into the package. The temporary index and the reconstructed source live under `$work`.

```sh
set -eu
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
(
  set -eu
  : "${work:?use an empty directory for the replay}"
  work="$(cd "$work" && pwd -P)"
  export GIT_INDEX_FILE="$work/index"
  result=research/qualification/results/worktrees-linux-kubernetes/07d6af99/boundary-kubernetes.json.gz
  revision=$(git log -1 --diff-filter=A --format=%H -- "$result")
  test -n "$revision"
  git read-tree edcf11bf1b3c7bd6bbe60458e22f6c28a6ba4940
  git restore --staged --source=c2ac939655128e3c8c3cade8602e4aa7c41a93d9 -- internal/watch
  module=$(git show :go.mod | sed 's/-goplsd\.20$/-goplsd.21/' | git hash-object -w --stdin)
  git update-index --cacheinfo "100644,$module,go.mod"
  git restore --staged --source="$revision" -- go.sum \
    internal/engine/sibling_source_linux_test.go \
    internal/engine/source_branches_unix.go \
    internal/engine/source_verifier_linux.go \
    internal/engine/source_verifier_unix.go \
    internal/engine/source_workspace_linux_test.go \
    internal/engine/source_workspace_unix.go
  git ls-files -z docs/ | git update-index --force-remove -z --stdin
  test "$(git write-tree)" = 379e34f3bd50cec3c97426c89ac40450da159457
  git restore --staged --source=edcf11bf1b3c7bd6bbe60458e22f6c28a6ba4940 -- docs/engine-install.md
  mkdir "$work/source"
  git checkout-index --all --prefix="$work/source/"
  fix=9395e5ff836f19a6cc54e6c825238aa8550858e8
  git diff "$fix^" "$fix" -- go.mod internal/watch > "$work/roots.patch"
  git apply --cached "$work/roots.patch"
  git update-index --force-remove -- docs/engine-install.md
  test "$(git write-tree)" = 7fad5b45f5de8761b75c7a9e87dd62c56005c4bd
  git restore --staged --source=edcf11bf1b3c7bd6bbe60458e22f6c28a6ba4940 -- docs/engine-install.md
  mkdir "$work/kubernetes"
  git checkout-index --all --prefix="$work/kubernetes/"
)
```

## Modules

This build used both module previews from
[d4d1683e](https://github.com/go-extras/golang-tools/commit/d4d1683e60e68c10205b18a4bd449578c2f0ae64).
Set `fork` to an absolute path to the golang-tools clone including this commit.
In the [dependency preview recipe](../worktrees-a0c73030/rebuild.md)
use the first shell block in the same shell with the following replacement for the
`sources = [...]` assignment. It uses the two replacements and their checksums from the commit that supplied the measured engine files. The recipe
verifies the module and manifest sums before populating `$proxy`.

```python
result = "research/qualification/results/worktrees-linux-kubernetes/07d6af99/boundary-kubernetes.json.gz"
origin = check_output(["git", "log", "-1", "--diff-filter=A", "--format=%H", "--", result], text=True).strip()
if not origin:
    raise ValueError("Missing source snapshot")
sources = [(origin, "d4d1683e60e68c10205b18a4bd449578c2f0ae64")]
```

Set `go_proxy` to the URL of a Go proxy or the `file://` URL of a prepared
module cache's `cache/download` directory for the remaining modules. The
following command looks up the fork only in the preview directory.

```sh
export GOENV=off GOWORK=off GOTOOLCHAIN=local GOFLAGS=-mod=readonly GOMAXPROCS=3
export GOMODCACHE="$work/mod" GOPROXY="file://$proxy"
(
  cd "$work/source"
  go mod download golang.org/x/tools golang.org/x/tools/gopls
)
export GOPROXY="file://$proxy,${go_proxy:?set go_proxy for other modules}"
```

## Brokers and archives

The check stops on a digest mismatch. A successful run prints six
SHA-256 digests, one per broker and one per archive.

```sh
(
  set -eu
  reports="$(pwd -P)/research/qualification/results/worktrees-07d6af99"
  cd "$work/source"
  python3 -IB - "$reports" <<'PY'
import datetime, os, shutil, subprocess, sys
from pathlib import Path

sys.path.insert(0, str(Path.cwd() / "scripts"))
import release

go = shutil.which("go")
reports = Path(sys.argv[1])
for platform, expected in [
    ("linux-amd64", "4af531b1b8a9ba38d50879dbf35d6cc94dd8a8563d5bd49ac9af0a3d0a3d897f"),
    ("darwin-arm64", "3b319389adb0882fe926c8999de76549ec2cb56a49ebfa5dc2b1c37f3e2773c6"),
    ("darwin-arm64-kubernetes", "b1ea5d95aea80b783a0224d19e06373484434438c77024dc99dd610c5572e384"),
]:
    os.chdir(Path("..") / ("kubernetes" if platform.endswith("-kubernetes") else "source"))
    manifest = release.read_json(reports / (platform + "-manifest.json"))
    env = dict(os.environ, GOOS=manifest["goos"], GOARCH=manifest["goarch"],
               CGO_ENABLED="0", GOTOOLCHAIN="local", GOWORK="off", GOFLAGS="-mod=readonly")
    if release.run(go, "env", "GOVERSION", env=env) != manifest["goVersion"]:
        sys.exit("Use the recorded Go toolchain")
    linker = " ".join("-X github.com/go-extras/goplsd/internal/version." + name + "=" + manifest[key]
                      for name, key in [("version", "version"), ("commit", "revision"), ("date", "sourceDate")])
    binary = Path("..") / platform
    archive = binary.with_suffix(".zip")
    if any(p.exists() or p.is_symlink() for p in (binary, archive)):
        sys.exit("Use an empty replay directory")
    subprocess.run([go, "build", "-trimpath", "-buildvcs=false", "-ldflags", linker,
                    "-o", str(binary), "./cmd/goplsd"], env=env, check=True)
    if release.digest(binary) != manifest["files"]["bin/goplsd"]["sha256"]:
        sys.exit(platform + " broker mismatch")
    print(platform, "broker", release.digest(binary), flush=True)
    contents = {
        "bin/goplsd": binary.read_bytes(),
        "LICENSE": Path("LICENSE").read_bytes(),
        "THIRD_PARTY_NOTICES.md": Path("THIRD_PARTY_NOTICES.md").read_bytes(),
        "README-install.md": Path("docs/engine-install.md").read_bytes(),
        "licenses/DEPENDENCIES.txt": release.dependency_notices(go, [binary], env),
    }
    stamp = datetime.datetime.fromisoformat(manifest["sourceDate"].replace("Z", "+00:00"))
    release.write_archive(archive, contents, manifest, int(stamp.timestamp()))
    if release.verify_archive(archive, expected, engine=True) != manifest:
        sys.exit(platform + " inventory mismatch")
    print(platform, "archive", expected, flush=True)
PY
)
```

From the repository root, run the comparisons with these three ZIPs.
This also checks the archive checksums on each replay. An absent archive
in the supplied directory is an error.

```sh
GOPLSD_TEST_WORKTREE_ARCHIVES="$work" python3 -B -m unittest discover -s scripts -p 'test_worktree_results.py'
```
