"""Check the eleventh worktree and same-round control arithmetic."""

import copy
from pathlib import Path
import tempfile
import threading
import unittest

import scale
import scale_steady_mix as mix
import scale_steady_mix_report as report
import steady_admission as admission
import steady_edits
import steady_mix
from test_scale_steady_mix_report import REVISION, observation, prepare, slow
from test_steady_mix_edits import answers


def timeline(case, *, native_increment=10, engine_increment=5):
    additions, controls = [], []
    for index, arm in enumerate((mix.ARMS + mix.ARMS[::-1]) * 2 + mix.ARMS):
        second = index % 2 * 10
        start = index // 2 + 1
        cpu = 300 + 13 * index
        for offset, rows in ((0, controls), (20, additions)):
            delta = (native_increment if arm == mix.NATIVE else engine_increment) if offset else 0
            elapsed = dict(firstCorrectMs=50, attachment={"firstCorrectMs": 15})
            # The whole mix varies by more than an admission adds. Only the window decides.
            rows.append(dict(arm=arm, mixCPUSeconds=9 * cpu - 40 * bool(offset),
                             startedAt=f"2026-01-01T{start:02}:{second+offset:02}:00Z",
                             finishedAt=f"2026-01-01T{start:02}:{second+offset+9:02}:59Z",
                             admissionWindow=dict(result=elapsed if offset else None, startedMs=300000,
                                                  finishedMs=300100, cpuBeforeSeconds=7, cpuAfterSeconds=7 + cpu + delta,
                                                  cpuSampledMs=360010),
                             admissionCase=case if offset else admission.CONTROL))
    return additions, controls


def add_probe(record, expected):
    case = record["admissionCase"]
    attached = case.startswith("attached-")
    native = record["arm"] == mix.NATIVE
    record.update(cpuBeforeSeconds=10, cpuAfterSeconds=10 + record["mixCPUSeconds"])
    for key, present in (("topologyBefore", attached), ("topologyAfter", case != admission.CONTROL)):
        n = 10 + present
        topo = dict(backendProcesses=int(native), indexedContexts=n, editorSessions=n, indexedClients=n)
        if native:
            topo.update(nativeSessions=n, nativeBackends=1)
        else:
            topo.update(engine="embedded", sessions={"editors": n}, brokerSHA256=record["brokerSHA256"],
                        work=dict.fromkeys((*admission.COUNTERS, *admission.GAUGES), 20))
        record[key] = topo
    record["admissionWindow"].update(result=None)
    if case == admission.CONTROL:
        return
    plan = steady_edits.recipe(expected["corpus"])
    state = admission.phase(case)
    nav = expected["admissionNavigation"]
    initial = "base" if attached else state
    record["admissionWindow"]["result"] = dict(
        firstCorrectMs=99, state=state, sourceSHA256=plan["sha256"][state],
        attachment=dict(record["attachments"][0], worktree=10),
        answers=expected["editAnswers"][state], probes=steady_edits.probes(plan, state),
        warmAnswers=expected["editAnswers"]["base"] if attached else None, routes=["shared-index"] * 2,
        initialNavigationSHA256=steady_mix.digest(nav[initial]), navigationSHA256=steady_mix.digest(nav[state]))


class AdmissionTests(unittest.TestCase):
    def test_control_and_admission_use_the_same_interval(self):
        for active in (False, True):
            now, called, read = [150], [], []

            def advance(delta):
                now[0] += delta

            def action():
                called.append(now[0])
                advance(4)
                return "work"

            def cpu():
                read.append(now[0])
                return now[0] / 10

            value = admission.during_mix(now[0], 10, action if active else None, cpu, clock=lambda: now[0], sleep=advance)
            self.assertEqual(now[0], 750)
            self.assertEqual(called, [450] if active else [])
            self.assertEqual(read, [450, 510])
            self.assertEqual(admission.cpu_seconds({"admissionWindow": value, "mixCPUSeconds": 99}), 6)
            self.assertEqual(value["result"], "work" if active else None)
            admission.check_window(value, 10, 600010)
            for change in (dict(startedMs=299999), dict(startedMs=305001), dict(finishedMs=601000), dict(finishedMs=360001),
                           dict(cpuAfterSeconds=44), dict(cpuBeforeSeconds=-1), dict(cpuSampledMs=359999),
                           dict(cpuSampledMs=365001), dict(cpuSampledMs=None)):
                with self.assertRaises(ValueError):
                    admission.check_window(dict(value, **change), 10, 600010)
            for duration in (599999, 605001):
                with self.assertRaises(ValueError):
                    admission.check_window(value, 10, duration)

    def test_an_admission_longer_than_the_window_has_no_cpu_result(self):
        now = [0]

        def advance(delta):
            now[0] += delta

        value = admission.during_mix(0, 10, lambda: advance(61), lambda: now[0], clock=lambda: now[0], sleep=advance)
        self.assertIsNone(value["cpuAfterSeconds"])
        admission.check_window(value, 10, 600010)
        self.assertIsNone(admission.cpu_seconds({"admissionWindow": value, "mixCPUSeconds": 99}))
        # A one-minute trial has only half a minute after its midpoint.
        now[0] = 0
        value = admission.during_mix(0, 1, None, lambda: now[0], clock=lambda: now[0], sleep=advance)
        self.assertEqual((value["cpuBeforeSeconds"], value["cpuAfterSeconds"]), (30, 60))
        admission.check_window(value, 1, 60010)

    def test_the_foreground_runs_beside_the_clients_and_failures_join_them(self):
        ready, done, joined = threading.Event(), threading.Event(), threading.Event()
        event = dict(id="query", at=0, client="agent", worktree=0, kind="search", minute=0)
        frozen = dict(events=[event])

        def foreground(origin):
            self.assertTrue(ready.wait(5))
            done.set()
            raise ValueError("admission failed")

        def background(_):
            ready.set()
            if done.wait(5):
                joined.set()
            return "correct", None

        with self.assertRaisesRegex(ValueError, "admission failed"):
            steady_mix.run(frozen, {("agent", 0): background}, steady_mix.Ledger(frozen), during=foreground)
        self.assertTrue(joined.is_set())

    def test_subtract_the_right_control_and_keep_all_five_differences(self):
        for case in admission.CELLS:
            runs, controls = timeline(case)
            gates = report.incremental_gates(case, runs, controls)
            self.assertEqual("mcpFirstCorrectMs" in gates, not case.startswith("attached-"))
            cpu = gates["incrementalCPUSeconds"]
            self.assertEqual(cpu["maxRatio"], 1.0 if admission.phase(case) == "api" else .50)
            self.assertEqual(cpu["status"], "PASS")
            self.assertEqual(cpu["pairs"], [dict(native=10, engine=5, ratio=.5)] * 5)
            for i, delta in ((0, 0), (1, -1), (2, -1), (3, -1), (0, None), (1, None)):
                changed = copy.deepcopy(runs)
                changed[i]["admissionWindow"]["cpuAfterSeconds"] = None if delta is None else (
                    controls[i]["admissionWindow"]["cpuAfterSeconds"] + delta)
                value = report.incremental_gates(case, changed, controls)["incrementalCPUSeconds"]
                self.assertEqual(value["status"], "BLOCKED")
                self.assertIsNone(value["medianRatio"])
                self.assertEqual(len(value["pairs"]), 5)
            for broken in (controls[:-2], controls[::-1], controls[2:] + controls[:2], runs):
                with self.assertRaises(ValueError):
                    report.incremental_gates(case, runs, broken)

    def test_reports_of_an_older_driver_use_the_whole_mix(self):
        runs, controls = timeline("identical")
        for rows, extra in ((runs, 1), (controls, 0)):
            for row in rows:
                row["mixCPUSeconds"] = 500 + extra * (40 if row["arm"] == mix.NATIVE else 10)
        with self.assertRaisesRegex(ValueError, "different intervals"):
            old = copy.deepcopy(controls)
            del old[0]["admissionWindow"]["cpuSampledMs"]
            report.incremental_gates("identical", runs, old)
        self.assertEqual(report.incremental_gates("identical", runs, controls)["incrementalCPUSeconds"]["scope"],
                         "minute from the admission")
        for row in (*runs, *controls):
            for key in ("cpuBeforeSeconds", "cpuAfterSeconds", "cpuSampledMs"):
                del row["admissionWindow"][key]
        cpu = report.incremental_gates("identical", runs, controls)["incrementalCPUSeconds"]
        self.assertEqual((cpu["scope"], cpu["medianRatio"]), ("whole mix", .25))

    def test_classify_halving_and_parity_separately(self):
        for case in admission.CELLS:
            for delta in (6, 11):
                actual = report.incremental_gates(case, *timeline(case, engine_increment=delta))
                passed = delta == 6 and case.endswith("api")
                self.assertEqual(actual["incrementalCPUSeconds"]["status"], "PASS" if passed else "FAIL")

    def test_five_alternating_pairs_with_real_ledgers_and_synthetic_timings(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            frozen, _ = prepare(directory)
            path = directory / "expectations.json"
            expected = scale.read_manifest(path)
            expected["editAnswers"] = answers(steady_edits.recipe("ptah"))
            expected["admissionNavigation"] = {s: {k: {"selected": ["root.go"], "spans": [["root.go", 2, 1, 2, 3]]}
                                                    for k in ("0:definition", "0:references")} for s in admission.STATES}
            scale.dump(path, expected)
            templates = {arm: observation(arm, frozen, scale.digest(path), 0) for arm in mix.ARMS}
            paths = [[], []]
            for group, records in enumerate(timeline("attached-api")):
                for index, record in enumerate(records):
                    item = copy.deepcopy(dict(templates[record["arm"]], **record))
                    # An eleven-worktree peak is not the ten-worktree steady budget.
                    if item["arm"] == mix.ENGINE:
                        item["steadyMemoryBytes"] = 999
                        item["sampledResources"]["memorySamplesBytes"][0] = 999
                    add_probe(item, expected)
                    out = directory / f"{group}-{index}.json"
                    scale.dump(out, item)
                    paths[group].append(out)
            trial, controls = paths
            value = report.compare_boundary(directory, trial, controls, REVISION, "attached-api")
            self.assertEqual(value["status"], "PASS")
            self.assertEqual(value["gates"]["incrementalCPUSeconds"]["medianRatio"], .5)
            self.assertEqual(len(value["controls"]), 10)
            self.assertEqual(value["controls"][1]["engineWorkDelta"]["SharedBinds"], 0)
            self.assertIn("mix", value["observations"][0])
            with self.assertRaises(ValueError):
                report.compare(directory, trial, REVISION)
            with self.assertRaises(ValueError):
                report.compare_boundary(directory, trial, controls, REVISION, "api")
            # A baseline that starts late in the control or beside the admission
            # fails the comparison. The CPU differences stay visible.
            for group, bad, label in ((controls, 0, admission.CONTROL), (trial, 0, "attached-api")):
                with self.subTest(late=label):
                    kept = scale.read_manifest(group[bad])
                    self.assertEqual(kept["arm"], mix.NATIVE)
                    scale.dump(group[bad], slow(kept, frozen, late=2, refused=1))
                    result = report.compare_boundary(directory, trial, controls, REVISION, "attached-api")
                    self.assertEqual(result["status"], "FAIL")
                    self.assertNotIn("gates", result)
                    self.assertEqual([(item["case"], item["arm"]) for item in result["problems"]], [(label, mix.NATIVE)])
                    self.assertEqual(result["slowBaseline"]["status"], "PASS")
                    self.assertEqual(result["slowBaseline"]["gates"], value["gates"])
                    self.assertEqual(len(result["slowBaseline"]["controls"]), 10)
                    scale.dump(group[bad], kept)
            # The ten-only arm can be blocked independently of a failed admission.
            scale.dump(controls[0], {"status": "BLOCKED"})
            scale.dump(trial[0], {"status": "FAIL"})
            result = report.compare_boundary(directory, trial, controls, REVISION, "attached-api")
            self.assertEqual(result["status"], "FAIL")
            self.assertNotIn("gates", result)
            self.assertEqual([(item["case"], item["status"]) for item in result["problems"]],
                             [(admission.CONTROL, "BLOCKED"), ("attached-api", "FAIL")])
            # A malformed PASS in either series cannot erase a failure in its peer.
            for bad, failed, label in ((controls, trial, admission.CONTROL), (trial, controls, "attached-api")):
                with self.subTest(invalid=label):
                    scale.dump(bad[0], {"status": "PASS"})
                    scale.dump(failed[0], {"status": "FAIL"})
                    result = report.compare_boundary(directory, trial, controls, REVISION, "attached-api")
                    self.assertEqual(result["status"], "FAIL")
                    self.assertNotIn("gates", result)
                    issues = {problem["case"]: problem for problem in result["problems"]}
                    self.assertEqual(issues[label]["reportedStatus"], "PASS")
                    self.assertEqual(issues[label]["status"], "BLOCKED")
                    self.assertEqual(issues[label]["sha256"], scale.digest(bad[0]))
                    self.assertEqual([item["sha256"] for item in issues.values() if item["status"] == "FAIL"],
                                     [scale.digest(failed[0])])
            sample = scale.read_manifest(trial[1])
            for case in admission.CELLS:
                sample.update(admissionCase=case)
                add_probe(sample, expected)
                admission.check_result(sample, expected, 10, 10, mix.ROUTES[sample["arm"]])
                sample["admissionWindow"]["result"]["routes"] = ["goplsd-engine", "shared-index"]
                admission.check_result(sample, expected, 10, 10, mix.ROUTES[sample["arm"]])
                for key, bad in (("routes", ["native-gopls"] * 2), ("answers", {}), ("sourceSHA256", "0"*64), ("routes", []),
                                 ("probes", []), ("firstCorrectMs", 200), ("navigationSHA256", "0"*64)):
                    changed = copy.deepcopy(sample)
                    changed["admissionWindow"]["result"][key] = bad
                    with self.assertRaises(ValueError):
                        admission.check_result(changed, expected, 10, 10, mix.ROUTES[sample["arm"]])
                for key, bad in (("indexedClients", 10), ("editorSessions", 10), ("work", {})):
                    changed = copy.deepcopy(sample)
                    changed["topologyAfter"][key] = bad
                    with self.assertRaises(ValueError):
                        admission.check_result(changed, expected, 10, 10, mix.ROUTES[sample["arm"]])
