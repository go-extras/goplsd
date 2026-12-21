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


def add_controls(tree):
    from pathlib import Path
    path = tree / "scripts/shared_index_oracle.py"
    src = path.read_text()
    only = 'args.service_request_timeout = replay_service_timeout(args, source["corpus"], spec)'
    assert src.count(only) == 1
    import textwrap,os
    extra = '''
import subprocess as probe_sub, time as probe_time, shutil as probe_shutil
from pathlib import Path as ProbePath
place = ProbePath(__PROBEDIR__)
def note30(*row):
    with (place/"measured.txt").open("a") as out:
        print(*row,file=out,flush=True)
def load30(what, index, state, setting):
    cache=work/("load30-"+what+("-warm" if state != "fresh" else "-fresh"))
    cmd=[str(place/"metadata"),"ckzg" if spec.get("tags", []) else "plain",*setting]
    started=probe_time.monotonic()
    r=probe_sub.run(cmd, env=dict(env,GOCACHE=str(cache),GOCACHEPROG=""),cwd=root,capture_output=True,timeout=240)
    out=r.stdout.decode().split()
    if not all(v.isdigit() for v in out) or len(out)!=7:
        note30("invalid",what,index,state,r.returncode)
    else:
        note30("load",what,index,state,r.returncode,*out,round(1000*(probe_time.monotonic()-started)))
    if state=="fresh" and cache.exists():
        probe_shutil.rmtree(cache)
note30("profile",spec['target'],','.join(spec.get('tags', [])),len(files),len(packages),spec['indexTests'])
def native30(index,state):
    cache=work/("direct30-"+("-warm" if state != "fresh" else str(index)))
    cache.mkdir(exist_ok=True)
    env30=dict(env,GOCACHE=str(cache/"build"),GOCACHEPROG="",GOPLSCACHE=str(cache/"gopls"))
    options30={"buildFlags":["-tags=" + ",".join(spec.get("tags", []))],"directoryFilters":spec.get("directoryFilters",[])}
    query30=next(q for q in queries if q["id"]=="kzg-commitment-wrapper")
    with acceptance_runtime.Trace() as probeTrace:
        started=probe_time.monotonic()
        with oracle_session(args,env30,root,cache,probeTrace,options30) as peer30:
            ready=probe_time.monotonic()
            result30=acceptance_navigation.query(peer30,root,query30,scope,files,probeTrace)
            post=probe_time.monotonic()
            if "definition" not in result30:
                raise ValueError("KZG query does not include a definition")
            note30("gopls",index,state,round((ready-started)*1000),round((post-started)*1000),",".join(result30),result30==expected['answers'][query30["id"]])
    if state=="fresh":
        probe_shutil.rmtree(cache)
sets30=[("kzg",["./crypto/kzg4844"]),("module",[str(root/"..."),"builtin"])]
for what,setting in sets30:
    load30(what,0,"prime",setting)
for index in range(1,6):
    for state in (["warm","fresh"] if index%2 else ["fresh","warm"]):
        for what,setting in (sets30 if index%2 else sets30[::-1]):
            load30(what,index,state,setting)
try:
    native30(0,"prime")
    for index in range(1,6):
        for state in (["warm","fresh"] if index%2 else ["fresh","warm"]):
            native30(index,state)
except Exception as exc30:
    note30("client-error",type(exc30).__name__)
'''.replace('__PROBEDIR__', repr(str(tmp/"compare")))
    key="                    membership = oracle_test_scope.package_membership(scope, packages, spec.get("
    assert src.count(key)==1
    src=src.replace(key, textwrap.indent(extra," "*20)+"\n"+key)
    compile(src, str(path),"exec")
    path.write_text(src)

if __name__=="__main__":
    assert profile in ("native-cgo","native-cgo-ckzg")
    builds={}
    for label,revision in [("before","HEAD~6"),("after","HEAD^")]:
        tree=tmp/("code-"+label)
        subprocess.run(["git","worktree","add","--detach",str(tree),revision], check=True)
        builds[label]=(tree,label,*build(tree,label))
    add_controls(builds["before"][0])
    order=["before","after"] if profile.endswith("ckzg") else ["after","before"]
    ok=True
    for label in order:
        if not measure(*builds[label]):
            ok=False
        if label=="before":
            records=tmp/"compare/measured.txt"
            rows=records.read_text().splitlines() if records.is_file() else []
            for row in rows:
                print("Control",row)
            if len(rows)!=34 or not all(r.startswith("profile ") or
                    (r.startswith("load ") and r.split()[4]=="0") or
                    (r.startswith("gopls ") and r.endswith(" True")) for r in rows):
                ok=False
    sys.exit(0 if ok else 1)
