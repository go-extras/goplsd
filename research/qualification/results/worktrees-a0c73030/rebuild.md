# Rebuild the dependency previews

These runs used local Go module archives of the fork. The five rows below
identify the source of each archive. The short suffix applies to both
replacements in the selected goplsd commit. The `go.sum` there pins both
module contents and both `go.mod` files.

| goplsd | golang-tools | Suffix |
| --- | --- | --- |
| [022ce56c](https://github.com/go-extras/goplsd/commit/022ce56c319cfa7b6355b07d0a9ef14ef10e0bb0) | [6f2b16b0](https://github.com/go-extras/golang-tools/commit/6f2b16b096284a21012d0909da9470caab117d9f) | .14 |
| [5d6e02e4](https://github.com/go-extras/goplsd/commit/5d6e02e4479dede8d36cf8d37211715859c8b747) | [2cb0637a](https://github.com/go-extras/golang-tools/commit/2cb0637a9026680dd92921e21fa456b822121039) | .16 |
| [adee1f3d](https://github.com/go-extras/goplsd/commit/adee1f3d8a537b90188e3effe90853e655bf889b) | [a5c8c9b3](https://github.com/go-extras/golang-tools/commit/a5c8c9b33a50d5927a1dc0327beef7b124b9bd0e) | .17 |
| [09b45cee](https://github.com/go-extras/goplsd/commit/09b45cee29c6afce0ebc5de28224d33707103bb8) | [b7e31ca3](https://github.com/go-extras/golang-tools/commit/b7e31ca36071c7798ecb161ab7c28e275d062f9c) | .18 |
| [a0c73030](https://github.com/go-extras/goplsd/commit/a0c73030da67272db105068720455b247b9fbb42) | [45c186f7](https://github.com/go-extras/golang-tools/commit/45c186f717a81e8cc383e8e782dcdbbe187e5936) | .19 |

Run this from a goplsd clone that contains the five commits. Set `fork` to
a local clone of [the fork](https://github.com/go-extras/golang-tools)
that includes its `goplsd/v0.25.0` branch. Use Go 1.27.5. The script
creates a file proxy in a fresh directory. It only handles these snapshots.
It reads the git objects directly, excludes nested modules and copies the
top-level license into the gopls package when needed.

```sh
set -eu
: "${fork:?set fork to the path of the golang-tools clone}"
scratch=$(mktemp -d)
proxy="$(cd "$scratch" && pwd -P)/proxy"
python3 - "$fork" "$proxy" <<'PY'
from pathlib import Path, PurePosixPath
from subprocess import check_output
from zipfile import ZipFile, ZIP_DEFLATED
import base64, hashlib, io, json, sys

def h1(files):
    digest = hashlib.sha256()
    for name in sorted(files):
        content = hashlib.sha256(files[name]).hexdigest()
        digest.update(f"{content}  {name}\n".encode())
    return "h1:" + base64.b64encode(digest.digest()).decode()

def packages(fork, commit, go_mod, sums, dst):
    def git(*args):
        return check_output(["git", "-C", fork, *args])
    stamp = git("show", "-s", "--format=%cI", commit).decode().strip()
    with ZipFile(io.BytesIO(git("archive", "--format=zip", commit))) as z:
        tree = {PurePosixPath(p): z.read(p) for p in z.namelist() if not p.endswith("/")}
    roots = {p.parent for p in tree if p.name == "go.mod"}
    for sub in ("", "gopls"):
        root = PurePosixPath(sub)
        module = "github.com/go-extras/golang-tools" + ("/" + sub if sub else "")
        version, = (line.split()[-1] for line in go_mod.splitlines()
                    if f"=> {module} " in line)
        files = {str(p.relative_to(root)): data for p, data in tree.items()
                 if next(parent for parent in p.parents if parent in roots) == root}
        files.setdefault("LICENSE", tree[PurePosixPath("LICENSE")])
        entries = {f"{module}@{version}/{p}": data for p, data in files.items()}
        for suffix, payload in (("", entries), ("/go.mod", {"go.mod": files["go.mod"]})):
            if f"{module} {version}{suffix} {h1(payload)}" not in sums:
                raise ValueError(f"{module} {version}{suffix} differs from go.sum")
        folder = dst / module / "@v"
        folder.mkdir(parents=True, exist_ok=True)
        with ZipFile(folder / (version + ".zip"), "x", ZIP_DEFLATED) as out:
            for name in sorted(entries):
                out.writestr(name, entries[name])
        with (folder / (version + ".mod")).open("xb") as f:
            f.write(files["go.mod"])
        with (folder / (version + ".info")).open("x") as f:
            json.dump({"Version": version, "Time": stamp}, f)
        print(module, version, len(entries))

fork, target = sys.argv[1:]
sources = [
    ("022ce56c319cfa7b6355b07d0a9ef14ef10e0bb0", "6f2b16b096284a21012d0909da9470caab117d9f"),
    ("5d6e02e4479dede8d36cf8d37211715859c8b747", "2cb0637a9026680dd92921e21fa456b822121039"),
    ("adee1f3d8a537b90188e3effe90853e655bf889b", "a5c8c9b33a50d5927a1dc0327beef7b124b9bd0e"),
    ("09b45cee29c6afce0ebc5de28224d33707103bb8", "b7e31ca36071c7798ecb161ab7c28e275d062f9c"),
    ("a0c73030da67272db105068720455b247b9fbb42", "45c186f717a81e8cc383e8e782dcdbbe187e5936"),
]
for revision, commit in sources:
    def read(name):
        return check_output(["git", "show", revision + ":" + name], text=True)
    packages(fork, commit, read("go.mod"), set(read("go.sum").splitlines()), Path(target))
PY
```

Check one revision with an empty module cache and only this proxy.
The first command below selects the last row. To inspect another row,
use its goplsd commit instead. These commands leave the checkout alone.

```sh
revision=a0c73030da67272db105068720455b247b9fbb42
git show "$revision:go.mod" > "$scratch/go.mod"
git show "$revision:go.sum" > "$scratch/go.sum"
(
    cd "$scratch"
    export GOENV=off GOWORK=off GOTOOLCHAIN=local GOFLAGS=''
    export GOPROXY="file://$proxy" GOMODCACHE="$PWD/mod"
    test "$(go env GOVERSION)" = go1.27.5
    go mod download -json golang.org/x/tools golang.org/x/tools/gopls
)
git show "$revision:go.mod" | cmp - "$scratch/go.mod"
git show "$revision:go.sum" | cmp - "$scratch/go.sum"
```

For a full build, check out the matching goplsd commit in a fresh
worktree. Add the file proxy first in `GOPROXY` and keep your usual
proxy for the other modules. Follow [the build instructions](../../../../docs/development.md).
The module checksums establish the dependency inputs. The result files
identify the tested Linux broker separately. A rebuild on a different
host or with different build flags can produce a different binary.
