"""Sample idle client processes for resident heap ballast (#431).

Starts goplsd serve, then N idle `goplsd lsp` relays and N idle stock
`gopls serve` processes that receive no request, and samples their
smaps_rollup for a fixed time. Every process links gopls's cache package,
which allocates a 100 MB ballast at init. Untouched, those pages are not
resident; the record shows how often and how much of them become resident.

Usage: python3 ballast.py GOPLSD GOPLS GO ROOT WORK OUTPUT [COUNT] [SECONDS]
"""

import json
import os
from pathlib import Path
import subprocess
import sys
import time


def rollup(pid):
    values = {}
    for line in Path(f"/proc/{pid}/smaps_rollup").read_text().splitlines():
        key, _, rest = line.partition(":")
        if key in ("Rss", "Pss", "Pss_Anon", "AnonHugePages"):
            values[key] = int(rest.split()[0])
    return values


def main():
    goplsd, gopls, go, root, work, output = sys.argv[1:7]
    count = int(sys.argv[7]) if len(sys.argv) > 7 else 10
    seconds = float(sys.argv[8]) if len(sys.argv) > 8 else 180
    work = Path(work)
    work.mkdir(mode=0o700, parents=True)
    env = {"PATH": f"{Path(go).parent}:/usr/bin:/bin", "HOME": str(work), "XDG_CACHE_HOME": str(work / "xdg"),
           "GOTOOLCHAIN": "local", "GOENV": "off", "GOTELEMETRY": "off", "GOPROXY": "off", "GOFLAGS": "-mod=readonly"}
    runtime = work / "r"
    service = subprocess.Popen([goplsd, "serve", "--runtime-dir", runtime, "--config-dir", work / "c", "--go", go],
                               env=env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                               stderr=subprocess.DEVNULL, start_new_session=True)
    processes = []
    try:
        deadline = time.monotonic() + 60
        while not (runtime / "broker.sock").is_socket():
            if time.monotonic() > deadline:
                raise RuntimeError("service did not start")
            time.sleep(.05)
        subprocess.check_call([goplsd, "project", "add", "--root", root, "--discovery", "none",
                               "--runtime-dir", runtime, "--json"], env=env, stdout=subprocess.DEVNULL)
        for _ in range(count):
            processes.append(("goplsd-lsp", subprocess.Popen(
                [goplsd, "lsp", "--root", root, "--runtime-dir", runtime], env=env, stdin=subprocess.PIPE,
                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, start_new_session=True)))
            processes.append(("gopls", subprocess.Popen(
                [gopls, "serve"], cwd=root, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL, start_new_session=True)))
        samples = []
        started = time.monotonic()
        while time.monotonic() - started < seconds:
            time.sleep(10)
            row = {"at": round(time.monotonic() - started), "processes": []}
            for kind, proc in processes:
                try:
                    row["processes"].append({"kind": kind, **rollup(proc.pid)})
                except OSError:
                    row["processes"].append({"kind": kind, "exited": proc.poll()})
            samples.append(row)
        summary = {}
        for kind in ("goplsd-lsp", "gopls"):
            last = [p for p in samples[-1]["processes"] if p["kind"] == kind and "Rss" in p]
            peak = {}
            for row in samples:
                for index, p in enumerate(q for q in row["processes"] if q["kind"] == kind):
                    if "Pss_Anon" in p:
                        peak[index] = max(peak.get(index, 0), p["Pss_Anon"])
            summary[kind] = {
                "processes": len(last),
                "lastPssAnonMiB": sorted(round(p["Pss_Anon"] / 1024) for p in last),
                "lastAnonHugePagesMiB": sorted(round(p["AnonHugePages"] / 1024) for p in last),
                "peakPssAnonMiB": sorted(round(value / 1024) for value in peak.values()),
                "residentBallastProcesses": sum(value > 64 * 1024 for value in peak.values()),
            }
        result = {"format": 1, "count": count, "seconds": seconds, "summary": summary, "samples": samples,
                  "transparentHugePages": Path("/sys/kernel/mm/transparent_hugepage/enabled").read_text().strip(),
                  "kernel": os.uname().release}
        Path(output).write_text(json.dumps(result, indent=1) + "\n")
        print(json.dumps(summary, indent=1))
    finally:
        for _, proc in processes:
            proc.kill()
            proc.wait()
        subprocess.call([goplsd, "shutdown", "--runtime-dir", runtime, "--json"], env=env,
                        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            service.wait(timeout=30)
        except subprocess.TimeoutExpired:
            service.kill()


if __name__ == "__main__":
    main()
