"""Tests for the steady-mix freeze and arm runner (#341 step 2)."""

from contextlib import ExitStack, contextmanager, nullcontext, redirect_stderr
import io
import os
import subprocess
import sys
from pathlib import Path
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import release
import scale_steady_mix as mix
import steady_mix


ENGINE_ID = "embedded:github.com/go-extras/golang-tools/gopls@v0.24.0-goplsd.14:go1.27.5:sha256:" + "f" * 64
SOURCE = "package api\n\nfunc N0() {}\n\nfunc use() { N0() }\n"
DEFINITION = [["api/n0.go", 2, 5, 2, 7]]
REFERENCES = [["api/n0.go", 2, 5, 2, 7], ["api/n0.go", 4, 13, 4, 15]]
# Absolute paths that need not exist. A Windows path needs a drive to be
# absolute and to have a file URI.
FAKE_ROOT = Path(os.path.abspath(os.sep))
GOROOT = FAKE_ROOT / "sdk" / "go"


def location(root, line, start, end, name="api/n0.go"):
    return {"uri": (root / name).as_uri(), "range": {"start": {"line": line, "character": start},
                                                      "end": {"line": line, "character": end}}}


def workload():
    return {"format": 1, "corpus": "fixture", "indexEligible": True,
            "profile": {"goos": "linux", "goarch": "amd64", "cgo": False},
            "navigation": [{"file": "api/n0.go", "anchor": "func N0", "token": "N0", "includeDeclaration": True}],
            "search": ["N0"], "files": ["api/n0.go", "api/a.go", "api/b.go"], "packages": ["example.test/api"],
            "symbols": [{"file": "api/n0.go", "symbol": "N0"}],
            "renames": [{"file": "api/n0.go", "symbol": "N0", "newName": "N1"}], "editorFiles": ["editor/e.go"]}


def listed_tools():
    native = mix.acceptance_guard.native_catalog()
    tools = [native[name] for name in mix.acceptance_guard.default_hybrid_tools()]
    for name in (*mix.NAVIGATION_TOOLS.values(), mix.BATCH_TOOL):
        keys = ["queries"] if name == mix.BATCH_TOOL else ["uri", "byteOffset"]
        if name == mix.NAVIGATION_TOOLS["references"]:
            keys.append("includeDeclaration")
        tools.append({"name": name, "inputSchema": {"type": "object", "properties": {k: {} for k in keys}}})
    return {"tools": tools}


@unittest.skipUnless(sys.platform == "darwin", "macOS descriptor limits")
class DescriptorGuardTests(unittest.TestCase):
    def test_limit_covers_go_children_without_raising_lower_limits(self):
        import resource
        for limits, expected in (((8192, resource.RLIM_INFINITY), (4096, 4096)),
                                 ((256, 512), (256, 512)), ((256, 8192), (256, 4096))):
            with (self.subTest(limits=limits), patch.object(mix.signal, "getsignal", return_value=mix.signal.default_int_handler),
                  patch.object(resource, "getrlimit", return_value=limits),
                  patch.object(resource, "setrlimit") as change):
                mix.prepare_darwin_cli()
                change.assert_called_once_with(resource.RLIMIT_NOFILE, expected)

    def test_low_headroom_prevents_launch(self):
        with (patch("scale_agent_worktrees_darwin.descriptor_headroom", return_value=49999),
              self.assertRaisesRegex(mix.Blocked, "49999 free"), mix.descriptor_guard()):
            self.fail("started without enough free descriptors")

    def test_interrupt_stops_the_workload_and_keeps_the_reason(self):
        # Exercise the real signal in a disposable process. The counters
        # are simulated so the test never has to open thousands of files.
        result = subprocess.run([sys.executable, "-B", "-c", """
import signal
import time
from unittest.mock import patch
import scale_steady_mix as mix
signal.signal(signal.SIGINT, signal.SIG_IGN)
mix.prepare_darwin_cli()
for sample in (60000, OSError("no sample")):
    with patch("scale_agent_worktrees_darwin.descriptor_headroom", side_effect=[70000, sample]):
        try:
            with mix.measurement_signals(), mix.descriptor_guard():
                try:
                    time.sleep(20)
                finally:
                    print("closed")
        except mix.Blocked as error:
            print(error)
"""], cwd=Path(mix.__file__).parent, capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.count("closed"), 2)
        self.assertIn("system descriptor pressure", result.stdout)
        self.assertIn("cannot measure", result.stdout)

    def test_user_interrupt_is_not_a_measurement_failure(self):
        with (patch("scale_agent_worktrees_darwin.descriptor_headroom", return_value=50000),
              self.assertRaises(KeyboardInterrupt), mix.descriptor_guard()):
            raise KeyboardInterrupt


class FakeMCP:
    """Answer tools/call by tool name; windowed requests are answered newest first."""

    def __init__(self, answers):
        self.answers, self.timeout, self.number = answers, 5, 0
        self.outstanding, self.calls = [], []
        self.listed = listed_tools()

    def call(self, method, params):
        if method == "tools/list":
            return self.listed
        self.calls.append(params["name"])
        answer = self.answers[params["name"]]
        return answer(params["arguments"]) if callable(answer) else answer

    def send(self, **message):
        self.outstanding.append(message)

    def receive(self, deadline):
        message = self.outstanding.pop()
        return {"id": message["id"], "result": self.call(message["method"], message["params"])}

    def observe(self, message):
        raise AssertionError(message)


def navigation_result(root, locations, fresh=True, engine="shared-index"):
    return {"structuredContent": {"engine": engine, "locations": locations},
            "_meta": {mix.CONTEXT_META: {"fresh": fresh}}}


class Fixture(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="steady-mix-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve() / "w00"
        (self.root / "api").mkdir(parents=True)
        (self.root / "api/n0.go").write_text(SOURCE, encoding="utf-8")
        self.other = self.root.with_name("w01")
        self.expectations = {
            "placeholders": {"<goroot>": str(GOROOT)},
            "navigation": {"0:definition": {"selected": ["api/n0.go"], "spans": DEFINITION},
                           "0:references": {"selected": ["api/n0.go"], "spans": REFERENCES}},
            "text": {"search:0": {"mode": "exact", "answer": "N0 in <root>/api/n0.go"},
                     "file-context:0": {"mode": "exact", "answer": {"intro": "a\nb", "files": {}}}},
        }

    def answers(self, **changes):
        root = self.root
        value = {
            "goplsd_definition": navigation_result(root, [location(root, 2, 5, 7)]),
            "goplsd_references": navigation_result(root, [location(root, 2, 5, 7), location(root, 4, 13, 15)]),
            "goplsd_index_batch": self.batch_result(),
            "go_search": {"content": [{"type": "text", "text": f"N0 in {root}/api/n0.go"}]},
            "go_file_context": {"content": [{"type": "text", "text": "a\nb"}]},
        }
        value.update(changes)
        return value

    def batch_result(self, fresh=True):
        root = self.root
        return {"structuredContent": {"engine": "shared-index", "results": [
                    {"locations": [location(root, 2, 5, 7)]},
                    {"locations": [location(root, 2, 5, 7), location(root, 4, 13, 15)]}]},
                "_meta": {mix.CONTEXT_META: {"fresh": fresh}}}

    def agent(self, arm=mix.ENGINE, **changes):
        peer = FakeMCP(self.answers(**changes))
        others = mix.spellings({"<w01>": self.other})
        return mix.Agent(peer, self.root, workload(), self.expectations, arm, others), peer


class NormalizationTests(unittest.TestCase):
    def test_rename_accounts_for_context_between_edits(self):
        # Two changes with one unchanged line between them. The oracle
        # undercounts the second new-file position by one (go#81453).
        first = "@@ -25,5 +25,5 @@\n before\n-a\n+A\n between\n-b\n+B\n after"
        second = "@@ -39,2 +38,3 @@\n unchanged\n-c\n+C\n+D"
        third = "@@ -52 +52 @@\n-d\n+D"
        base = "\n".join((first, second, third))
        fixed = base.replace("+38,3", "+39,3").replace("+52 @@", "+53 @@")
        key = "rename-proposal:0"

        def result(diff):
            return {"introduction": "Rename", "edits": {"<root>/pkg/a.go": diff}}

        original = {"text": {key: {"mode": "exact", "answer": result(base)}}}
        tag = "github.com/go-extras/golang-tools/gopls"
        current = {tag: "v0.25.0-goplsd.2"}
        old = {tag: "v0.24.0-goplsd.4"}
        expected = mix.rename_expectations(original, mix.ENGINE, current)["text"][key]
        self.assertTrue(mix.matches(expected, result(fixed)))
        for bad in (base, fixed.replace("+39,3", "+40,3"), fixed.replace("-39,2", "-40,2"),
                    fixed.replace("+C", "+E"), fixed.replace(" between", " changed"),
                    fixed.replace(" +53 @@", " +53,2 @@")):
            with self.subTest(diff=bad):
                self.assertFalse(mix.matches(expected, result(bad)))
        self.assertEqual(original["text"][key]["answer"], result(base))
        for arm, modules in ((mix.NATIVE, current), (mix.ENGINE, old)):
            self.assertIs(mix.rename_expectations(original, arm, modules), original)
        for invalid in (base.replace("+38,3", "+35,3"), base.replace("-39,2", "-39,1"),
                        base.replace(" before", "before"), base.replace("@@ -52", "@@ -xyz")):
            with self.subTest(invalid=invalid), self.assertRaises(mix.Blocked):
                mix.corrected_rename_headers(invalid)

    def test_file_context_preserves_each_file_even_if_the_oracle_repeats_one_order(self):
        root = FAKE_ROOT / "work" / "w00"
        pairs = mix.spellings({"<root>": root})
        intro = f'File `{root}/api.go` is in package "example".\n'

        def block(name, body):
            return f'Referenced declarations from {root}/{name} (package "example"):\n```go\n{body}\n```\n\n'

        def reply(*parts):
            return {"content": [{"type": "text", "text": intro + "".join(parts)}]}

        a = block("a.go", "type A int\ntype B int")
        b = block("b.go", "type C int")
        peer = Mock()
        peer.call.return_value = reply(a, b)
        keys = {"file-context:0": ("go_file_context", {"file": str(root / "api.go")})}
        expected = mix.freeze_text(peer, keys, pairs)["file-context:0"]
        self.assertEqual(expected["mode"], "exact")
        peer.call.side_effect = [reply(b, a), reply(a, b)]
        self.assertEqual(mix.freeze_text(peer, keys, pairs)["file-context:0"], expected)
        for parts in ((a,), (a, a), (block("a.go", "type B int\ntype A int"), b),
                      (block("a.go", "type A int"), block("b.go", "type B int\ntype C int")),
                      (a, b.replace("example", "other")), (a, b.rstrip())):
            with self.subTest(parts=parts):
                result = mix.tool_answer("go_file_context", intro + "".join(parts), pairs)
                self.assertFalse(mix.matches(expected, result))

    def test_equal_search_hits_in_dependencies_keep_both_paths_and_their_rank(self):
        def answer(*hits):
            text = "Top symbol matches:\n" + "".join(f"\t{name} ({kind} in `{path}`)\n" for name, kind, path in hits)
            return mix.tool_answer("go_search", text, [])

        for root in ("<modcache>", "<goroot>"):
            with self.subTest(root=root):
                a = ("Server.ID", "Method", root + "/v1/api.go")
                b = ("Server.ID", "Method", root + "/v1alpha/api.go")
                other = ("Server.ID", "Method", "<root>/api.go")
                expected = answer(a, b, other)
                self.assertEqual(answer(b, a, other), expected)
                self.assertNotEqual(answer(a, other, b), expected)
                self.assertNotEqual(answer(a, a, other), expected)
                self.assertNotEqual(answer(a, ("Server.ID", "Field", b[2]), other), expected)
                self.assertNotEqual(answer(a, ("Server.Name", "Method", b[2]), other), expected)

    def test_references_ignore_only_the_enclosing_declaration(self):
        def answer(line, *context):
            text = ("The object has 1 references. Their locations are listed below\nReference 1\n"
                    "Located in the file: /w/a.go\nThe reference is located on line %d, which has content `The reference is x`\n" % line)
            return mix.tool_answer("go_symbol_references", text + "".join(context) + "\n", [("/w", "<root>")])

        oracle = answer(3)
        self.assertIn("<root>/a.go", oracle)
        self.assertEqual(answer(3, "The reference is in method (*T).M of package x\n"), oracle)
        self.assertNotEqual(answer(4, "The reference is in method (*T).M of package x\n"), oracle)
        self.assertNotEqual(answer(3, "Reference 2\n"), oracle)

    def test_the_engine_arm_expects_its_own_tools_since_goplsd_28(self):
        root = "github.com/go-extras/golang-tools"
        engine = set(mix.acceptance_guard.native_catalog(mix.acceptance_guard.ENGINE_CATALOG))
        for revision, own in ((21, set()), (28, engine)):
            fork = {root: f"v0.53.1-goplsd.{revision}", root + "/gopls": f"v0.25.0-goplsd.{revision}"}
            with self.subTest(revision=revision):
                self.assertEqual(set(mix.hybrid_defaults(mix.ENGINE, fork)) - set(mix.default_catalog()), own)
                self.assertEqual(set(mix.hybrid_defaults(mix.NATIVE, fork)), set(mix.default_catalog()))
                engine_tools, native = mix.hybrid_defaults(mix.ENGINE, fork), mix.default_catalog()
                changed = {name for name in native if engine_tools[name]["schemaSHA256"] != native[name]["schemaSHA256"]}
                self.assertEqual(changed, {"go_search", "go_symbol_references"} if revision == 28 else set())
        for revision in (24, 27):
            fork = {root: f"v0.53.1-goplsd.{revision}", root + "/gopls": f"v0.25.0-goplsd.{revision}"}
            with self.subTest(revision=revision), self.assertRaisesRegex(mix.Blocked, "no captured engine catalog"):
                mix.hybrid_defaults(mix.ENGINE, fork)

    def test_every_spelling_of_a_root_is_replaced(self):
        root = FAKE_ROOT / "work" / "w03"
        pairs = mix.spellings({"<root>": root})
        text = f"{root.as_uri()}/a.go and {root}/b.go"
        self.assertEqual(mix.normalize_text(text, pairs), "<root>-uri/a.go and <root>/b.go")

    def test_compare_mode_accepts_only_stable_answers(self):
        self.assertEqual(mix.compare_mode("a\nb", "a\nb"), "exact")
        self.assertEqual(mix.compare_mode("a\nb", "b\na"), "lines")
        self.assertIsNone(mix.compare_mode("a\nb", "a\nc"))
        self.assertTrue(mix.matches({"mode": "lines", "answer": "a\nb"}, "b\na"))
        self.assertFalse(mix.matches({"mode": "exact", "answer": "a\nb"}, "b\na"))

    def test_text_requests_name_the_frozen_inputs(self):
        root = FAKE_ROOT / "work" / "w00"
        events = {"search": {"query": 0}, "diagnostics": {"files": [0, 2]}, "file-context": {"file": 1},
                  "package-api": {"package": 0}, "symbol-references": {"symbol": 0}, "rename-proposal": {"rename": 0}}
        expected = {"search": ("search:0", "go_search", {"query": "N0"}),
                    "diagnostics": ("diagnostics:0,2", "go_diagnostics",
                                    {"files": [str(root / "api/n0.go"), str(root / "api/b.go")]}),
                    "file-context": ("file-context:1", "go_file_context", {"file": str(root / "api/a.go")}),
                    "package-api": ("package-api:0", "go_package_api", {"packagePaths": ["example.test/api"]}),
                    "symbol-references": ("symbol-references:0", "go_symbol_references",
                                          {"file": str(root / "api/n0.go"), "symbol": "N0"}),
                    "rename-proposal": ("rename-proposal:0", "go_rename_symbol",
                                        {"file": str(root / "api/n0.go"), "symbol": "N0", "new_name": "N1"})}
        for kind, fields in events.items():
            with self.subTest(kind=kind):
                self.assertEqual(mix.text_request(workload(), dict(fields, kind=kind), root), expected[kind])


class AgentTests(Fixture):
    def test_navigation_singles_windows_and_batches(self):
        agent, peer = self.agent()
        outcome, detail, samples, routes = agent({"kind": "definition", "probe": 0})
        self.assertEqual((outcome, detail, len(samples), routes), ("correct", None, 1, ["shared-index"]))
        outcome, detail, samples, routes, overlap = agent({"kind": "references-window", "probes": [0] * 10})
        self.assertEqual(overlap, 8)
        self.assertEqual((outcome, detail, len(samples), routes), ("correct", None, 10, ["shared-index"] * 10))
        self.assertEqual(agent({"kind": "batch", "probe": 0})[0], "correct")
        self.assertEqual(peer.calls[-1], "goplsd_index_batch")
        # The baseline answers each pair with its two equivalent singles.
        native, peer = self.agent(mix.NATIVE)
        outcome, _, samples, routes = native({"kind": "batch", "probe": 0})
        self.assertEqual((outcome, len(samples), routes), ("correct", 1, ["shared-index", "shared-index"]))
        self.assertEqual(peer.calls, ["goplsd_definition", "goplsd_references"])

    def test_window_overlap_reaches_the_ledger_and_a_short_reply_set_fails(self):
        agent, _ = self.agent()
        event = {"id": "window", "kind": "definition-window", "probes": [0] * 10, "client": "agent",
                 "worktree": 0, "minute": 0, "at": 0}
        frozen = {"events": [event], "scheduleSHA256": "fixture"}
        ledger = steady_mix.Ledger(frozen)
        report = steady_mix.run(frozen, {("agent", 0): agent}, ledger)
        self.assertEqual(report["status"], "PASS")
        self.assertEqual(ledger.rows["window"]["peakInFlight"], 8)
        with patch.object(steady_mix, "call_window", return_value=([], 8)):
            report = steady_mix.run(frozen, {("agent", 0): agent}, steady_mix.Ledger(frozen))
        self.assertEqual(report["status"], "FAIL")
        self.assertEqual(report["outcomes"], {"incomplete": 1})

    def test_an_atomic_batch_requires_the_shared_index(self):
        batch = self.batch_result()
        batch["structuredContent"]["engine"] = "goplsd-engine"
        agent, _ = self.agent(goplsd_index_batch=batch)
        self.assertEqual(agent({"kind": "batch", "probe": 0})[0], "wrong-route")

    def test_a_stale_batch_fails_even_with_the_right_spans(self):
        agent, _ = self.agent(goplsd_index_batch=self.batch_result(fresh=False))
        outcome, detail, samples, routes = agent({"kind": "batch", "probe": 0})
        self.assertEqual((outcome, detail, len(samples), routes),
                         ("stale", "the batch lacks a fresh generation", 1, ["shared-index"]))

    def test_oracle_and_hybrid_catalogs_keep_distinct_admission_rules(self):
        peer = FakeMCP({})
        peer.listed["tools"].append({"name": "go_vulncheck"})
        peer.listed["tools"].reverse()
        self.assertEqual(mix.oracle_catalog(peer), mix.default_catalog())
        tool = next(item for item in peer.listed["tools"] if item["name"] == "go_search")
        absent = mix.catalog_signature([tool])
        self.assertIsNone(absent["go_search"]["readOnlyHint"])
        for hint in (True, False):
            tool["annotations"] = {"readOnlyHint": hint}
            observed = mix.catalog_signature([tool])
            self.assertIs(observed["go_search"]["readOnlyHint"], hint)
            self.assertNotEqual(observed, absent)
            with self.assertRaisesRegex(mix.Blocked, "oracle catalog"):
                mix.oracle_catalog(peer)
        self.assertEqual(peer.calls, [])

    def test_the_native_frontend_may_add_only_engine_tools_to_the_oracle(self):
        guard = mix.acceptance_guard
        oracle, engine = (list(guard.native_catalog(path).values()) for path in (guard.NATIVE_CATALOG, guard.ENGINE_CATALOG))
        overrides = guard.native_catalog(guard.ENGINE_OVERRIDES)
        embedded = [overrides.get(tool["name"], tool) for tool in oracle]
        verify = mix.acceptance_navigation.verify_mcp_catalog
        for tools in (oracle, embedded + engine):
            self.assertEqual(verify({"tools": tools}, {}, "native", oracle), tools)
        for tools in (engine, embedded[1:] + engine, embedded, oracle + engine, oracle + [{"name": "go_other"}],
                      embedded + [dict(engine[0], inputSchema={})]):
            with self.assertRaisesRegex(ValueError, "catalog"):
                verify({"tools": tools}, {}, "native", oracle)
        for enabled, right, wrong in ((True, embedded + engine, embedded), (False, oracle, oracle + engine),
                                      (False, embedded, embedded + engine)):
            profile = {"mcpTools": {tool["name"]: enabled for tool in engine}}
            self.assertEqual(verify({"tools": right}, profile, "native", oracle), right)
            with self.assertRaisesRegex(ValueError, "catalog"):
                verify({"tools": wrong}, profile, "native", oracle)

    def test_malformed_navigation_schema_yields_a_catalog_failure(self):
        for schema in (None, {}, {"properties": None}, {"properties": []}):
            listed = listed_tools()
            listed["tools"][-1]["inputSchema"] = schema
            with self.subTest(schema=schema), self.assertRaisesRegex(ValueError, "catalog"):
                mix.acceptance_navigation.verify_mcp_catalog(listed, {}, "hybrid")

    def test_catalog_drift_is_detected_before_the_mix(self):
        for fault in ("duplicate", "changed schema", "foreign", "pagination", "bad annotation"):
            agent, peer = self.agent()
            tools = peer.listed["tools"]
            if fault == "duplicate":
                tools.append(tools[0])
            elif fault == "changed schema":
                tools[0]["inputSchema"] = {"type": "object"}
            elif fault == "foreign":
                tools.append({"name": "go_vulncheck"})
            elif fault == "pagination":
                peer.listed["nextCursor"] = "page-two"
            else:
                tools[0]["annotations"] = {"readOnlyHint": "false"}
            with self.subTest(fault=fault), ExitStack() as stack, self.assertRaisesRegex(ValueError, "catalog"):
                agent.attach(stack, nullcontext(peer))

    def test_attach_times_launch_through_the_second_reply_and_reports_both_routes(self):
        agent, peer = self.agent()
        clock = [0]

        @contextmanager
        def connection():
            clock[0] += 11
            yield peer

        def catalog(client):
            self.assertIs(client, peer)
            clock[0] += 13
            return peer.listed

        def reply(arguments):
            clock[0] += 17 if "includeDeclaration" in arguments else 7
            return self.answers()[peer.calls[-1]]

        peer.answers = {name: reply for name in mix.NAVIGATION_TOOLS.values()}
        with ExitStack() as stack, patch.object(mix, "list_tools", side_effect=catalog), \
                patch.object(mix.time, "monotonic_ns", side_effect=lambda: clock[0] * 1_000_000):
            result = agent.attach(stack, connection())
        self.assertEqual(result, dict(initializeMs=11, catalogMs=13, definitionMs=7, referencesMs=17,
                                      firstCorrectMs=48, routes=["shared-index", "shared-index"]))
        self.assertEqual(peer.calls, ["goplsd_definition", "goplsd_references"])

    def test_the_timed_mix_reads_no_worktree_file(self):
        agent, peer = self.agent()
        refuse = AssertionError("a worktree file was read during the mix")
        with patch.object(Path, "read_bytes", side_effect=refuse), patch.object(Path, "read_text", side_effect=refuse), \
                patch.object(Path, "open", side_effect=refuse):
            with ExitStack() as stack, patch.object(mix.acceptance_navigation, "verify_mcp_catalog",
                                                     return_value=peer.listed["tools"]):
                self.assertGreaterEqual(agent.attach(stack, nullcontext(peer))["firstCorrectMs"], 0)
            for event in ({"kind": "definition", "probe": 0}, {"kind": "references-window", "probes": [0] * 10},
                          {"kind": "batch", "probe": 0}, {"kind": "search", "query": 0}):
                self.assertEqual(agent(event)[0], "correct", event)
        root = self.root
        wrong, peer = self.agent(goplsd_references=navigation_result(root, [location(root, 2, 5, 7)]))
        with ExitStack() as stack, self.assertRaisesRegex(RuntimeError, "did not attach with a correct references"):
            wrong.attach(stack, nullcontext(peer))

    def test_navigation_failures_are_classified(self):
        root = self.root
        cases = {
            "wrong-route": navigation_result(root, [location(root, 2, 5, 7)], engine="native-gopls"),
            "stale": navigation_result(root, [location(root, 2, 5, 7)], fresh=False),
            "incorrect": navigation_result(root, [location(root, 4, 13, 15)]),
            "incomplete": navigation_result(root, []),
            "cross-worktree": navigation_result(root, [location(self.other, 2, 5, 7)]),
            "refused": {"isError": True, "_meta": {mix.ERROR_META: {"code": "unsupported_index_profile"}}},
        }
        for outcome, result in cases.items():
            with self.subTest(outcome=outcome):
                agent, _ = self.agent(goplsd_definition=result)
                self.assertEqual(agent({"kind": "definition", "probe": 0})[0], outcome)

    def test_rename_proposals_preserve_each_files_edits(self):
        event = {"kind": "rename-proposal", "rename": 0}
        key, tool, args = mix.text_request(workload(), event, self.root)
        pairs = mix.spellings({"<root>": self.root})
        edits = ("@@ -1 +1 @@\n-func N0() {}\n+func N1() {}",
                 "@@ -8 +8 @@\n-var _ = N0\n+var _ = N1")

        def section(name, change):
            path = (self.root / "api" / name).as_posix()
            return f"--- {path}\n+++ {path}\n{change}"

        def proposal(*sections):
            text = "The following changes are necessary to rename the symbol:\n" + "\n\n".join(sections) + "\n\n\n"
            return {"content": [{"type": "text", "text": text}]}

        first, second = section("n0.go", edits[0]), section("a.go", edits[1])
        original = proposal(first, second)
        reordered = proposal(second, first)
        swapped = proposal(section("n0.go", edits[1]), section("a.go", edits[0]))
        duplicate = proposal(first, first)
        for repeat in (original, reordered):
            oracle = Mock()
            oracle.call.side_effect = [original, repeat]
            frozen = mix.freeze_text(oracle, {key: (tool, args)}, pairs)
            self.expectations["text"].update(frozen)
            for answer, outcome in ((original, "correct"), (reordered, "correct"), (swapped, "incorrect"),
                                    (duplicate, "incorrect"), (proposal(first), "incorrect"),
                                    (proposal(second, first, second), "incorrect")):
                with self.subTest(repeat=repeat == original, outcome=outcome):
                    agent, _ = self.agent(go_rename_symbol=answer)
                    self.assertEqual(agent(event)[0], outcome)

        for bad in ((original, swapped), (duplicate, duplicate), (proposal(), proposal())):
            oracle = Mock()
            oracle.call.side_effect = bad
            with self.assertRaises(mix.Blocked):
                mix.freeze_text(oracle, {key: (tool, args)}, pairs)

    def test_rename_only_normalizes_the_file_headers(self):
        path = self.root.as_posix()
        pairs = mix.spellings({"<root>": self.root})
        hunk = f'@@ -1 +1 @@\n-var N0 = "{path}"\n+var N1 = "{path}"'
        diff = f"Rename:\n--- {path}/a.go\n+++ {path}/a.go\n{hunk}\n\n\n"
        answer = mix.tool_answer("go_rename_symbol", diff, pairs)
        self.assertEqual(answer["edits"], {"<root>/a.go": hunk})

    def test_the_engine_counts_diagnostics_from_one_since_goplsd_23(self):
        event = {"kind": "diagnostics", "files": [0, 2]}
        key, _, _ = mix.text_request(workload(), event, self.root)

        def answer(*positions):
            text = "File `<root>/api/n0.go` has the following diagnostics:\n"
            return text + "".join(f"{position}: [Error] undefined: x\n" for position in positions) + "\n"

        original, corrected = answer("6:12-6:13", "6:12-6:13", "9:0-9:4"), answer("7:13-7:14", "10:1-10:5")
        self.expectations["text"][key] = {"mode": "exact", "answer": original}
        frozen, module = self.expectations, "github.com/go-extras/golang-tools/gopls"
        texts = (original, corrected, answer("7:13-7:14"), answer("7:12-7:13", "10:0-10:4"),
                 answer("7:13-7:14", "7:13-7:14", "10:1-10:5"))
        for arm, version, right in ((mix.ENGINE, "v0.25.0-goplsd.24", corrected), (mix.ENGINE, "v0.25.0-goplsd.23", corrected),
                                    (mix.ENGINE, "v0.25.0-goplsd.22", original), (mix.ENGINE, "v0.24.0-goplsd.23", original),
                                    (mix.NATIVE, "v0.25.0-goplsd.23", original)):
            self.expectations = mix.diagnostic_expectations(frozen, arm, {module: version})
            for text in texts:
                with self.subTest(arm=arm, version=version, text=text):
                    agent, _ = self.agent(arm, go_diagnostics={"content": [{"type": "text", "text": text}]})
                    self.assertEqual(agent(event)[0], "correct" if text == right else "incorrect")
        self.assertEqual(frozen["text"][key]["answer"], original)

    def test_the_engine_shows_no_empty_fix_since_goplsd_25(self):
        text = "File `a.go` has the following diagnostics:\n{}: [Error] could not import x\n{}{}: [Hint] y\nFix:\n--- a\n+++ b\n\n\n"
        frozen = {"text": {"diagnostics:x": {"mode": "exact", "answer": text.format("2:7-2:9", "Fix:\n\n", "4:0-4:1")}}}
        for revision, empty in ((24, "Fix:\n\n"), (25, "")):
            derived = mix.diagnostic_expectations(frozen, mix.ENGINE, {"github.com/go-extras/golang-tools/gopls": f"v0.25.0-goplsd.{revision}"})
            self.assertEqual(derived["text"]["diagnostics:x"]["answer"], text.format("3:8-3:10", empty, "5:1-5:2"))

    def test_search_keeps_the_ranking_except_for_equal_local_symbols(self):
        event = {"kind": "search", "query": 0}
        key, tool, args = mix.text_request(workload(), event, self.root)
        pairs = mix.spellings({"<root>": self.root})

        def result(*hits):
            text = "Top symbol matches:\n" + "".join(f"\t{hit}\n" for hit in hits)
            return {"content": [{"type": "text", "text": text}]}

        a = f"N0 (Function in `{self.root}/api/n0.go`)"
        b = f"N0 (Function in `{self.root}/other/n0.go`)"
        c = f"N01 (Function in `{self.root}/api/n01.go`)"
        original = result(a, b, c)
        for repeat in (original, result(b, a, c)):
            oracle = Mock()
            oracle.call.side_effect = [original, repeat]
            self.expectations["text"].update(mix.freeze_text(oracle, {key: (tool, args)}, pairs))
            for answer, outcome in ((result(b, a, c), "correct"), (result(c, b, a), "incorrect"),
                                    (result(a, c, b), "incorrect"), (result(a, c), "incorrect"),
                                    (result(a, a, c), "incorrect"), (result(a, b, b, c), "incorrect"),
                                    (result(a, b.replace("Function", "Type"), c), "incorrect")):
                with self.subTest(outcome=outcome, answer=answer):
                    agent, _ = self.agent(go_search=answer)
                    self.assertEqual(agent(event)[0], outcome)
        oracle = Mock()
        oracle.call.side_effect = [original, result(c, a, b)]
        with self.assertRaises(mix.Blocked):
            mix.freeze_text(oracle, {key: (tool, args)}, pairs)

    def test_text_tools_compare_normalized_answers(self):
        agent, _ = self.agent()
        self.assertEqual(agent({"kind": "search", "query": 0})[0], "correct")
        self.assertEqual(agent({"kind": "file-context", "file": 0})[0], "correct")
        for result, outcome in (({"content": [{"type": "text", "text": "N0 elsewhere"}]}, "incorrect"),
                                ({"content": [{"type": "text", "text": f"N0 in {self.other}/api/n0.go"}]}, "cross-worktree"),
                                ({"isError": True, "content": []}, "refused")):
            with self.subTest(outcome=outcome):
                agent, _ = self.agent(go_search=result)
                self.assertEqual(agent({"kind": "search", "query": 0})[0], outcome)


class FakeLSP:
    def __init__(self, replies):
        self.replies, self.sent, self.requests = replies, [], []

    def send(self, **message):
        self.sent.append(message)

    def call(self, method, params):
        self.requests.append((method, params))
        reply = self.replies[method]
        return reply(params) if callable(reply) else reply


class EditorProgressTests(unittest.TestCase):
    def test_idle_editor_answers_progress_before_next_request(self):
        # A Python child plays a server that cannot finish didOpen until
        # the editor acknowledges workDoneProgress/create. The main thread
        # deliberately sends no further request while waiting for the marker.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            args = SimpleNamespace(backend=sys.executable, broker=sys.executable, timeout=5)
            for mode, command in (("independent", "serve"), ("broker", "lsp")):
                with self.subTest(mode=mode):
                    (root / command).write_text(
                        f"import sys; sys.path.insert(0, {str(Path(mix.scale.__file__).parent)!r})\n" + """
from pathlib import Path
import scale
import time
peer = scale.Peer(0, 1, 5)
assert peer.receive(time.monotonic() + 5)["method"] == "textDocument/didOpen"
assert peer.call("window/workDoneProgress/create", {"token": "open"}) is None
Path(sys.argv[0] + ".done").touch()
shutdown = peer.receive(time.monotonic() + 5)
assert shutdown["method"] == "shutdown"
peer.send(id=shutdown["id"], result=None)
assert peer.receive(time.monotonic() + 5)["method"] == "exit"
""")
                    with mix.editor_lsp(args, os.environ, root, mode, root, None) as peer:
                        peer.send(method="textDocument/didOpen", params={})
                        marker = root / (command + ".done")
                        deadline = time.monotonic() + 2
                        while not marker.exists() and time.monotonic() < deadline:
                            time.sleep(.01)
                        self.assertTrue(marker.exists(), "editor stalled until its next request")
                    self.assertFalse(peer.reader_thread.is_alive())


class EditorTests(Fixture):
    def test_editor_timeline_drives_one_buffer_and_saves_or_discards(self):
        (self.root / "editor").mkdir()
        path = self.root / "editor/e.go"
        path.write_bytes(b"package editor\r\n")
        replies = {"textDocument/completion": {"items": [{"label": "len", "kind": 3}]},
                   "textDocument/diagnostic": {"kind": "full", "items": []},
                   "textDocument/hover": {"contents": {"kind": "markdown", "value": "func len(v Type) int"}},
                   "textDocument/definition": [{"uri": (GOROOT / "src/builtin/builtin.go").as_uri(),
                                                "range": {"start": {"line": 9, "character": 5}}}]}
        peer = FakeLSP(replies)
        session = mix.EditorSession(peer, self.root, mix.spellings({"<root>": self.root, "<goroot>": GOROOT}))
        answers = {}
        for minute in (0, 1):
            for event in steady_mix.editor_minute(0, minute, "editor/e.go"):
                result = session.step(event, repeat=2)
                if result is not None:
                    self.assertEqual(result[0], result[1])
                    answers.setdefault(event["kind"], result[0])
        typed = steady_mix.EDIT_TEMPLATE.format(name="goplsdSteadyMixW00M00")
        # Minute 0 saves with the original line ending kept; minute 1 discards.
        self.assertEqual(path.read_bytes().decode(), "package editor\r\n" + typed)
        changes = [message for message in peer.sent if message["method"] == "textDocument/didChange"]
        self.assertEqual(changes[19]["params"]["contentChanges"][0]["text"], "package editor\r\n" + typed)
        self.assertEqual(changes[-1]["params"]["contentChanges"][0]["text"], "package editor\r\n" + typed)
        self.assertEqual([message["method"] for message in peer.sent].count("textDocument/didSave"), 1)
        self.assertEqual(answers["completion"], '[["len",3]]')
        self.assertEqual(answers["editor-definition"], '[["<goroot>-uri/src/builtin/builtin.go",9]]')
        hover = next(params for method, params in peer.requests if method == "textDocument/hover")
        line = ("package editor\r\n" + typed).split("\n")
        self.assertTrue(line[hover["position"]["line"]][hover["position"]["character"]:].startswith("len("))
        with self.assertRaisesRegex(ValueError, "does not match the open buffer"):
            session.step({"kind": "change", "file": "editor/e.go", "text": "x", "offset": 0})

    def test_unstable_oracle_editor_answers_block_the_freeze(self):
        (self.root / "editor").mkdir()
        (self.root / "editor/e.go").write_text("package editor\n", encoding="utf-8")
        counter = iter(range(1000))
        replies = {"textDocument/completion": lambda params: {"items": [{"label": f"item{next(counter)}"}]},
                   "textDocument/diagnostic": {"items": []}, "textDocument/hover": None, "textDocument/definition": []}
        session = mix.EditorSession(FakeLSP(replies), self.root, [])
        events = [dict(event, id=f"e{index}") for index, event in enumerate(steady_mix.editor_minute(0, 0, "editor/e.go"))]
        with self.assertRaisesRegex(mix.Blocked, "differently on repeat"):
            mix.freeze_editor(session, events)


class TopologyTests(unittest.TestCase):
    def test_darwin_observes_process_incarnations_across_lookup(self):
        reader = Mock()

        def tree(start):
            return {"cpuOwnByIncarnation": {(1, 100): None, (2, start): None}}

        reader.sample.side_effect = [tree(200), tree(201), tree(201), tree(201)]
        reader.executable.side_effect = [b"/bin/old", b"/path/gopls"]
        self.assertEqual(mix.darwin_descendants(reader, 1), ["gopls"])
        reader.sample.side_effect = None
        reader.sample.return_value = tree(201)
        reader.executable.side_effect = None
        reader.executable.return_value = None
        self.assertIsNone(mix.darwin_descendants(reader, 1))
        reader.sample.return_value = None
        self.assertIsNone(mix.darwin_descendants(reader, 1))

    @unittest.skipUnless(sys.platform == "darwin", "requires libproc")
    def test_darwin_includes_an_owned_child(self):
        reader = mix.DarwinProcessTree()
        # The child confirms its identity after exec, then waits for EOF.
        with subprocess.Popen([sys.executable, "-c", "import sys; print(1, flush=True); sys.stdin.read()"],
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE) as child:
            try:
                self.assertEqual(child.stdout.readline(), b"1\n")
                name = os.path.basename(os.fsdecode(reader.executable(child.pid)))
                self.assertIn(name, mix.darwin_descendants(reader, os.getpid()))
                tree = mix.ProductTree(os.getpid(), resources=True, darwin=reader)
                tree.sample_resources()
                self.assertGreater(tree.cpu_seconds(), 0)
                peak, resources = mix.restart_sampling(tree)
                self.assertGreater(peak, 0)
                self.assertEqual(resources["peakSampledPhysicalFootprintBytes"], peak)
                self.assertNotIn("peakSampledPSSBytes", resources)
                self.assertGreater(resources["peakSampledProductFDs"], 1)
                self.assertEqual(resources["validDiskSamples"], 1)
            finally:
                child.stdin.close()

    @unittest.skipUnless(sys.platform in ("darwin", "linux"), "requires libproc or procfs")
    def test_a_real_child_present_only_mid_mix_is_counted(self):
        reader = mix.DarwinProcessTree() if sys.platform == "darwin" else None
        # On macOS the launcher can exec a different framework binary.
        executable = reader.executable(os.getpid()) if reader else os.readlink("/proc/self/exe")
        name = os.path.basename(os.fsdecode(executable))
        tree = mix.ProductTree(resources=True, darwin=reader, backend_names={name})
        tree.add(os.getpid(), "broker")
        tree.sample_resources()
        with subprocess.Popen([sys.executable, "-c", "import sys; print(1, flush=True); sys.stdin.read()"],
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE) as child:
            try:
                self.assertEqual(child.stdout.readline(), b"1\n")
                tree.sample_resources()
            finally:
                child.stdin.close()
        tree.sample_resources()
        self.assertEqual(tree.resources["validBackendSamples"], 3)
        self.assertEqual(tree.resources["minSampledBackends"], 0)
        self.assertEqual(tree.resources["maxSampledBackends"], 1)

    def test_native_attach_observes_lazy_and_active_backends_before_any_editor(self):
        for route, names in (("shared-index", []), ("native-gopls", ["gopls"])):
            status = {"manager": {"contexts": [{"clients": int(not names), "indexed": not names}]},
                      "backendProcesses": [{"sessions": 1}] * len(names)}
            with self.subTest(route=route), patch.object(mix.request_path, "control", return_value=status) as control, \
                    patch.object(mix, "descendants", return_value=names):
                report = {"arm": mix.NATIVE, "attachments": [{"routes": [route, route]}],
                          "hybridCatalog": {} if names else {mix.BATCH_TOOL: {}}}
                observed = mix.topology(None, None, None, mix.NATIVE, 1, attach_report=report)
                self.assertEqual(observed["indexedClients"], int(not names))
                control.assert_called_once()
                self.assertEqual(observed["nativeBackends"], len(names))
                self.assertEqual(observed["nativeSessions"], len(names))
                self.assertEqual(observed["backendProcesses"], len(names))
                if not names:
                    with self.assertRaises(mix.Blocked):
                        mix.topology(None, None, None, mix.NATIVE, 1)

    def test_engine_work_at_attachment_uses_the_same_status_as_the_client_counts(self):
        report = dict(arm=mix.ENGINE, hybridCatalog={}, attachments=[dict(routes=["goplsd-engine"])])
        work = dict.fromkeys((*mix.steady_admission.COUNTERS, *mix.steady_admission.GAUGES), 0)
        work["Loads"] = 2
        status = dict(engine="embedded", sessions=dict(opened=1, editors=0), work=work)
        with (patch.object(mix.request_path, "control", return_value={"backendProcesses": status, "backend": ENGINE_ID}) as control,
              patch.object(mix, "descendants", return_value=[])):
            observed = mix.topology(None, None, None, mix.ENGINE, 1, attach_report=report)
            control.assert_called_once_with(None, None, None, "status")
            self.assertEqual(observed["work"], work)
            for bad in (None, {}, dict(work, Loads=False), dict(work, Retained=-1)):
                status["work"] = bad
                with self.subTest(bad=bad), self.assertRaisesRegex(mix.Blocked, "engine work"):
                    mix.topology(None, None, None, mix.ENGINE, 1, attach_report=report)

    def test_each_arm_must_show_its_backend_topology(self):
        args = object()
        engine = {"backend": ENGINE_ID, "backendProcesses": {"engine": "embedded", "sessions": {"opened": 1, "editors": 1}}}
        with patch.object(mix.request_path, "control", return_value=engine), \
                patch.object(mix, "descendants", return_value=["go", "compile"]):
            observed = mix.topology(args, None, None, mix.ENGINE, 1)
            self.assertEqual(observed["backendProcesses"], 0)
            self.assertEqual(observed["brokerSHA256"], "f" * 64)
            with patch.dict(engine, backend="embedded"), self.assertRaisesRegex(mix.Blocked, "executable digest"):
                mix.topology(args, None, None, mix.ENGINE, 1)
        with patch.object(mix.request_path, "control", return_value=engine), \
                patch.object(mix, "descendants", return_value=["gopls"]), self.assertRaises(mix.Blocked):
            mix.topology(args, None, None, mix.ENGINE, 1)
        for backends, names, ok in ((1, ["gopls"], True), (1, ["gopls", "gopls"], False),
                                    (2, ["gopls", "gopls"], False), (1, ["go"], False), (1, None, False)):
            with self.subTest(backends=backends, names=names), \
                    patch.object(mix.request_path, "control", return_value={"backendProcesses": [{"sessions": 2}] * backends}), \
                    patch.object(mix, "descendants", return_value=names):
                if ok:
                    mix.topology(args, None, None, mix.NATIVE, 1)
                else:
                    with self.assertRaises(mix.Blocked):
                        mix.topology(args, None, None, mix.NATIVE, 1)


@unittest.skipUnless(os.environ.get("GOPLSD_TEST_ENGINE_ARCHIVE"), "requires a standalone engine archive")
class PackagedMixTests(unittest.TestCase):
    @contextmanager
    def fixture(self, count=1, *, edits=False, boundary=False):
        archive = Path(os.environ["GOPLSD_TEST_ENGINE_ARCHIVE"]).resolve(strict=True)
        backend = Path(os.environ["GOPLSD_TEST_PRIVATE_GOPLS"]).resolve(strict=True)
        go = mix.scale.resolve_go(mix.scale.absolute_program(os.environ.get("GO", "go")))
        workload = mix.oracle.BASE_MANIFEST.parents[1] / "qualification/steady-mix/small.json"
        with tempfile.TemporaryDirectory(prefix="mix-test-") as directory:
            root = Path(directory).resolve()
            package, prepared, frozen = root / "package", root / "prepared", root / "frozen"
            release.extract_archive(archive, mix.scale.digest(archive), package, engine=True)
            oracle = ["--backend", str(backend), "--backend-manifest", str(backend) + ".manifest.json"]
            common = ["--go", str(go), "--prepared", str(prepared)]
            with patch.object(mix.oracle, "MANIFEST", root / "manifest.json"):
                self.assertEqual(mix.main(["manifest", "small", "--output", str(mix.oracle.MANIFEST)]), 0)
                mix.oracle.main(["prepare", "small", *common])
                common.extend(["--workload", str(workload)])
                code = mix.main(["freeze", *common, *oracle, "--seed", "341", "--worktrees", str(count),
                                 "--minutes", "1", "--output", str(frozen), *(["--edits"] if edits else []),
                                 *(["--boundary"] if boundary else [])])
                if code:
                    self.fail(mix.load(frozen / "report.json").get("reason"))
                yield root, package, prepared, frozen, common, oracle

    def test_mcp_attachment_without_editors(self):
        with self.fixture() as (root, package, _, frozen, common, oracle):
            expected = mix.load(frozen / "expectations.json")
            # Even with short TMPDIRs, exercise Darwin's backend socket limit.
            scratch = root / ("long-temp-" * 8)
            scratch.mkdir()
            for count, state, build in ((1, "identical", "cold"), (5, "diverged", "warm"), (10, "diverged", "cold")):
                for arm in mix.ARMS:
                    with self.subTest(arm=arm, count=count):
                        output = root / f"{count}-{arm}"
                        command = ["attach", *common, "--arm", arm, "--freeze", str(frozen),
                                   "--broker", str(package / "bin/goplsd"), "--output", str(output),
                                   "--worktrees", str(count), "--worktree-state", state, "--build-cache", build]
                        if arm == mix.NATIVE:
                            command.extend(oracle)
                        with (patch.object(tempfile, "tempdir", str(scratch)),
                              patch.object(mix.scale, "lsp", side_effect=AssertionError("unexpected editor"))):
                            code = mix.main(command)
                        row = mix.load(output / "report.json")
                        self.assertEqual(code, 0, row.get("reason") or row.get("topologyProblems"))
                        self.assertEqual(len(row["attachments"]), count)
                        self.assertEqual(row["topologyAfterAttach"]["indexedClients"], count)
                        self.assertTrue(all(item["routes"] == ["shared-index"] * 2 for item in row["attachments"]))
                        self.assertEqual(row["cacheState"], mix.expected_caches(expected["cacheState"], build == "cold"))
                        self.assertNotIn("mix", row)
                        if arm == mix.NATIVE:
                            self.assertEqual(row["nativeBackendAfter"], mix.backend_identity(expected["tools"]))
                        else:
                            self.assertNotIn("nativeBackendAfter", row)
                            self.assertEqual(row["topologyAfterAttach"]["work"]["SyntaxChecks"], 0)
                        changes = expected["divergedChanges"][:count] if state == "diverged" else [{}]
                        self.assertEqual(row["changes"], changes)
                        self.assertGreater(row["sampledPeakMemoryBytes"], 0)

    def test_native_attach_rechecks_the_backend_manifest(self):
        with self.fixture() as (root, package, _, frozen, common, oracle):
            # Change only a test-owned copy, after the last broker request.
            manifest = root / "oracle.manifest.json"
            original = Path(oracle[-1]).read_bytes()
            manifest.write_bytes(original)
            serve = mix.request_path.serve

            @contextmanager
            def change_after_shutdown(*args, **kwargs):
                with serve(*args, **kwargs) as service:
                    yield service
                manifest.write_bytes(original + b" ")

            output = root / "changed-manifest"
            with patch.object(mix.request_path, "serve", change_after_shutdown):
                code = mix.main(["attach", *common, "--arm", mix.NATIVE, "--freeze", str(frozen),
                                 "--broker", str(package / "bin/goplsd"), "--output", str(output),
                                 "--worktrees", "1", "--worktree-state", "identical", "--build-cache", "warm",
                                 *oracle[:-1], str(manifest)])
            row = mix.load(output / "report.json")
            self.assertEqual(manifest.read_bytes(), original + b" ")
            self.assertEqual(code, 1)
            self.assertEqual(row["status"], "BLOCKED")
            self.assertIn("private backend", row["reason"])

    def test_editor_recovery_after_service_restart_and_engine_kill(self):
        import scale_steady_mix_report as comparison

        with self.fixture(2) as (root, package, _, frozen, common, oracle):
            expected = mix.load(frozen / "expectations.json")
            for fault in ("restart", "engine-kill"):
                for arm in mix.ARMS:
                    with self.subTest(fault=fault, arm=arm):
                        output = root / f"{fault}-{arm}"
                        command = ["recover", *common, "--arm", arm, "--freeze", str(frozen),
                                   "--broker", str(package / "bin/goplsd"), "--output", str(output), "--fault", fault]
                        if arm == mix.NATIVE:
                            command.extend(oracle)
                        with patch.object(mix.request_path, "control", wraps=mix.request_path.control) as control:
                            code = mix.main(command)
                        row = mix.load(output / "report.json")
                        self.assertEqual(code, 0, row.get("reason") or row.get("topologyProblems"))
                        self.assertEqual(sum(call.args[3:5] == ("project", "add") for call in control.call_args_list), 1)
                        self.assertEqual(row["brokerRestarted"], fault == "restart" or arm == mix.ENGINE)
                        self.assertEqual(row["topologyAfterRecovery"]["backendProcesses"], int(arm == mix.NATIVE))
                        comparison.check_recovery(row, expected, fault, 2)

    def test_saved_edits_and_sibling_isolation(self):
        import scale_steady_mix_report as comparison

        with self.fixture(2, edits=True) as (root, package, prepared, frozen, common, oracle):
            expected = mix.load(frozen / "expectations.json")
            target = prepared / "repository/api/lookup.go"
            original = target.read_bytes()
            for arm in mix.ARMS:
                with self.subTest(arm=arm):
                    output = root / f"edits-{arm}"
                    command = ["edits", *common, "--arm", arm, "--freeze", str(frozen),
                               "--broker", str(package / "bin/goplsd"), "--output", str(output)]
                    if arm == mix.NATIVE:
                        command.extend(oracle)
                    code = mix.main(command)
                    row = mix.load(output / "report.json")
                    self.assertEqual(code, 0, row.get("reason") or row.get("topologyProblems"))
                    comparison.check_edit_run(row, expected, 2)
                    if arm == mix.ENGINE:
                        attached = row["topologyAfterAttach"]["work"]
                        self.assertEqual(attached["Loads"], 0)
                        setup = comparison.work_delta(row["topologyAfterAttach"], row["topologyBefore"])
                        self.assertGreater(setup["Loads"], 0)
                        delta = comparison.work_delta(row["topologyBefore"], row["topologyAfter"])
                        self.assertGreater(delta["SyntaxChecks"], 0)
                        self.assertNotIn("RetainedBytes", delta)
                    self.assertEqual(target.read_bytes(), original)
                    self.assertEqual([len(s["receivedMs"]) for s in row["edits"]], [4, 3, 3, 2, 3])
                    self.assertEqual(row["edits"][-1]["answers"], row["edits"][2]["answers"])

    def test_admission_and_ten_only_control(self):
        import scale_steady_mix_report as comparison

        with self.fixture(10, boundary=True) as (root, package, _, frozen, common, oracle):
            schedule = mix.load(frozen / "schedule.json")
            for arm, case in ((mix.ENGINE, "api"), (mix.NATIVE, "ten-only")):
                with self.subTest(arm=arm, case=case):
                    output = root / case
                    command = ["boundary", *common, "--arm", arm, "--freeze", str(frozen),
                               "--broker", str(package / "bin/goplsd"), "--output", str(output), "--scenario", case]
                    if arm == mix.NATIVE:
                        command.extend(oracle)
                    code = mix.main(command)
                    row = mix.load(output / "report.json")
                    self.assertEqual(code, 0, row.get("reason") or row.get("topologyProblems"))
                    comparison.check_ledger(row, schedule)
                    comparison.check_resources(row)
                    self.assertEqual(len(row["ledger"]), 830)
                    self.assertEqual(row["topologyBefore"]["editorSessions"], 10)
                    self.assertEqual(row["topologyAfter"]["editorSessions"], 10 if case == "ten-only" else 11)
                    self.assertEqual(row["admissionWindow"]["result"] is None, case == "ten-only")

    def test_interrupted_mix_and_client_shutdown_preserve_measured_answers(self):
        # Limit the injected failures to one real call on the prepared fixture.
        run, editor = steady_mix.run, mix.editor_lsp

        @contextmanager
        def broken_close(*args, **kwargs):
            with editor(*args, **kwargs) as session:
                yield session
            raise BrokenPipeError("editor shutdown")

        with self.fixture() as (root, package, _, frozen, common, _):
            schedule = mix.load(frozen / "schedule.json")
            event = next(e for e in schedule["events"] if e["kind"] == "definition")
            broker = package / "bin/goplsd"

            def one_answer(plan, executors, ledger, **options):
                result = run(dict(plan, events=[dict(event, at=0)]), executors, ledger, **options)
                if phase == "workload":
                    raise mix.Blocked("interrupted workload")
                return result

            for phase, status, connection in (("workload", "BLOCKED", editor), ("shutdown", "FAIL", broken_close)):
                with (self.subTest(phase=phase), patch.object(steady_mix, "run", one_answer),
                      patch.object(mix, "editor_lsp", connection)):
                    output = root / phase
                    code = mix.main(["run", *common, "--arm", mix.ENGINE, "--freeze", str(frozen),
                                     "--broker", str(broker), "--output", str(output)])
                    row = mix.load(output / "report.json")
                    self.assertEqual(code, 1)
                    self.assertEqual(row["status"], status, row)
                    self.assertIn(phase, row["reason"])
                    self.assertEqual(row["brokerSHA256"], mix.scale.digest(broker))
                    self.assertEqual(row["scheduleSHA256"], schedule["scheduleSHA256"])
                    answer, = row["ledger"]
                    self.assertEqual((answer["id"], answer["outcome"]), (event["id"], "correct"))
                    if phase == "workload":
                        self.assertNotIn("mix", row)
                        self.assertNotIn("mixCPUSeconds", row)
                    else:
                        self.assertEqual(row["mix"]["status"], "FAIL")

    def test_one_minute_per_arm(self):
        with self.fixture() as (root, package, prepared, frozen, common, oracle):
            events = mix.load(frozen / "schedule.json")["events"]
            expected = mix.load(frozen / "expectations.json")
            caches = expected["cacheState"]
            tools = expected["tools"]["goToolSHA256"]
            self.assertEqual(set(tools), {"compile", "asm", "link"})
            with patch.object(mix, "go_tool_digests", return_value=dict(tools, compile="0" * 64)), \
                    patch.object(mix.request_path, "serve") as serve:
                rejected = root / "changed-compiler"
                code = mix.main(["run", *common, "--arm", mix.ENGINE, "--freeze", str(frozen),
                                 "--broker", str(package / "bin/goplsd"), "--output", str(rejected)])
                self.assertNotEqual(code, 0)
                failed = mix.load(rejected / "report.json")
                self.assertEqual(failed["status"], "BLOCKED")
                self.assertIn("Go tools", failed["reason"])
                serve.assert_not_called()
            with tempfile.NamedTemporaryFile(dir=prepared / "gocache"), patch.object(mix.request_path, "serve") as serve:
                rejected = root / "changed-build-cache"
                code = mix.main(["run", *common, "--arm", mix.ENGINE, "--freeze", str(frozen),
                                 "--broker", str(package / "bin/goplsd"), "--output", str(rejected)])
                self.assertNotEqual(code, 0)
                failed = mix.load(rejected / "report.json")
                self.assertEqual(failed["status"], "BLOCKED")
                self.assertIn("starting caches", failed["reason"])
                serve.assert_not_called()
            for arm in mix.ARMS:
                with self.subTest(arm=arm):
                    output = root / arm
                    command = ["run", *common, "--arm", arm, "--freeze", str(frozen),
                               "--broker", str(package / "bin/goplsd"), "--output", str(output)]
                    if arm == mix.NATIVE:
                        command.extend(oracle)
                    code = mix.main(command)
                    report = mix.load(output / "report.json")
                    self.assertEqual(code, 0, report.get("reason") or report.get("topologyProblems")
                                     or report.get("mix", {}).get("reasons"))
                    self.assertEqual(report["goToolSHA256"], tools)
                    self.assertEqual(report["goToolAfterSHA256"], tools)
                    self.assertEqual(report["cacheState"], caches)
                    self.assertEqual(report["goModuleAfterSHA256"], caches["goModuleSHA256"])
                    self.assertEqual(len(report["attachments"]), 1)
                    self.assertNotIn("go_vulncheck", report["hybridCatalog"])
                    self.assertEqual(report["attachments"][0]["catalogSHA256"],
                                     steady_mix.digest(report["hybridCatalog"]))
                    for name, tool in mix.hybrid_defaults(arm, report["forkModules"]).items():
                        self.assertEqual(tool, report["hybridCatalog"][name])
                    attached = report["attachments"][0]
                    self.assertGreater(attached["firstCorrectMs"], attached["initializeMs"])
                    self.assertEqual(attached["routes"], ["shared-index", "shared-index"])
                    snapshot = report["topologyAfterAttach"]
                    self.assertEqual(snapshot["indexedContexts"], 1)
                    self.assertEqual(snapshot["indexedClients"], 1)
                    self.assertEqual(snapshot["editorSessions"], 0)
                    self.assertEqual(snapshot["backendProcesses"], 0)
                    self.assertEqual(snapshot["nativeSessions" if arm == mix.NATIVE else "embeddedOpens"], 0)
                    self.assertEqual(report["topologyBefore"]["backendProcesses"], int(arm == mix.NATIVE))
                    self.assertEqual(report["mix"]["outcomes"], {"correct": len(events)})
                    self.assertEqual(report["mix"]["kinds"]["editor-diagnostics"]["samples"], 4)
                    self.assertEqual(report["sampledResources"]["maxSampledBackends"], int(arm == mix.NATIVE))
                    self.assertGreater(report["steadyMemoryBytes"], 0)


class RunGuardTests(unittest.TestCase):
    def test_attachment_variants_keep_the_oracle_tree_clean_and_pin_each_edit(self):
        for corpus, (markers, new_file, package) in mix.ATTACH_EDITS.items():
            with self.subTest(corpus=corpus), tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp).resolve()
                root = work / "source"
                for name, _ in markers:
                    (root / name).parent.mkdir(parents=True, exist_ok=True)
                    (root / name).write_text(SOURCE)
                (root / new_file).parent.mkdir(parents=True, exist_ok=True)
                pinned = mix.freeze_attach_edits(root, corpus, work)
                self.assertEqual(len(pinned), 10)
                self.assertFalse((root / new_file).exists())
                for name, _ in markers:
                    self.assertEqual((root / name).read_text(), SOURCE)
                    self.assertEqual(len({entry[name] for entry in pinned}), 10)
                self.assertTrue((work / "edits-1" / new_file).read_text().startswith(f"package {package}\n"))
                mix.apply_attach_edits(root, corpus, 9)
                self.assertEqual(pinned[8], {name: mix.scale.digest(root / name) for name in pinned[8]})
                with patch.object(mix.scale, "git", return_value="?? unexpected"):
                    with self.assertRaisesRegex(mix.Blocked, "checkout changes"):
                        mix.attach_changes([root], {}, corpus, "diverged")

    def test_go_tools_bind_bytes_even_if_the_go_command_does_not_change(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            go = root / "go"
            go.write_bytes(b"same launcher")
            args = type("Args", (), {"go": go, "timeout": 30})()
            env = {"HOME": str(root), "CGO_ENABLED": "0"}
            keys = ("compile", "asm", "link", "cgo")
            paths = {name: root / (name + ".exe" if os.name == "nt" else name) for name in keys}
            for name, path in paths.items():
                path.write_bytes(name.encode())
            with patch.object(mix.scale, "run", return_value=str(root)) as run:
                observed = mix.go_tool_digests(args, env)
                run.assert_called_once_with(go, "env", "GOTOOLDIR", env=env, cwd=str(root), timeout=30)
                self.assertEqual(set(observed), set(keys) - {"cgo"})
                env["CGO_ENABLED"] = "1"
                original = mix.go_tool_digests(args, env)
                self.assertEqual(set(original), set(keys))
                for name, path in paths.items():
                    with self.subTest(name=name):
                        before = path.stat()
                        path.write_bytes(name.upper().encode())
                        os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns))
                        changed = mix.go_tool_digests(args, env)
                        self.assertEqual([k for k in keys if changed[k] != original[k]], [name])
                        path.write_bytes(name.encode())
                paths["compile"].unlink()
                with self.assertRaisesRegex(mix.Blocked, "compile"):
                    mix.go_tool_digests(args, env)
            with patch.object(mix.scale, "run", return_value="."), self.assertRaisesRegex(mix.Blocked, "directory"):
                mix.go_tool_digests(args, env)

    def test_frozen_caches_bind_file_contents_and_require_the_real_corpus_inputs(self):
        with tempfile.TemporaryDirectory() as directory:
            build, modules = Path(directory) / "gocache", Path(directory) / "modcache"
            env = {"GOCACHE": str(build), "GOMODCACHE": str(modules), "GOPLSD_ARTIFACT_STORE": "off"}
            build.mkdir()
            (build / "archive").write_bytes(b"one")
            empty = mix.initial_caches(env, "small")
            with self.assertRaisesRegex(mix.Blocked, "missing prepared cache"):
                mix.initial_caches(env, "ptah")
            modules.mkdir()
            self.assertEqual(mix.initial_caches(env, "small"), empty)
            with self.assertRaisesRegex(mix.Blocked, "empty prepared cache"):
                mix.initial_caches(env, "x-tools")
            (modules / "source.go").write_bytes(b"one")
            frozen = mix.initial_caches(env, "ptah")
            for path, key in ((build / "archive", "goBuildSHA256"), (modules / "source.go", "goModuleSHA256")):
                with self.subTest(key=key):
                    before = path.stat()
                    path.write_bytes(b"two")
                    os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns))
                    self.assertNotEqual(mix.initial_caches(env, "ptah")[key], frozen[key])
                    path.write_bytes(b"one")

    @unittest.skipUnless(sys.platform in ("linux", "darwin"), "steady workload hosts")
    def test_each_run_has_private_caches_even_if_the_prepared_paths_are_links(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            prepared = root / "prepared"
            prepared.mkdir()
            args = type("Args", (), {"prepared": prepared, "go": Path("/bin/go"), "timeout": 30})()
            for cache in ("gocache", "modcache"):
                seed = root / cache
                seed.mkdir()
                (seed / "seed").write_bytes(b"frozen")
                (prepared / cache).symlink_to(seed, target_is_directory=True)
            with patch.object(mix.scale, "run", side_effect=["", "off"] * 3):
                for name in ("oracle", *mix.ARMS):
                    work = root / name
                    env = mix.run_environment(args, work, workload())
                    for key in ("GOCACHE", "GOMODCACHE"):
                        copied = Path(env[key])
                        self.assertEqual(copied.resolve().parent, work.resolve())
                        self.assertEqual((copied / "seed").read_bytes(), b"frozen")
                        (copied / "seed").write_bytes(b"changed")
                        (copied / "lock").touch(exist_ok=False)
            for cache in ("gocache", "modcache"):
                self.assertEqual((prepared / cache / "seed").read_bytes(), b"frozen")
                self.assertFalse((prepared / cache / "lock").exists())

    def test_telemetry_mode_is_set_and_verified_only_in_the_disposable_home(self):
        with tempfile.TemporaryDirectory() as temporary:
            work = Path(temporary)
            args = type("Args", (), {"prepared": work, "go": Path("/bin/go"), "timeout": 30})()
            env = {"HOME": str(work / "home")}
            with patch.object(mix.oracle, "environment", return_value=env), \
                    patch.object(mix.scale, "run", side_effect=["", "off"]) as run:
                mix.run_environment(args, work, workload())
            self.assertEqual([call.args for call in run.call_args_list],
                             [(args.go, "telemetry", "off"), (args.go, "telemetry")])
            for call in run.call_args_list:
                self.assertEqual(call.kwargs["env"]["HOME"], str(work / "home"))
                self.assertEqual(call.kwargs["cwd"], work)
            with patch.object(mix.oracle, "environment", return_value=env), \
                    patch.object(mix.scale, "run", side_effect=["", "local"]), self.assertRaises(mix.Blocked):
                mix.run_environment(args, work, workload())
            for override in ({"HOME": "/outside"}, {"XDG_CONFIG_HOME": "/outside"}):
                with patch.object(mix.oracle, "environment", return_value=dict(env, **override)), \
                        patch.object(mix.scale, "run") as run, self.assertRaises(mix.Blocked):
                    mix.run_environment(args, work, workload())
                run.assert_not_called()

    def test_replay_reconstructs_events_even_if_a_shorter_schedule_was_rehashed(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            fixture = workload()
            frozen = steady_mix.schedule(fixture, 341, 1, 1)
            del frozen["events"][0]
            del frozen["scheduleSHA256"]
            frozen["scheduleSHA256"] = steady_mix.digest(frozen)
            steady_mix.verify_schedule(frozen)
            expected = {"format": 1, "scheduleSHA256": frozen["scheduleSHA256"], "corpus": "fixture", **mix.harness_digests(),
                        "tools": {"goExecutableSHA256": mix.scale.digest(Path(__file__))},
                        "workloadSHA256": steady_mix.digest(fixture), "preparedManifestSHA256": "a"}
            args = type("Args", (), {"arm": mix.ENGINE, "go": Path(__file__), "prepared": directory,
                                    "freeze": directory, "workload": directory / "workload.json"})()
            mix.scale.dump(args.workload, fixture)
            mix.scale.dump(directory / "schedule.json", frozen)
            mix.scale.dump(directory / "expectations.json", expected)
            with patch.object(mix.oracle, "verify_prepared", return_value={"manifestSHA256": "a"}), \
                    self.assertRaisesRegex(mix.Blocked, "seeded workload"):
                mix.run_arm(args, {})

    def test_topology_problems_keep_the_ledger_and_name_the_responsible_arm(self):
        broken = mix.Blocked("the shared-engine arm runs 1 backend processes or no embedded engine")
        for arm, before, raises in ((mix.ENGINE, True, False), (mix.ENGINE, False, False),
                                    (mix.NATIVE, True, True), (mix.NATIVE, False, False)):
            args, problems = type("Args", (), {"arm": arm})(), []
            with self.subTest(arm=arm, before=before), patch.object(mix, "topology", side_effect=broken):
                if raises:
                    with self.assertRaises(mix.Blocked):
                        mix.checked_topology(args, None, None, 1, problems, before=before)
                else:
                    self.assertEqual(mix.checked_topology(args, None, None, 1, problems, before=before),
                                     {"problem": str(broken)})
                    self.assertEqual(problems, [str(broken)])

    def test_a_correct_ledger_still_requires_resource_evidence(self):
        resources = {"validProductSamples": 2, "validDiskSamples": 1, "peakSampledProductFDs": 30,
                     "validBackendSamples": 1}
        report = {"mixCPUSeconds": 0.1, "sampledPeakMemoryBytes": 321, "sampledResources": resources}
        self.assertTrue(mix.measured_resources(report))
        for key in ("mixCPUSeconds", "sampledPeakMemoryBytes"):
            self.assertFalse(mix.measured_resources({**report, key: None}))
        for key in resources:
            self.assertFalse(mix.measured_resources(dict(report, sampledResources={**resources, key: 0})))

    def test_backend_count_during_the_mix_changes_the_verdict(self):
        for arm, counts, verdict in ((mix.ENGINE, [0, 1, 0], "FAIL"),
                                     (mix.NATIVE, [1, 2, 1], "BLOCKED"),
                                     (mix.NATIVE, [1, 0, 1], "BLOCKED"),
                                     (mix.ENGINE, [None], "BLOCKED"),
                                     (mix.NATIVE, [1, None, 1], "PASS"),
                                     (mix.ENGINE, [0, 0], "PASS")):
            with self.subTest(arm=arm, counts=counts), patch.object(os, "sysconf", return_value=100, create=True):
                tree = mix.ProductTree(resources=True, backend_names=mix.BACKEND_NAMES)
                tree.add(101, "broker")
                row = dict(processCount=2, pssBytes=80, descriptors=9, diskReadBytes=3)
                with patch.object(tree, "sample", return_value=row):
                    tree.sample_resources()  # Unobserved setup sample.
                    row["backendProcesses"] = 4
                    tree.sample_resources()
                    mix.restart_sampling(tree, record=True)
                    for count in counts:
                        row["backendProcesses"] = count
                        tree.sample_resources()
                peak, resources = mix.restart_sampling(tree)
                self.assertEqual(resources["missingBackendSamples"], counts.count(None))
                self.assertEqual(resources["validBackendSamples"], len(counts) - counts.count(None))
                report = dict(arm=arm, mix={"status": "PASS"}, mixCPUSeconds=0.1, ledger=[1],
                              sampledPeakMemoryBytes=peak, sampledResources=resources)
                result = mix.finish_report(report, [])
                self.assertEqual(result["status"], verdict)
                self.assertEqual(result["ledger"], [1])
                self.assertEqual(result["steadyMemoryBytes"], 80)
                self.assertEqual(resources["memorySamplesBytes"], [80] * len(counts))
                self.assertNotIn("memorySamplesBytes", tree.resources)
                self.assertEqual("topologyProblems" in result, verdict != "PASS" and counts != [None])
                if counts == [None]:
                    report["mix"]["status"] = "FAIL"
                    self.assertEqual(mix.finish_report(report, [])["status"], "FAIL")

    def test_a_sample_crossing_the_mix_boundary_is_discarded(self):
        with patch.object(os, "sysconf", return_value=100, create=True):
            tree = mix.ProductTree(101, resources=True, backend_names=mix.BACKEND_NAMES)

        def overlap(**_):
            mix.restart_sampling(tree)
            return {"processCount": 1, "pssBytes": 80, "backendProcesses": 1}

        with patch.object(tree, "sample", side_effect=overlap):
            tree.sample_resources()
        self.assertIsNone(tree.peak)
        self.assertEqual(tree.resources["validProductSamples"], 0)
        self.assertEqual(tree.resources["validBackendSamples"], 0)
        self.assertIsNone(tree.resources["maxSampledBackends"])

    def test_sampling_restarts_at_the_mix_boundary(self):
        tree = type("Tree", (), {})()
        tree.lock = __import__("threading").Lock()
        tree.peak = 7
        tree.resources = {"validProductSamples": 3, "peakSampledPSSBytes": 9}
        self.assertEqual(mix.restart_sampling(tree), (7, {"validProductSamples": 3, "peakSampledPSSBytes": 9}))
        self.assertEqual((tree.peak, tree.resources), (None, {"validProductSamples": 0, "peakSampledPSSBytes": None}))

    def test_a_run_needs_the_oracle_go_and_prepared_fixture(self):
        with tempfile.TemporaryDirectory(prefix="steady-guard-") as temporary:
            root = Path(temporary)
            go = root / "go"
            go.write_bytes(b"go")
            frozen = steady_mix.schedule(dict(workload(), files=["api/a.go", "api/b.go", "api/c.go"]), 1, 1, 1)
            expectations = {"format": 1, "scheduleSHA256": frozen["scheduleSHA256"], "corpus": "fixture", **mix.harness_digests(),
                            "tools": {"goExecutableSHA256": mix.scale.digest(go)}, "preparedManifestSHA256": "a"}
            args = type("Args", (), {"arm": mix.ENGINE, "go": go, "prepared": root})()
            with patch.object(mix.oracle, "verify_prepared", return_value={"manifestSHA256": "a"}) as verified:
                mix.verify_freeze(args, frozen, expectations)
            verified.assert_called_once_with(root, "fixture", go=go)
            for key in mix.harness_digests():
                for digest in (None, "0" * 64):
                    with self.subTest(key=key, digest=digest), self.assertRaisesRegex(mix.Blocked, "driver, sampler or ledger"):
                        mix.verify_freeze(args, frozen, dict(expectations, **{key: digest}))
            with patch.object(mix.oracle, "verify_prepared", return_value={"manifestSHA256": "b"}), \
                    self.assertRaisesRegex(mix.Blocked, "prepared fixture differs"):
                mix.verify_freeze(args, frozen, expectations)
            with patch.object(mix.oracle, "verify_prepared", side_effect=ValueError("changed")), \
                    self.assertRaisesRegex(mix.Blocked, "does not verify: changed"):
                mix.verify_freeze(args, frozen, expectations)
            other = dict(expectations, tools={"goExecutableSHA256": "0" * 64})
            with self.assertRaisesRegex(mix.Blocked, "Go executable"):
                mix.verify_freeze(args, frozen, other)


class WorkloadFileTests(unittest.TestCase):
    def test_small_smoke_workload_resolves_in_the_pinned_corpus(self):
        repository = Path(__file__).resolve().parents[1]
        data = mix.load(repository / "research/qualification/steady-mix/small.json")
        steady_mix.validate_workload(data)
        corpus = mix.load(repository / "research/shared-index/experiment.json")["corpora"]["small"]
        module = corpus["module"]
        with tempfile.TemporaryDirectory(prefix="steady-small-") as temporary:
            root = Path(temporary)
            for name, body in corpus["files"].items():
                (root / name).parent.mkdir(parents=True, exist_ok=True)
                (root / name).write_text(body, encoding="utf-8")
            for query in data["navigation"]:
                mix.oracle.query_point(root, query)
            for name in [*data["files"], *data["editorFiles"], *(item["file"] for item in data["symbols"] + data["renames"])]:
                self.assertTrue((root / name).is_file(), name)
            for item in data["symbols"] + data["renames"]:
                self.assertIn(f"func {item['symbol']}(", (root / item["file"]).read_text(encoding="utf-8"))
            directories = {f"{module}/{path.parent.relative_to(root).as_posix()}" for path in root.rglob("*.go")}
            self.assertLessEqual(set(data["packages"]), directories)


    def test_manifest_binds_each_corpus_to_the_boundary_toolchain(self):
        directory = Path(__file__).resolve().parents[1] / "research/qualification"
        pins = mix.load(directory / "shared-engine-ptah.json")["qualification"]
        with tempfile.TemporaryDirectory() as temporary:
            for name in ("small", "ptah", "x-tools"):
                output = Path(temporary) / (name + ".json")
                self.assertEqual(mix.main(["manifest", name, "--output", str(output)]), 0)
                with patch.object(mix.oracle, "MANIFEST", output):
                    protocol = mix.oracle.manifest()
                    self.assertEqual(list(protocol["corpora"]), [name])
                    self.assertEqual(protocol["qualification"], pins)
                    with self.assertRaisesRegex(mix.Blocked, "QUALIFICATION_MANIFEST"):
                        mix.freeze_inputs(None, None, {"corpus": "small" if name != "small" else "ptah"})

    def test_freeze_validates_recipe_then_records_host_executable_digests(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            backend, go = root / "gopls", root / "go"
            backend.write_bytes(b"private host build")
            go.write_bytes(b"host Go")
            overlay = root / "overlay.json"
            mix.scale.dump(overlay, mix.qualification_manifest("small"))
            pins = mix.load(overlay)["qualification"]
            sidecar = root / "gopls.manifest.json"
            version = "go version " + pins["goVersion"] + " linux/amd64"
            data = dict(pins["backendManifest"], format=1, binarySHA256=mix.scale.digest(backend), goVersion=version)
            mix.scale.dump(sidecar, data)
            args = type("Args", (), {"go": go, "backend": backend, "manifest": sidecar,
                                      "prepared": root, "timeout": 30})()
            small = dict(workload(), corpus="small")
            with patch.dict(os.environ, HOME=str(root), XDG_CONFIG_HOME=str(root / "config")), \
                    patch.object(mix.oracle, "MANIFEST", overlay), patch.object(mix.oracle, "verify_prepared"), \
                    patch.object(mix.scale, "run", side_effect=["", "off", version] * 3) as run:
                work = root / "oracle"
                _, env, tools = mix.freeze_inputs(args, work, small)
                self.assertEqual([call.args for call in run.call_args_list],
                                 [(go, "telemetry", "off"), (go, "telemetry"), (go, "version")])
                self.assertEqual(env["HOME"], str(work / "home"))
                for call in run.call_args_list:
                    self.assertEqual(call.kwargs["env"]["HOME"], env["HOME"])
                    self.assertNotIn("XDG_CONFIG_HOME", call.kwargs["env"])
                self.assertEqual(tools["backendExecutableSHA256"], mix.scale.digest(backend))
                self.assertEqual(tools["backendManifestSHA256"], mix.scale.digest(sidecar))
                self.assertEqual(tools["goExecutableSHA256"], mix.scale.digest(go))
                self.assertEqual(mix.check_backend(args, tools), mix.backend_identity(tools))
                mix.scale.dump(sidecar, dict(data, variant="wrong"))
                with self.assertRaisesRegex(ValueError, "build manifest"):
                    mix.freeze_inputs(args, work, small)
                mix.scale.dump(sidecar, data)
                backend.write_bytes(b"changed")
                with self.assertRaisesRegex(mix.Blocked, "private backend"):
                    mix.check_backend(args, tools)
                sidecar.unlink()
                with self.assertRaisesRegex(mix.Blocked, "unavailable"):
                    mix.check_backend(args, tools)
                mix.scale.dump(sidecar, data)
                with self.assertRaisesRegex(ValueError, "build manifest"):
                    mix.freeze_inputs(args, work, small)

    def test_ptah_literal_search_requires_new_answers_without_rescheduling(self):
        path = mix.oracle.BASE_MANIFEST.parents[1] / "qualification/steady-mix/ptah.json"
        current = mix.load(path)
        old = mix.load(path)
        old["search"][1] = "CompareWithDatabase"
        before, after = (steady_mix.schedule(item, 8675309, 10, 10) for item in (old, current))
        self.assertEqual(before["events"], after["events"])
        searches = [e for e in after["events"] if e["kind"] == "search"]
        self.assertEqual(len(searches), 1200)
        probe = next(e for e in searches if e["query"] == 1)
        self.assertEqual(mix.text_request(current, probe, Path(".")),
                         ("search:1", "go_search", {"query": "'CompareWithDatabase"}))
        self.assertNotEqual(before["workloadSHA256"], after["workloadSHA256"])
        self.assertNotEqual(before["scheduleSHA256"], after["scheduleSHA256"])

    def test_corpus_workloads_bind_the_frozen_pins_and_queries(self):
        repository = Path(__file__).resolve().parents[1]
        experiment = mix.load(repository / "research/shared-index/experiment.json")["corpora"]["ptah"]
        overlay = mix.load(repository / "research/qualification/open-corpus.json")["corpus"]
        for name, corpus, frozen in (("ptah", "ptah", experiment), ("x-tools", "x-tools", overlay)):
            with self.subTest(name=name):
                data = steady_mix.validate_workload(
                    mix.load(repository / f"research/qualification/steady-mix/{name}.json"))
                self.assertEqual(data["corpus"], corpus)
                self.assertEqual(data["sources"]["revision"], frozen["revision"])
                self.assertIn(data["sources"]["repository"], frozen["repository"])
                queries = [{key: value for key, value in query.items() if key != "operations"}
                           for query in frozen["queries"]]
                self.assertEqual(data["navigation"][:len(queries)], queries)
                frozen_files = {query["file"] for query in frozen["queries"]}
                self.assertFalse(set(data["editorFiles"]) & frozen_files)
                for mutations in frozen["variants"].values():
                    self.assertFalse({mutation["file"] for mutation in mutations} & set(data["editorFiles"]))


class SourceCheckTests(unittest.TestCase):
    def test_a_checkout_must_match_the_pinned_blobs(self):
        files = {"go.mod": "module example.test\n", "api/n0.go": SOURCE, "api/a.go": "package api\n",
                 "api/b.go": "package api\n", "editor/e.go": "package editor\n"}
        with tempfile.TemporaryDirectory(prefix="steady-sources-") as temporary:
            root = Path(temporary)
            for name, text in files.items():
                (root / name).parent.mkdir(parents=True, exist_ok=True)
                (root / name).write_text(text, encoding="utf-8")
            env = mix.scale.environment(root, Path("/usr/bin/git"), True)
            env.update(GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@example.test",
                       GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@example.test")
            for command in (["init", "-q"], ["add", "."], ["commit", "-qm", "fixture"]):
                mix.scale.git(root, *command, env=env)
            revision = mix.scale.git(root, "rev-parse", "HEAD", env=env)
            blobs = {name: mix.scale.git(root, "rev-parse", f"HEAD:{name}", env=env)
                     for name in ("go.mod", "api/n0.go", "api/a.go", "api/b.go", "editor/e.go")}
            data = dict(workload(), sources={"repository": "example/fixture", "revision": revision,
                                             "module": "example.test", "blobs": blobs})
            steady_mix.validate_workload(data)
            mix.check_sources(data, root, env)
            (root / "api/a.go").write_text("package api\n\n// changed\n", encoding="utf-8")
            with self.assertRaisesRegex(mix.Blocked, "api/a.go differs"):
                mix.check_sources(data, root, env)
            with self.assertRaisesRegex(mix.Blocked, "pinned revision"):
                mix.check_sources(dict(data, sources=dict(data["sources"], revision="0" * 40)), root, env)
            (root / "api/a.go").write_text("package api\n", encoding="utf-8")
            prepared = root.with_name(root.name + "-prepared")
            prepared.mkdir()
            (prepared / "repository").symlink_to(root)
            (prepared / "workload.json").write_text(__import__("json").dumps(data), encoding="utf-8")
            argv = ["check", "--workload", str(prepared / "workload.json"), "--prepared", str(prepared),
                    "--go", "/usr/bin/git", "--output", str(prepared / "out")]
            try:
                self.assertEqual(mix.main(argv), 0)
                self.assertEqual(mix.load(prepared / "out/report.json")["status"], "PASS")
                (root / "api/b.go").write_text("package api\n\n// changed\n", encoding="utf-8")
                self.assertEqual(mix.main([*argv[:-1], str(prepared / "out2")]), 1)
                self.assertIn("api/b.go differs", mix.load(prepared / "out2/report.json")["reason"])
            finally:
                __import__("shutil").rmtree(prepared)


class EngineOracleTests(unittest.TestCase):
    def test_a_replaced_executable_is_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            program = Path(directory) / "gopls"
            args = SimpleNamespace(engine_gopls=program, go="go")
            for moment in ("never", "version", "answers"):
                with self.subTest(moment):
                    program.write_bytes(b"first")

                    def reached(now, value, moment=moment):
                        if now == moment:
                            program.write_bytes(b"second")
                        return value
                    with (patch.object(mix.scale, "run", lambda *_, **__: reached("version", "go1")),
                          patch.object(mix.steady_edits, "release_identity", return_value={"version": "v1"}),
                          patch.object(mix, "freeze_edits", lambda *_: reached("answers", {}))):
                        if moment == "never":
                            result = mix.freeze_engine_edits(args, None, {}, {}, "", {})
                            self.assertEqual(result["executableSHA256"], mix.scale.digest(program))
                        else:
                            with self.assertRaisesRegex(mix.Blocked, "changed during capture"):
                                mix.freeze_engine_edits(args, None, {}, {}, "", {})


class CommandTests(unittest.TestCase):
    def test_late_guard_error_overrides_success_without_discarding_the_result(self):
        @contextmanager
        def interrupted():
            yield
            raise BrokenPipeError("guard exit")

        with tempfile.TemporaryDirectory() as work:
            output = Path(work) / "result"
            complete = {"status": "PASS", "arm": mix.ENGINE, "ledger": [{"id": "p1"}]}

            def measured(args, report):
                report.update(complete)

            with (patch.object(mix, "descriptor_guard", interrupted),
                  patch.object(mix, "run_arm", measured)):
                code = mix.main(["run", "--workload", work, "--prepared", work, "--arm", mix.ENGINE,
                                 "--go", sys.executable, "--freeze", work, "--broker", sys.executable,
                                 "--output", str(output)])
            row = mix.load(output / "report.json")
            self.assertEqual(code, 1)
            self.assertEqual(row["status"], "FAIL")
            self.assertEqual(row["reason"], "BrokenPipeError: guard exit")
            self.assertEqual(row["ledger"], complete["ledger"])

    def test_arguments_bind_backends_to_the_right_arms(self):
        with tempfile.TemporaryDirectory(prefix="steady-cli-") as temporary:
            root = Path(temporary)
            base = ["--workload", str(root / "w.json"), "--prepared", str(root), "--output", str(root / "out")]
            for argv in (["freeze", *base, "--seed", "1"],
                         ["run", *base, "--arm", "native", "--freeze", str(root), "--broker", "/bin/goplsd"],
                         ["run", *base, "--arm", "shared-engine", "--freeze", str(root), "--broker", "/bin/goplsd",
                          "--backend", "/bin/gopls", "--backend-manifest", str(root / "m.json")]):
                with self.subTest(argv=argv[0]), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as stopped:
                    mix.main(argv)
                self.assertEqual(stopped.exception.code, 2)
                self.assertFalse((root / "out").exists())

    def test_a_run_refuses_expectations_from_another_schedule(self):
        frozen = steady_mix.schedule(dict(workload(), files=["api/a.go", "api/b.go", "api/c.go"]), 1, 1, 1)
        args = type("Args", (), {"arm": mix.ENGINE, "go": Path(__file__), "prepared": Path("/prepared")})()
        expectations = {"format": 1, "scheduleSHA256": frozen["scheduleSHA256"], "corpus": "fixture", **mix.harness_digests(),
                        "tools": {"goExecutableSHA256": mix.scale.digest(Path(__file__))}, "preparedManifestSHA256": "a"}
        with patch.object(mix.oracle, "verify_prepared", return_value={"manifestSHA256": "a"}):
            mix.verify_freeze(args, frozen, expectations)
        with self.assertRaisesRegex(mix.Blocked, "different schedule"):
            mix.verify_freeze(args, frozen, {"format": 1, "scheduleSHA256": "0" * 64, "corpus": "fixture"})


if __name__ == "__main__":
    unittest.main()
