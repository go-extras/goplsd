#!/usr/bin/env python3
"""Reduce the traces of the worktree demo to one report and to the data of the film.

Every number in the film comes from this reducer. See docs/demo.md for the definitions.
"""

import argparse
import bisect
import gzip
import hashlib
import json
from pathlib import Path
import statistics
import sys

import demo_workload as workload

SHARED, GOPLSD = "shared-gopls", "goplsd"
ARMS = (SHARED, GOPLSD)
CPU_WINDOW = 1.0  # seconds over which a rate is averaged


def digest(path):
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def rank(values, fraction):
    """Nearest-rank percentile."""
    ordered = sorted(values)
    return ordered[max(0, -(-len(ordered) * fraction // 1).__int__() - 1)] if ordered else None


def latency(rows):
    values = [row["ms"] for row in rows]
    return {"count": len(values), "p50Ms": rank(values, .5), "p95Ms": rank(values, .95), "maxMs": max(values, default=None)}


class Reduced:
    """One run, checked against its plan and its frozen answers."""

    def __init__(self, directory, manifest_path, expected_path):
        self.record = json.loads((directory / "run.json").read_text())
        for name, path in (("manifestSHA256", manifest_path), ("expectedSHA256", expected_path),
                           ("traceSHA256", directory / "trace.jsonl"), ("answersSHA256", directory / "answers.json.gz")):
            if self.record[name] != digest(path):
                raise ValueError(f"{directory.name}: {name} does not match its file")
        self.arm, self.manifest = self.record["arm"], json.loads(manifest_path.read_text())
        self.control = self.record.get("control")
        self.plan = workload.Plan(workload.control(self.manifest, self.control) if self.control else self.manifest)
        self.expected = json.loads(expected_path.read_text())["answers"]
        self.answers = json.loads(gzip.decompress((directory / "answers.json.gz").read_bytes()))
        self.events = [json.loads(line) for line in (directory / "trace.jsonl").read_text().splitlines()]
        self.samples = [row for row in self.events if row["type"] == "sample" and "cpuSeconds" in row]
        self.begins = {row["id"]: row["t"] for row in self.events if row["type"] == "begin"}
        self.results = {}
        for row in self.events:
            if row["type"] == "result":
                if row["id"] in self.results:
                    raise ValueError(f"{directory.name}: task {row['id']} has two results")
                self.results[row["id"]] = row
        end = [row for row in self.events if row["type"] == "end"]
        if len(end) != 1:
            raise ValueError(f"{directory.name}: the run has no single end")
        self.end = end[0]
        self.check()

    def check(self):
        """Judge every stored answer again. The driver's own verdict is not trusted."""
        for task in self.plan.tasks:
            row = self.results.get(task["id"])
            if row is None:
                if self.end["outcome"] != "aborted":
                    raise ValueError(f"task {task['id']} has no result")
                continue
            if task["kind"] == "query" and "answer" in row:
                rows = self.answers[row["answer"]]
                if row["count"] != len(rows) or row["outcome"] != workload.judge(rows, task["variant"], task["probe"], self.expected, self.manifest):
                    raise ValueError(f"the recorded outcome of task {task['id']} does not match its answer")
            elif task["kind"] == "query" and row["outcome"] == "ok":
                raise ValueError(f"task {task['id']} passed without an answer")
        if self.end["outcome"] != "aborted" and self.outcomes() != self.record["outcomes"]:
            raise ValueError("the recorded outcomes differ from the trace")

    def outcomes(self):
        counts = dict.fromkeys(workload.OUTCOMES, 0)
        for row in self.results.values():
            counts[row["outcome"]] += 1
        return counts

    def rows(self, stage=None, group=None, tree=None):
        return [self.results[task["id"]] for task in self.plan.tasks
                if task["kind"] == "query" and task["id"] in self.results and self.results[task["id"]]["outcome"] == "ok"
                and stage in (None, task["stage"]) and group in (None, task["group"]) and tree in (None, task["tree"])]

    def at(self, moment):
        """The last sample that was complete at a moment."""
        index = bisect.bisect_right(self.samples, moment, key=lambda row: row["t"])
        return self.samples[index - 1] if index else None

    def stages(self):
        marks = [(row["stage"], row["t"]) for row in self.events if row["type"] == "stage"]
        ends = [mark for _, mark in marks[1:]] + [self.end["t"]]
        out = {}
        for (name, begun), ended in zip(marks, ends):
            before, after = self.at(begun), self.at(ended)
            row = {"startSeconds": begun, "seconds": round(ended - begun, 3), "latency": latency(self.rows(name))}
            if before and after:
                row["cpuSeconds"] = round(after["cpuSeconds"] - before["cpuSeconds"], 3)
            out[name] = row
        return out

    def growth(self):
        """Levels at each worktree count: the last sample before the next worktree joins, or before the next stage for the last one."""
        attaches = {task["tree"]: task for task in self.plan.tasks if task["kind"] == "attach"}
        ready = {row["tree"]: row["ms"] for row in self.events if row["type"] == "ready"}
        out = []
        for tree, task in sorted(attaches.items()):
            if task["id"] not in self.begins:
                break
            following = attaches.get(tree + 1)
            if following:
                limit = self.begins.get(following["id"])
            else:
                later = [row["t"] for row in self.events if row["type"] == "stage" and row["t"] > self.begins[task["id"]]]
                limit = min(later, default=self.end["t"])
            joined = self.results.get(task["id"], {}).get("outcome") == "ok"
            level = self.at(limit) if limit is not None and joined else None
            out.append({"worktrees": tree, "variant": task["variant"], "firstAnswerMs": ready.get(tree),
                        "footprintBytes": level and level["footprintBytes"], "descriptors": level and level["descriptors"],
                        "processes": level and level["processes"], "cpuSeconds": level and level["cpuSeconds"]})
        return out

    def summary(self):
        end = self.end["t"]
        failed = [name for name in workload.OUTCOMES if name != "ok" and self.outcomes()[name]]
        row = {
            "arm": self.arm, "outcome": self.end["outcome"], "seconds": end, "tasks": len(self.plan.tasks), "outcomes": self.outcomes(),
            "failedKinds": failed, "answers": latency(self.rows()), "stages": self.stages(), "growth": self.growth(),
            "groups": {name: latency(self.rows(group=name)) for name in ("first", "single", "concurrent", "background")},
        }
        sustained = self.plan.steps[-1]
        if sustained["kind"] == "queries":
            ids = [task["id"] for lane in sustained["lanes"] for task in lane]
            done = [self.results[number]["t"] for number in ids if number in self.results]
            started = [self.begins[number] for number in ids if number in self.begins]
            if len(done) == len(ids) == len(started):
                correct = sum(self.results[number]["outcome"] == "ok" for number in ids)
                row["sustainedAnswersPerSecond"] = round(correct / (max(done) - min(started)), 1)
        if self.samples:
            last, opened = self.samples[-1], [sample["descriptors"] for sample in self.samples if sample["descriptors"] is not None]
            row.update(cpuSeconds=last["cpuSeconds"], peakFootprintBytes=max(sample["footprintBytes"] for sample in self.samples),
                       finalFootprintBytes=last["footprintBytes"], peakDescriptors=max(opened, default=None),
                       diskReadBytes=last["diskReadBytes"], diskWrittenBytes=last["diskWrittenBytes"],
                       collectorSeconds=next((event["collectorSeconds"] for event in self.events if "collectorSeconds" in event), None))
        else:
            row["resources"] = next((event["reason"] for event in self.events if event["type"] == "telemetry" and "reason" in event),
                                    "the run ended before the first sample")
        return row

    def joining(self):
        """What the last stage of a control run cost, from its first moment to its end."""
        begun = max(row["t"] for row in self.events if row["type"] == "stage")
        tree = self.manifest["controls"]["joining"]
        row = {"outcomes": self.outcomes(), "seconds": round(self.end["t"] - begun, 3),
               "backgroundP95Ms": latency(self.rows(group="background"))["p95Ms"],
               "firstAnswerMs": next((event["ms"] for event in self.events if event["type"] == "ready" and event["tree"] == tree), None)}
        for name in ("cpuSeconds", "footprintBytes", "descriptors", "diskReadBytes", "diskWrittenBytes"):
            # A sample has no descriptor count when a process ended while it was read. The one before it counts then.
            known = [(sample["t"], sample[name]) for sample in self.samples if sample[name] is not None]
            before = [value for moment, value in known if moment <= begun]
            row[name] = round(known[-1][1] - before[-1], 3) if before else None
        return row

    def film(self):
        """The events the film replays, without a private path."""
        series = []
        for index, row in enumerate(self.samples):
            earlier = self.samples[max(0, bisect.bisect_left(self.samples, row["t"] - CPU_WINDOW, key=lambda item: item["t"]) - 1)]
            span = row["t"] - earlier["t"]

            def rate(name):
                return max(0, row[name] - earlier[name]) / span if span > 0 else 0
            series.append({"t": row["t"], "cores": round(rate("cpuSeconds"), 3), "memory": row["footprintBytes"], "files": row["descriptors"],
                           "processes": row["processes"], "read": round(rate("diskReadBytes")), "written": round(rate("diskWrittenBytes"))})
        tasks = []
        for task in self.plan.tasks:
            row = self.results.get(task["id"])
            if row is None or task["id"] not in self.begins and row["outcome"] != "skipped":
                continue
            tasks.append({"id": task["id"], "kind": task["kind"], "stage": task["stage"], "tree": task["tree"] or 0, "probe": task.get("probe", ""),
                          "variant": task.get("variant", ""), "start": self.begins.get(task["id"], row["t"]), "end": row["t"],
                          "ms": row.get("ms", 0), "outcome": row["outcome"], "count": row.get("count", 0),
                          "background": task.get("group") == "background"})
        return {"arm": self.arm, "tasks": tasks, "samples": series, "end": self.end["t"], "outcome": self.end["outcome"],
                "stages": {name: row["startSeconds"] for name, row in self.stages().items()},
                "build": self.record["goplsd" if self.arm == GOPLSD else "gopls"]}


def ratio(pair, value):
    first, second = value(pair[SHARED]), value(pair[GOPLSD])
    return round(second / first, 4) if first and second is not None else None


METRICS = {
    "seconds": lambda row: row["seconds"], "cpuSeconds": lambda row: row.get("cpuSeconds"),
    "peakFootprintBytes": lambda row: row.get("peakFootprintBytes"), "finalFootprintBytes": lambda row: row.get("finalFootprintBytes"),
    "peakDescriptors": lambda row: row.get("peakDescriptors"),
    "answersP50Ms": lambda row: row["answers"]["p50Ms"], "answersP95Ms": lambda row: row["answers"]["p95Ms"],
    "sustainedAnswersPerSecond": lambda row: row.get("sustainedAnswersPerSecond"),
}


def spread(values):
    known = [value for value in values if value is not None]
    return {"median": statistics.median(known), "min": min(known), "max": max(known), "count": len(known)} if known else None


def median_growth(pairs, arm):
    """The curves by worktree count. A point needs a value from every pair."""
    curves = [{row["worktrees"]: row for row in pair[arm]["growth"]} for pair in pairs.values()]
    out = []
    for tree in sorted(curves[0]):
        point = {"worktrees": tree}
        for name in ("firstAnswerMs", "footprintBytes"):
            values = [curve.get(tree, {}).get(name) for curve in curves]
            point[name] = None if None in values else statistics.median(values)
        out.append(point)
    return out


def representative(pairs):
    """The pair whose ratio of total times is closest to the median; the earliest one on a tie."""
    ratios = {number: ratio(pair, METRICS["seconds"]) for number, pair in pairs.items()}
    middle = statistics.median(ratios.values())
    return min(ratios, key=lambda number: (round(abs(ratios[number] - middle), 6), number))


def marginal(directory, manifest_path, expected_path):
    """Compare each case with the run of the same repeat in which no worktree joined."""
    attempts = json.loads((directory / "controls.json").read_text())["attempts"]
    runs = {attempt["directory"]: Reduced(directory / attempt["directory"], manifest_path, expected_path) for attempt in attempts}
    rows = {(attempt["arm"], attempt["case"], attempt["repeat"]): runs[attempt["directory"]].joining()
            for attempt in attempts if attempt["valid"]}
    plan = next(iter(runs.values())).manifest["controls"]
    base = next(case for case, variant in plan["cases"].items() if variant is None)
    added = {arm: {} for arm in ARMS}
    for arm in ARMS:
        for case in plan["cases"]:
            if case == base:
                continue
            repeats = [(rows[arm, case, repeat], rows[arm, base, repeat]) for repeat in range(1, plan["repeats"] + 1)]
            if any(row["outcomes"][name] for pair in repeats for row in pair for name in workload.OUTCOMES if name != "ok"):
                continue  # A worktree that did not join, or that got a wrong answer, has no cost to report.
            differences = {name: spread([None if None in (joined[name], alone[name]) else round(joined[name] - alone[name], 3)
                                         for joined, alone in repeats])
                           for name in ("cpuSeconds", "footprintBytes", "descriptors", "diskReadBytes", "diskWrittenBytes", "backgroundP95Ms")}
            added[arm][case] = dict(differences, firstAnswerMs=spread([joined["firstAnswerMs"] for joined, _ in repeats]))
    outcomes = {arm: {name: sum(row["outcomes"][name] for (side, _, _), row in rows.items() if side == arm) for name in workload.OUTCOMES}
                for arm in ARMS}
    detail = [dict(rows[key], arm=key[0], case=key[1], repeat=key[2]) for key in sorted(rows)]
    return {"joining": plan["joining"], "added": added, "outcomes": outcomes, "runs": detail, "attempts": attempts}, list(runs.values())


def build(directory, manifest_path, expected_path, controls=None):
    series = json.loads((directory / "series.json").read_text())
    runs = {}
    for attempt in series["attempts"]:
        for arm in ARMS:
            runs[attempt["pair"], arm] = Reduced(directory / f"pair{attempt['pair']:02}-{arm}", manifest_path, expected_path)
    pairs = {number: {arm: runs[number, arm].summary() for arm in ARMS} for number in series["pairs"]}
    if not pairs:
        raise ValueError("the series has no valid pair")
    shown = representative(pairs)
    first = runs[shown, GOPLSD]
    report = {
        "format": 1, "manifest": series["manifest"], "manifestSHA256": digest(manifest_path), "expectedSHA256": digest(expected_path),
        "host": first.record["host"], "go": first.record["go"], "gopls": first.record["gopls"], "goplsd": first.record["goplsd"],
        "complete": series["complete"], "attempts": series["attempts"], "shownPair": shown,
        "pairs": {str(number): pair for number, pair in pairs.items()},
        "values": {name: {arm: spread([value(pair[arm]) for pair in pairs.values()]) for arm in ARMS} for name, value in METRICS.items()},
        "ratios": {name: spread([ratio(pair, value) for pair in pairs.values()]) for name, value in METRICS.items()},
        "outcomes": {arm: {name: sum(pair[arm]["outcomes"][name] for pair in pairs.values()) for name in workload.OUTCOMES} for arm in ARMS},
    }
    others = []
    if controls:
        report["controls"], others = marginal(controls, manifest_path, expected_path)
    # Runs of one series must use the same programs on the same host.
    for run in [*runs.values(), *others]:
        if any(run.record[name] != first.record[name] for name in ("host", "go", "gopls", "goplsd", "driver")):
            raise ValueError("the runs of the series used different programs or hosts")
    manifest = first.manifest
    film = {
        "format": 1, "title": manifest["title"], "trees": first.plan.trees, "tasks": len(first.plan.tasks),
        "stages": [{"id": stage["id"], "title": stage["title"], "tasks": sum(task["stage"] == stage["id"] for task in first.plan.tasks)}
                   for stage in manifest["stages"]],
        "probes": {probe["id"]: Path(probe["file"]).parent.name + "." + probe["symbol"] for probe in manifest["probes"]},
        "variants": {name: variant["label"] for name, variant in manifest["variants"].items()},
        "arms": [runs[shown, arm].film() for arm in ARMS],
        "summary": {"shownPair": shown, "pairs": len(pairs), "values": report["values"], "ratios": report["ratios"], "outcomes": report["outcomes"],
                    "growth": {arm: median_growth(pairs, arm) for arm in ARMS}, "joining": report.get("controls", {}).get("joining", 0),
                    "added": report.get("controls", {}).get("added", {}),
                    "controlFailures": {arm: sum(count for name, count in counts.items() if name != "ok")
                                        for arm, counts in report.get("controls", {}).get("outcomes", {}).items()}},
        "host": report["host"], "go": report["go"]["version"],
    }
    return report, film


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--series", type=Path, required=True)
    parser.add_argument("--controls", type=Path, help="directory written by demo_run.py controls")
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--expected", type=Path)
    parser.add_argument("--report", type=Path, required=True)
    parser.add_argument("--film", type=Path, required=True)
    args = parser.parse_args(argv)
    expected = args.expected or args.manifest.with_name(args.manifest.stem + ".expected.json")
    report, film = build(args.series, args.manifest, expected, args.controls)
    for path, value in ((args.report, report), (args.film, film)):
        path.write_text(json.dumps(value, indent=1, sort_keys=True) + "\n", encoding="utf-8")
    print(json.dumps({"shownPair": report["shownPair"], "ratios": {name: row and row["median"] for name, row in report["ratios"].items()},
                      "outcomes": report["outcomes"]}, indent=1))
    return 0


if __name__ == "__main__":
    sys.exit(main())
