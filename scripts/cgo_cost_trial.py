"""Disposable paired measurement on a GitHub-hosted Mac. No release artifacts."""
import json
import os
from pathlib import Path
import subprocess
import sys
import time

tmp = Path(os.environ["RUNNER_TEMP"]).resolve()
oracle = Path(".tools/private-gopls/gopls").resolve()
profile = os.environ["PROFILE"]


def instrument(tree, label):
    path = tree / "internal/cgotools/compiler.go"
    src = path.read_text()
    def change(old, new, n=1):
        nonlocal src
        assert src.count(old) == n, (old, src.count(old))
        src = src.replace(old, new)
    change("batch.run(ctx, compiler, workDir)", "flush543()", 2)
    change("var queuedBytes int", """var queuedBytes int
        began543 := time.Now()
        var batches543, generated543, link543, object543, other543 time.Duration
        var cg543,cl543,cq543,ca543,co543 int
        defer func() {
          if len(names)==0 {return}
          elapsed:=time.Since(began543).Microseconds()
          f,err:=os.OpenFile("""+json.dumps(str(tmp/(label+"-checks.txt")))+""",os.O_CREATE|os.O_WRONLY|os.O_APPEND,0600)
          if err==nil {
            _=json.NewEncoder(f).Encode([]int64{int64(len(names)),elapsed,batches543.Microseconds(),generated543.Microseconds(),link543.Microseconds(),object543.Microseconds(),other543.Microseconds(),int64(cq543),int64(cg543),int64(cl543),int64(ca543),int64(co543)})
            _=f.Close()
          }
        }()
        flush543:=func()(bool,error){
          started:=time.Now()
          defer func(){batches543+=time.Since(started)}()
          return batch.run(ctx,compiler,workDir)
        }
    """)
    change("batch = append(batch, call)", "cq543++; batch = append(batch, call)")
    check = "return call.currentSelection(ctx, compiler, workDir, files)"
    change(check, """
        started:=time.Now()
        defer func(){
            elapsed:=time.Since(started)
            switch{
            case call.Link: link543+=elapsed;cl543++
            case call.Assembly!=nil || call.Fortran!=nil: object543+=elapsed;ca543++
            case len(call.Generated)!=0: generated543+=elapsed;cg543++
            default: other543+=elapsed;co543++
            }
        }()
    """+check)
    outer = "return compilerJournal.verify(ctx, directory, func(root *os.Root, names []string) (bool, error) {"
    change(outer, outer+"""
        if len(names) >= 40 {
            began := time.Now()
            defer func(){
                replay, retained := len(names), false
                if v!=nil && v.proof!=nil { replay, retained =len(v.replay),true }
                took:=time.Since(began)
                f,err:=os.OpenFile("""+json.dumps(str(tmp/(label+"-outer.txt")))+""",os.O_CREATE|os.O_WRONLY|os.O_APPEND,0600)
                if err==nil {
                  _=json.NewEncoder(f).Encode([]any{len(names),replay,retained,took.Microseconds()})
                  _=f.Close()
                }
            }()
        }
    """)
    path.write_text(src)
    subprocess.run(["gofmt", "-w", path], check=True)


def build(tree, label):
    instrument(tree, label)
    subprocess.run(["git","add","internal/cgotools/compiler.go"],cwd=tree,check=True)
    subprocess.run(["git","-c","user.name=Measurement","-c","user.email=measurement@localhost.invalid",
                    "commit","-m","Record compiler verification time in the disposable benchmark build"],cwd=tree,check=True)
    dist=tmp/("archive-"+label)
    run=subprocess.run([sys.executable,"-B","scripts/release.py","build","--version","v0.0.0-proof",
                        "--engine","--output",str(dist)],cwd=tree,check=True,stdout=subprocess.PIPE)
    meta=json.loads(run.stdout)
    print("Archive",label,meta["sha256"])
    return dist/Path(meta["archive"]).name,meta["sha256"]


def measure(tree, label, archive, sha):
    out=tmp/("hybrid-"+label)
    started=time.monotonic()
    print("Run",label,profile)
    rc=subprocess.call([sys.executable,"-Bu","scripts/shared_index_oracle.py","campaign-suite",
                "--archive",str(archive),"--sha256",sha,"--output",str(out),
                "--profile","go-ethereum/"+profile,"--frontend","hybrid","--warm-repeats","1",
                "--engine","--oracle-backend",str(oracle),"--oracle-backend-manifest",str(oracle.with_suffix(".manifest.json"))],cwd=tree)
    print("Result",label,rc,round(time.monotonic()-started))
    rows=tmp/(label+"-checks.txt")
    if rows.is_file():
        for row in rows.read_text().splitlines():
            print("Check",label,row)
    outer = tmp/(label+"-outer.txt")
    if outer.is_file():
        for row in outer.read_text().splitlines():
            print("Journal",label,row)
    for path in sorted(out.rglob("*.json")):
        if path.name not in ("oracle.json","report.json","preparation.json","hybrid-replay.json"):
            continue
        record=json.loads(path.read_text())
        print("Outcome",label,path.name,record.get("status"),str(record.get('reason') or '')[:95],record.get("serviceRequestTimeoutSeconds"))
        for e in record.get("runtime",{}).get("operations",[]):
            print("Operation",label,path.name,e.get("operation"),e.get("probe"),e.get("round"),round(e.get("elapsedMs")),e.get("status"))
    cells=list(out.rglob("hybrid-replay.json"))
    if len(cells)!=1 or not rows.is_file() or not outer.is_file():
        return False
    cell=json.loads(cells[0].read_text())
    return rc==0 and cell.get("status")=="PASS" and not cell.get("serviceRequestTimeoutSeconds")


if __name__ == "__main__":
    assert profile=="native-cgo-ckzg"
    ok=True
    for label,revision in [("after","HEAD^"), ("before","HEAD~2")]:
        tree=tmp/("code-"+label)
        subprocess.run(["git","worktree","add","--detach",str(tree),revision], check=True)
        if not measure(tree,label,*build(tree,label)):
            ok=False
    sys.exit(0 if ok else 1)
