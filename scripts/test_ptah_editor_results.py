"""Replay the published Ptah editor observations against their frozen schedule."""
from datetime import datetime
import gzip
import json
from pathlib import Path
import unittest

import scale_steady_mix_report as checks
import steady_mix


ROOT = Path(__file__).resolve().parents[1] / "research/qualification"
REPORTS = ROOT / "results/ptah-completion"

# The workload verdict includes start times. The editor latency budget is
# independent, so retain the earlier misses even when the workload passed.
# Each row gives the fork suffix, late starts and completion p95 in milliseconds.
RUNS = {
    "c19d0c7f": (12, 123, 312.20),
    "7690cf3e": (13, 0, 378.94),
    "022ce56c": (14, 0, 220.93),
    "c249dac4": (21, 3, 322.61),
    "c249dac4-repeat": (21, 0, 399.17),
    "c249dac4-third": (21, 10, 335.56),
    "c249dac4-fourth": (21, 0, 137.96),
}


class PtahEditorResults(unittest.TestCase):
    def test_schedule_and_completion(self):
        plan = steady_mix.schedule(json.loads((ROOT / "steady-mix/ptah.json").read_bytes()), 8675309, 10, 10)
        self.assertEqual(plan["scheduleSHA256"], "dacfeee311d2affe4fe473bebae34b6f1a85fc1db195398b813bd56119e16b54")
        self.assertEqual({p.name for p in REPORTS.glob("*.json.gz")}, {f"{k}.json.gz" for k in RUNS})
        for name, (suffix, late, p95) in RUNS.items():
            with self.subTest(run=name):
                with gzip.open(REPORTS / f"{name}.json.gz") as source:
                    row = json.load(source)
                self.assertIn("revision " + name.split("-")[0], row["brokerVersion"])
                self.assertEqual(row["arm"], "shared-engine")
                self.assertEqual(row["forkModules"], {
                    "github.com/go-extras/golang-tools": f"v0.53.1-goplsd.{suffix}",
                    "github.com/go-extras/golang-tools/gopls": f"v0.25.0-goplsd.{suffix}",
                })
                self.assertEqual(row["scheduleSHA256"], plan["scheduleSHA256"])
                self.assertEqual(row["expectationsSHA256"],
                                 "8b55f2db7848d2c2d640709bda39daa340de0b41f398000979fdf63b22b9da64")
                self.assertLessEqual(row["loadBefore"][0], 1.5)
                checks.check_attachments(row, 10)
                for key in ("topologyBefore", "topologyAfter"):
                    topology = row[key]
                    self.assertEqual(topology["brokerSHA256"], row["brokerSHA256"])
                    self.assertEqual(topology["backendProcesses"], 0)
                    self.assertEqual(topology["engine"], "embedded")
                    self.assertEqual(topology["editorSessions"], 10)
                    self.assertEqual(topology["indexedClients"], 10)

                ledger = steady_mix.Ledger(plan)
                for answer in row["ledger"]:
                    key = answer["id"]
                    self.assertNotIn(key, ledger.rows)
                    event = ledger.expected[key]
                    for field in ("client", "worktree", "minute", "kind"):
                        self.assertEqual(answer[field], event[field])
                    ledger.rows[key] = answer
                self.assertFalse(ledger.missing())
                summary = steady_mix.reduce(ledger)
                self.assertEqual(summary, row["mix"])
                self.assertEqual(summary["outcomes"], {"correct": 8300})
                self.assertEqual(summary["lateCount"], late)
                self.assertEqual(row["status"], "FAIL" if late else "PASS")
                self.assertEqual(row["status"], summary["status"])
                if not late:
                    checks.check_ledger(row, plan)
                completion = summary["kinds"]["completion"]
                self.assertEqual(completion["samples"], 500)
                self.assertEqual(round(completion["p95Ms"], 2), p95)

    def test_same_archive_and_container_samples(self):
        observed = [
            ("", 642.41, 641.24), ("-repeat", 937.97, 545.99),
            ("-third", 742.54, 719.37), ("-fourth", 165.58, 0.00),
        ]
        for suffix, cpu, during in observed:
            name = "c249dac4" + suffix
            with self.subTest(run=name):
                with gzip.open(REPORTS / f"{name}.json.gz") as source:
                    row = json.load(source)
                self.assertEqual(row["publication"]["archiveSHA256"],
                                 "419ddd3367a1dbe8086375ba96d0e88d1b71958706bb5d7502c1e228d358037c")
                self.assertEqual(row["brokerSHA256"],
                                 "16214addd4a978b21a669b054975bbd6b087b04834e39bea5ef6d6f99602969b")
                lines = (REPORTS / f"{name}-load.tsv").read_text().splitlines()
                self.assertEqual(lines[0].split(), ["unixSec", "load1", "containers", "starts", "stops",
                                                    "cpuSeconds", "seconds"])
                samples = [line.split() for line in lines[1:]]
                self.assertTrue(all(len(sample) == 7 for sample in samples))
                self.assertEqual(round(sum(float(sample[5]) for sample in samples), 2), cpu)
                begin, end = (datetime.fromisoformat(row[key]).timestamp()
                              for key in ("startedAt", "finishedAt"))
                overlap = [sample for sample in samples if begin <= float(sample[0]) < end]
                self.assertLess(float(overlap[0][0]) - begin, 10)
                self.assertLess(end - float(overlap[-1][0]), 10)
                self.assertEqual(round(sum(float(sample[5]) for sample in overlap), 2), during)
