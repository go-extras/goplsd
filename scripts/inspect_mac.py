# Only used on the disposable macOS diagnostic branch. No release evidence.
import re
import json
import os
from pathlib import Path
import subprocess
import sys
import time

package = Path(os.environ["RUNNER_TEMP"])
meta = json.loads((package / "diag.json").read_text())
archive = package / "diagnostics" / Path(meta["archive"]).name
oracle = Path(".tools/private-gopls/gopls").resolve()
out = package / "mac-probes"
corpus = os.environ["CORPUS"]
cmd = [sys.executable, "-u", "scripts/shared_index_oracle.py", "campaign-suite",
       "--engine", "--archive", str(archive), "--sha256", meta["sha256"],
       "--oracle-backend", str(oracle), "--oracle-backend-manifest", str(oracle.with_suffix(".manifest.json")),
       "--output", str(out)]
if corpus == "go-ethereum":
    cmd.extend(["--profile", "go-ethereum/native-cgo-ckzg", "--timeout", "198", "--frontend", "native"])
else:
    cmd.extend(["--profile", "grafana/committed-workspace", "--profile", "grafana/filtered-workspace", "--timeout", "120", "--frontend", "lsp"])

print(corpus, "diagnostic only")
start = time.monotonic()
run = subprocess.run(cmd)
print("elapsed", round(time.monotonic()-start), "exit", run.returncode)
for path in sorted(out.rglob("*.json")):
    if path.name not in ("oracle.json","report.json","preparation.json") and not path.name.endswith("-replay.json"):
        continue
    record = json.loads(path.read_text())
    print(path.name,record.get("status"),str(record.get('reason') or '')[:95],record.get("diag"))
    for entry in record.get("runtime",{}).get("operations",[])[:4]:
        print(entry.get("operation"),round(entry.get("elapsedMs")),entry.get("status"))
    for key,cell in record.get("cells",{}).items():
        print(key, cell.get("status"), str(cell.get("reason") or "")[:113])
for idx,fn in enumerate(sorted(Path("/tmp").glob("admission524-*.txt"),key=lambda path:path.stat().st_mtime)):
    if not fn.is_file() or fn.is_symlink() or fn.stat().st_uid != os.getuid() or fn.stat().st_size>8e6:
        continue
    print("owned broker",idx+1)
    for line in fn.read_text().splitlines():
        if line.startswith("at ") or any(k in line for k in ("cgo", "go/packag", "go/packages", "LoadWorkspace", "snapshot.initialize", "Snapshot).initialize", "os/exec", "goCommand")):
            print(line[:376])
from collections import Counter
for fn in Path("/tmp").glob("replay524-*.txt"):
    if not fn.is_file() or fn.is_symlink() or fn.stat().st_uid != os.getuid() or fn.stat().st_size>8e6:
        continue
    groups=Counter()
    probes=Counter()
    shapes=Counter()
    stages=Counter()
    for line in fn.read_text().splitlines():
        if line.startswith("probe "):
            parts=line.split()
            probes[tuple(parts[1:])]+=1
            continue
        if line.startswith('asm-shape '):
            shapes[line[10:]]+=1
            continue
        if line.startswith('stages '):
            _,a,sz,dep,driver,obj,cpp=line.split()
            stages[a,'driver']+=int(driver)
            stages[a,'obj']+=int(obj)
            stages[a,'cpp']+=int(cpp)
            stages[a,'count']+=1
            continue
        if line.startswith("call "):
            fields=line.split()
            groups[tuple(fields[1:-1])]+=int(fields[-1])
        else:
            if groups:
                print("TIME calls",sum(groups.values()),len(groups),groups.most_common(9))
                groups.clear()
            print("TIME",line[:130])
    print("COST",stages)
    for shape,count in shapes.most_common(24):
        safe=set("asm asm__ __volatile__ volatile memory r w x cc _ __volatile nop yield isb dsb dmb msr mrs mov add b ldr str".split())
        print('SHAPE',count,ascii(re.sub(r'[A-Za-z0-9_]+',lambda m:m[0] if m[0] in safe else "?",shape)))
    print("PROBES",len(probes))
    for key,count in probes.most_common():
        print("PROBE",count," ".join(key))
sys.exit(run.returncode)
