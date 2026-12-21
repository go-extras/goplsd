"""Summarize the two macOS go-ethereum compiler comparisons without a compiler or SDK."""

import gzip
import json
from pathlib import Path
from statistics import median


def summarize(run):
    print(run["profile"], "job", run["job"])
    for label in ("before", "after"):
        raw = run[label]
        pairs = list(zip(raw["journal"], raw["checks"], strict=True))
        # A timeout can leave the last journal only partly checked. Count it
        # separately, even if it happens to be the cheapest sample.
        complete = [(outer, inner) for outer, inner in pairs if inner[0] == sum(inner[7:])]
        first, *repeat = complete
        print(label, raw["outcomes"]["hybrid-replay.json"], len(complete), "complete of", len(pairs),
              "initial ms", first[0][3] / 1000)
        print("  actions", first[0][0], "replayed", sorted({row[0][1] for row in repeat}))
        print("  repeated ms", median(row[0][3] for row in repeat) / 1000)
        for key, index in (("batch", 2), ("generated", 3), ("link", 4), ("object", 5), ("other", 6)):
            print(" ", key, median(row[1][index] for row in repeat) / 1000)
        print("  outside action loop", median(o[3] - i[1] for o, i in repeat) / 1000)
        print("  initialize ms", raw["operations"][0][3])
        for operation in ("definition", "references"):
            times = [ms for op, _, n, ms, status in raw["operations"]
                     if op == operation and n == 1 and status == "returned"]
            if times:
                print(" ", operation, len(times), "repeat calls, median ms", median(times))
        print("  KZG definition ms",
              [ms for _, probe, _, ms, _ in raw["operations"] if probe == "kzg-commitment-wrapper"])
    for state in ("warm", "fresh"):
        for target in ("kzg", "module"):
            rows = [r for r in run["control"] if r[:2] == ["load", target] and r[3] == state]
            if len(rows) != 5 or any(r[4] or r[11] or not min(r[6:10]) for r in rows):
                raise ValueError(f"{state} {target} package load failed")
            print(state, target, "ms", median(r[5] for r in rows) / 1000)
        rows = [r for r in run["control"] if r[0] == "gopls" and r[2] == state]
        if len(rows) != 5 or any(r[5:] != ["definition", "True"] for r in rows):
            raise ValueError(f"{state} KZG answer differed from the oracle")
        print(state, "new gopls process through KZG definition ms", median(r[4] for r in rows))


if __name__ == "__main__":
    with gzip.open(Path(__file__).with_name("clang-replay.json.gz"), "rt", encoding="utf-8") as file:
        for record in json.load(file):
            summarize(record)
