"""Bind acceptance records to the effective configuration of their own corpus."""

import ast
from contextlib import ExitStack, contextmanager
from copy import deepcopy
import json
import os
from pathlib import Path
import re
import shutil
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import acceptance_cell
import acceptance_control
import acceptance_profiles
import acceptance_runtime
import acceptance_suite
import acceptance_verdict
import oracle_test_scope
import scale
import shared_index_oracle


SCRIPTS = Path(__file__).resolve().parent
QUALIFICATION = shared_index_oracle.ACCEPTANCE_SOURCES.parent
# Each shared manifest and the collection that holds one entry per corpus or control.
MANIFESTS = {"acceptance-queries.json": "corpora", "acceptance-profiles.json": "corpora",
             "acceptance-sources.json": "corpora", "acceptance-controls.json": "controls"}
PER_CORPUS = ("acceptance-queries.json", "acceptance-profiles.json", "acceptance-sources.json")


def entry(document, key, collection="corpora"):
    entries = document[collection]
    if isinstance(entries, dict):
        return entries[key]
    return next(item for item in entries if item["id"] == key)


def entry_ids(document, collection="corpora"):
    entries = document[collection]
    return list(entries) if isinstance(entries, dict) else [item["id"] for item in entries]


def string_values(value):
    if isinstance(value, str):
        yield value
    elif isinstance(value, dict):
        for item in value.values():
            yield from string_values(item)
    elif isinstance(value, list):
        for item in value:
            yield from string_values(item)


# The guard below recognizes a whole-file digest of a shared manifest: a hash
# call whose input reaches a manifest path, its bytes, or its text, directly or
# through a local name. Paths derived from a manifest path, such as
# ACCEPTANCE_SOURCES.parent / "fixture-inputs", name other files.
MANIFEST_CONSTANTS = {"ACCEPTANCE_QUERIES", "ACCEPTANCE_SOURCES", "PROFILES", "CONTROLS"}
MANIFEST_FILE = re.compile(r"acceptance-(?:queries|profiles|sources|controls)\.json")
HASHERS = {"digest", "file_digest", "stream_digest", "update", "new", "md5", "sha1", "sha256", "sha512",
           "blake2b", "blake2s"}
DERIVED_PATHS = {"parent", "parents", "with_name", "with_suffix", "with_stem", "joinpath"}
READERS = {"read_bytes", "read_text", "open"}
PATH_CONSTRUCTORS = {"Path", "PurePath", "PosixPath", "WindowsPath"}
PATH_FORMS = {"resolve", "absolute", "expanduser"}
SHELL_DIGEST = re.compile(r"(?:sha\d*sum|shasum|Get-FileHash|openssl\s+dgst|hashlib)[^\n]*" + MANIFEST_FILE.pattern)


def whole_manifest_digests(source, filename="<script>"):
    """Return the line numbers where Python source digests a shared manifest whole."""
    if not MANIFEST_FILE.search(source) and not any(name in source for name in MANIFEST_CONSTANTS):
        return []
    tree = ast.parse(source, filename)
    nodes = list(ast.walk(tree))
    # from shared_index_oracle import ACCEPTANCE_QUERIES as catalog
    paths = {alias.asname for node in nodes if isinstance(node, ast.ImportFrom) for alias in node.names
             if alias.name in MANIFEST_CONSTANTS and alias.asname}
    contents = set()

    def is_path(node):
        if isinstance(node, ast.Name):
            return node.id in MANIFEST_CONSTANTS or node.id in paths
        if isinstance(node, ast.Attribute):
            return node.attr in MANIFEST_CONSTANTS
        return isinstance(node, ast.Constant) and isinstance(node.value, str) and bool(MANIFEST_FILE.search(node.value))

    def is_path_value(node):
        # A value that names a manifest path when bound to a local name:
        # Path(...) or PurePath(...) over one, a resolved or absolute form,
        # or a join whose last part is a manifest file.
        if is_path(node):
            return True
        if isinstance(node, ast.BinOp) and isinstance(node.op, ast.Div):
            return is_path_value(node.right)
        if not isinstance(node, ast.Call):
            return False
        function = node.func
        name = function.attr if isinstance(function, ast.Attribute) else getattr(function, "id", None)
        if name in PATH_CONSTRUCTORS:
            return any(is_path_value(argument) for argument in node.args)
        return name in PATH_FORMS and isinstance(function, ast.Attribute) and is_path_value(function.value)

    def is_content(node):
        if isinstance(node, ast.Name):
            return node.id in contents
        if not isinstance(node, ast.Call):
            return False
        function = node.func
        if isinstance(function, ast.Attribute):
            return function.attr in READERS and is_path(function.value) or is_content(function.value)
        return isinstance(function, ast.Name) and function.id == "open" and bool(node.args) and is_path(node.args[0])

    def reaches(node):
        if is_path(node) or is_content(node):
            return True
        if isinstance(node, ast.Attribute) and node.attr in DERIVED_PATHS:
            return False
        return any(reaches(child) for child in ast.iter_child_nodes(node))

    def reads_chunks(node):
        # for chunk in iter(lambda: stream.read(size), b"") walks a manifest's content.
        return (isinstance(node, ast.Call) and isinstance(node.func, ast.Name) and node.func.id == "iter"
                and any(reaches(argument) for argument in node.args))

    def bindings(node):
        if isinstance(node, (ast.Assign, ast.AnnAssign, ast.NamedExpr)):
            targets = node.targets if isinstance(node, ast.Assign) else [node.target]
            return [(target, node.value, False) for target in targets if node.value is not None]
        if isinstance(node, ast.withitem) and node.optional_vars is not None:
            return [(node.optional_vars, node.context_expr, False)]
        if isinstance(node, (ast.For, ast.comprehension)):
            return [(node.target, node.iter, True)]
        return []

    assignments = [(target, value, loop) for node in nodes for target, value, loop in bindings(node)
                   if isinstance(target, ast.Name)]
    changed = True
    while changed:
        changed = False
        for target, value, loop in assignments:
            if is_path_value(value) and not loop:
                group = paths
            elif is_content(value) or loop and reads_chunks(value):
                group = contents
            else:
                continue
            if target.id not in group:
                group.add(target.id)
                changed = True
    lines = set()
    for node in nodes:
        if not isinstance(node, ast.Call):
            continue
        function = node.func
        name = function.attr if isinstance(function, ast.Attribute) else getattr(function, "id", None)
        arguments = [*node.args, *(keyword.value for keyword in node.keywords)]
        if name in HASHERS and any(reaches(argument) for argument in arguments):
            lines.add(node.lineno)
        elif name == "read_bytes" and isinstance(function, ast.Attribute) and is_path(function.value):
            # Raw manifest bytes have no use other than a whole-file digest.
            lines.add(node.lineno)
    return sorted(lines)


class ManifestEntryDigestTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="manifest-digest-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)

    def copy(self, name):
        path = self.root / name
        shutil.copyfile(QUALIFICATION / name, path)
        return path

    def test_hashed_input_uses_the_strict_manifest_parser(self):
        path = self.root / "sample.json"
        for data in (b'{"limit": 1, "limit": 2}', b'{"value": NaN}', b'{"value": Infinity}', b'"\xff"'):
            with self.subTest(data=data), self.assertRaises(ValueError):
                path.write_bytes(data)
                scale.read_manifest_with_digest(path)

    def test_each_shared_manifest_binds_an_entry_to_its_own_configuration(self):
        for name, collection in MANIFESTS.items():
            with self.subTest(manifest=name):
                path = self.copy(name)
                original = json.loads(path.read_text(encoding="utf-8"))
                first, second = entry_ids(original, collection)[:2]

                def digests(document):
                    scale.dump(path, document)
                    return [scale.manifest_entry_digest(path, key, collection) for key in (first, second)]

                before = digests(original)
                self.assertEqual(scale.manifest_entry_digests(path, collection)[first], before[0])
                self.assertNotEqual(before[0], before[1])
                other = deepcopy(original)
                entry(other, second, collection)["goplsdTestEdit"] = True
                after = digests(other)
                self.assertEqual(after[0], before[0], "an edit to another entry changed this entry's digest")
                self.assertNotEqual(after[1], before[1])
                own = deepcopy(original)
                entry(own, first, collection)["goplsdTestEdit"] = True
                self.assertNotEqual(digests(own)[0], before[0])
                shared_keys = [key for key in original if key != collection]
                self.assertIn("format", shared_keys)
                for key in shared_keys:
                    shared = deepcopy(original)
                    shared[key] = dict(shared[key], goplsdTestEdit=True) if isinstance(shared[key], dict) else 2
                    with self.subTest(shared=key):
                        self.assertTrue(all(new != old for new, old in zip(digests(shared), before)))
                future = dict(original, goplsdSharedSetting=True)
                self.assertTrue(all(new != old for new, old in zip(digests(future), before)))
                scale.dump(path, original)
                with self.assertRaisesRegex(ValueError, f"{name} has no {collection} entry 'goplsd-unknown'"):
                    scale.manifest_entry_digest(path, "goplsd-unknown", collection)

    def test_profile_defaults_are_part_of_every_corpus_configuration(self):
        path = self.copy("acceptance-profiles.json")
        original = json.loads(path.read_text(encoding="utf-8"))
        before = scale.manifest_entry_digests(path)
        changed = deepcopy(original)
        changed["defaults"]["indexTests"] = not changed["defaults"]["indexTests"]
        scale.dump(path, changed)
        after = scale.manifest_entry_digests(path)
        self.assertEqual(after.keys(), before.keys())
        self.assertTrue(all(after[corpus] != before[corpus] for corpus in before))

    def test_formatting_and_entry_order_do_not_count(self):
        for name, collection in MANIFESTS.items():
            with self.subTest(manifest=name):
                path = self.copy(name)
                before = scale.manifest_entry_digests(path, collection)
                document = json.loads(path.read_text(encoding="utf-8"))
                entries = document[collection]
                document[collection] = (dict(reversed(entries.items())) if isinstance(entries, dict)
                                        else list(reversed(entries)))
                path.write_text(json.dumps(document, indent=7, ensure_ascii=True), encoding="utf-8")
                self.assertEqual(scale.manifest_entry_digests(path, collection), before)

    def test_ambiguous_or_malformed_manifests_are_refused(self):
        path = self.root / "manifest.json"
        for text, reason in (('{"format": 1, "format": 2, "corpora": {}}', "repeats the JSON field 'format'"),
                             ('{"format": 1, "corpora": {"a": {}, "a": {}}}', "repeats the JSON field 'a'"),
                             ('{"format": 1, "corpora": [{"id": "a"}, {"id": "a"}]}', "without a unique id"),
                             ('{"format": 1, "corpora": [{"name": "a"}]}', "without a unique id"),
                             ('{"format": 1, "corpora": {"a": NaN}}', "non-finite number NaN"),
                             ('{"format": 1, "corpora": "a"}', "malformed 'corpora' collection"),
                             ('{"format": 1}', "no 'corpora' collection")):
            with self.subTest(text=text):
                path.write_text(text, encoding="utf-8")
                with self.assertRaisesRegex(ValueError, reason):
                    scale.manifest_entry_digests(path)

    def test_corpus_entries_do_not_reference_other_corpora(self):
        # An entry that named another corpus would depend on that corpus's
        # configuration, which its digest does not cover.
        for name in PER_CORPUS:
            document = scale.read_manifest(QUALIFICATION / name)
            corpora = set(entry_ids(document))
            for corpus in corpora:
                foreign = sorted(set(string_values(entry(document, corpus))) & (corpora - {corpus}))
                self.assertEqual(foreign, [], f"{name} entry {corpus} references {foreign}")


class WholeManifestDigestGuardTests(unittest.TestCase):
    def test_scripts_digest_shared_manifests_only_per_entry(self):
        findings = []
        for script in sorted(SCRIPTS.glob("*.py")):
            if script.name.startswith("test_"):
                continue
            lines = whole_manifest_digests(script.read_text(encoding="utf-8"), str(script))
            findings.extend(f"{script.name}:{line}" for line in lines)
        others = [*SCRIPTS.glob("*.sh"), *SCRIPTS.glob("*.ps1"), *(SCRIPTS.parent / ".github/workflows").glob("*.yml")]
        for path in sorted(others):
            for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
                if SHELL_DIGEST.search(line):
                    findings.append(f"{path.name}:{number}")
        self.assertEqual(findings, [], "digest a shared manifest with scale.manifest_entry_digest instead")

    def test_guard_recognizes_whole_and_per_entry_digests(self):
        whole = (
            "scale.digest(oracle.ACCEPTANCE_QUERIES)",
            "release.digest(ACCEPTANCE_SOURCES)",
            "scale.digest(acceptance_profiles.PROFILES)",
            "hashlib.sha256(acceptance_control.CONTROLS.read_bytes()).hexdigest()",
            "data = ACCEPTANCE_QUERIES.read_text()\nhashlib.sha256(data.encode())",
            "manifest = shared_index_oracle.ACCEPTANCE_SOURCES\nscale.digest(manifest)",
            "with PROFILES.open('rb') as stream:\n    hashlib.file_digest(stream, 'sha256')",
            "with open(CONTROLS, 'rb') as stream:\n    for chunk in iter(lambda: stream.read(4096), b''):\n        hasher.update(chunk)",
            "scale.digest(Path('research/qualification/acceptance-sources.json'))",
            "scale.digest(oracle.ACCEPTANCE_SOURCES.with_name('acceptance-profiles.json'))",
            "raw = ACCEPTANCE_QUERIES.read_bytes()",
            "from shared_index_oracle import ACCEPTANCE_QUERIES as catalog\nscale.digest(catalog)",
            "catalog = Path('research/qualification/acceptance-queries.json')\nscale.digest(catalog)",
            "catalog = pathlib.Path(ROOT / 'acceptance-profiles.json').resolve()\nscale.digest(catalog)",
            "catalog = ROOT / 'qualification' / 'acceptance-controls.json'\nhashlib.sha256(catalog.read_bytes())",
        )
        for snippet in whole:
            with self.subTest(snippet=snippet):
                self.assertTrue(whole_manifest_digests(snippet))
        per_entry = (
            "scale.manifest_entry_digest(ACCEPTANCE_QUERIES, corpus)",
            "scale.manifest_entry_digests(oracle.ACCEPTANCE_SOURCES)",
            "acceptance_control.control_digest(name)",
            "hashlib.sha256((ACCEPTANCE_SOURCES.parent / 'fixture-inputs' / name).read_bytes())",
            "scale.digest(args.plan)",
            "json.loads(ACCEPTANCE_SOURCES.read_text(encoding='utf-8'))",
            "inputs = Path(ACCEPTANCE_SOURCES.parent / 'fixture-inputs' / name)\nscale.digest(inputs)",
        )
        for snippet in per_entry:
            with self.subTest(snippet=snippet):
                self.assertEqual(whole_manifest_digests(snippet), [])
        self.assertTrue(SHELL_DIGEST.search("sha256sum research/qualification/acceptance-queries.json"))


class CellRecordTests(unittest.TestCase):
    def test_a_cell_with_a_stale_source_digest_is_a_blocked_record(self):
        with tempfile.TemporaryDirectory(prefix="cell-record-") as directory:
            plan = Path(directory) / "plan.json"
            plan.write_text("{}", encoding="utf-8")
            args = SimpleNamespace(prepared=Path(directory), plan=plan, frontend="indexed")
            cell = {"id": "alpha/indexed", "identity": {"sourceManifestSHA256": "0" * 64}}
            refusal = ValueError("the frozen cell's source manifest digest differs")
            with patch.object(acceptance_cell.acceptance_verdict, "validate_case", side_effect=refusal):
                result = acceptance_cell.record(args, {"candidateRevision": "a" * 40}, cell)
        self.assertEqual(result["status"], "BLOCKED")
        self.assertIn("source manifest digest differs", result["reason"])
        self.assertEqual(result["cell"], "alpha/indexed")


def mark_alpha_source(document):
    entry(document, "alpha")["issue"] = 291


def flip_alpha_query(document):
    query = document["corpora"]["alpha"]["queries"][0]
    query["includeDeclaration"] = not query["includeDeclaration"]


def bump_format(document):
    document["format"] = 2


class CorpusBindingTests(unittest.TestCase):
    """A record for one corpus survives edits to another corpus and fails on its own."""

    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="corpus-binding-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        manifests = self.root / "qualification"
        manifests.mkdir()
        self.paths = {name: manifests / name for name in MANIFESTS}
        for name, path in self.paths.items():
            shutil.copyfile(QUALIFICATION / name, path)
        stack = ExitStack()
        self.addCleanup(stack.close)
        stack.enter_context(patch.object(shared_index_oracle, "ACCEPTANCE_SOURCES", self.paths["acceptance-sources.json"]))
        stack.enter_context(patch.object(shared_index_oracle, "ACCEPTANCE_QUERIES", self.paths["acceptance-queries.json"]))
        stack.enter_context(patch.object(acceptance_profiles, "PROFILES", self.paths["acceptance-profiles.json"]))
        stack.enter_context(patch.object(acceptance_control, "CONTROLS", self.paths["acceptance-controls.json"]))

    def update(self, name, change):
        path = self.paths[name]
        document = json.loads(path.read_text(encoding="utf-8"))
        change(document)
        scale.dump(path, document)

    @contextmanager
    def edited(self, name, change):
        path = self.paths[name]
        original = path.read_bytes()
        self.update(name, change)
        try:
            yield
        finally:
            path.write_bytes(original)

    @staticmethod
    def entry_edits(corpus):
        """Return edits that a new corpus driver could make to one corpus's entries."""
        def add_query(document):
            queries = document["corpora"][corpus]["queries"]
            queries.append(dict(queries[0], id="goplsd-added-query"))

        def add_profile(document):
            profiles = document["corpora"][corpus]
            profiles["goplsd-added-profile"] = deepcopy(next(iter(profiles.values())))

        def move_revision(document):
            entry(document, corpus)["revision"] = "0" * 40

        return [("acceptance-queries.json", add_query), ("acceptance-profiles.json", add_profile),
                ("acceptance-sources.json", move_revision)]

    @classmethod
    def other_corpus_edits(cls, corpus):
        """Return entry edits for another corpus plus the addition of a new corpus."""
        def add_corpus(document):
            document["corpora"].append(dict(entry(document, corpus), id="goplsd-added-corpus"))

        return [*cls.entry_edits(corpus), ("acceptance-sources.json", add_corpus)]

    def prepare_alpha(self):
        """Add a local corpus to the copied manifests and prepare its source with the real driver."""
        go = scale.resolve_go(scale.absolute_program("go"))
        repository = self.root / "alpha"
        repository.mkdir()
        env = scale.environment(self.root, go, offline=True)
        Path(env["HOME"]).mkdir()
        (repository / "go.mod").write_text("module example.test/alpha\n\ngo 1.26\n", encoding="utf-8")
        (repository / "LICENSE").write_text("MIT License\n", encoding="utf-8")
        queries = []
        for package in "abcd":
            (repository / package).mkdir()
            filename = f"{package}/source.go"
            (repository / filename).write_text(f"package {package}\nvar X = 1\nvar Y = 2\nvar Z = 3\n", encoding="utf-8")
            queries.extend({"id": package + token, "file": filename, "module": ".", "scope": "workspace",
                            "anchor": f"var {token}", "token": token, "operations": ["definition"],
                            "includeDeclaration": True} for token in "XYZ")
        scale.git(repository, "init", "-q", "--object-format=sha1", env=env)
        scale.git(repository, "add", ".", env=env)
        scale.git(repository, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm",
                  "Alpha corpus", env=env)
        fixture = {"id": "alpha", "issue": 290, "repository": "https://example.invalid/alpha.git",
                   "revision": scale.git(repository, "rev-parse", "HEAD", env=env),
                   "licenseFiles": [{"path": "LICENSE", "identifier": "MIT",
                                     "gitBlob": scale.git(repository, "rev-parse", "HEAD:LICENSE", env=env)}],
                   "rootModule": {"path": "example.test/alpha", "go": "1.26",
                                  "gitBlob": scale.git(repository, "rev-parse", "HEAD:go.mod", env=env)},
                   "sourceCounts": {"trackedFiles": 6, "trackedGoFiles": 4}}
        self.update("acceptance-sources.json", lambda document: document["corpora"].append(fixture))
        self.update("acceptance-queries.json", lambda document: document["corpora"].update(alpha={"queries": queries}))
        recipe = {"root": ".", "workspace": "off", "selection": "anchor-packages"}
        self.update("acceptance-profiles.json", lambda document: document["corpora"].update(alpha={"pure": recipe}))
        prepared = self.root / "evidence" / "alpha" / "source"
        command = ["prepare-source", "alpha", "--prepared", str(prepared), "--source", str(repository), "--go", str(go)]
        self.assertEqual(shared_index_oracle.main(command), 0)
        return prepared, [query["id"] for query in queries]

    def test_prepared_source_follows_only_its_corpus_configuration(self):
        prepared, query_ids = self.prepare_alpha()
        source = acceptance_profiles.load(prepared / "source.json")
        self.assertEqual(source["sourceManifestSHA256"], scale.manifest_entry_digest(self.paths["acceptance-sources.json"], "alpha"))
        self.assertEqual(source["queryCatalogSHA256"], scale.manifest_entry_digest(self.paths["acceptance-queries.json"], "alpha"))
        shared_index_oracle.read_campaign_queries(prepared, query_ids)
        for name, change in self.other_corpus_edits("ptah-current"):
            with self.subTest(other=change.__name__), self.edited(name, change):
                shared_index_oracle.read_campaign_queries(prepared, query_ids)
        own = [("acceptance-sources.json", mark_alpha_source), ("acceptance-sources.json", bump_format),
               ("acceptance-queries.json", flip_alpha_query), ("acceptance-queries.json", bump_format)]
        for name, change in own:
            with (self.subTest(own=f"{name}:{change.__name__}"), self.edited(name, change),
                  self.assertRaisesRegex(ValueError, "differs from the pinned revision, manifests")):
                shared_index_oracle.read_campaign_queries(prepared, query_ids)

    # verify_prepared_workspace pins roots as POSIX paths; campaign hosts are Linux and macOS.
    @unittest.skipIf(os.name == "nt", "frozen campaign scopes pin POSIX roots")
    def test_frozen_cell_scope_and_oracle_follow_only_their_corpus_configuration(self):
        prepared, query_ids = self.prepare_alpha()
        source = acceptance_profiles.load(prepared / "source.json")
        recipe, modules, queries = acceptance_profiles.load_recipe(source, "pure")
        self.assertEqual(([query["id"] for query in queries], modules), (query_ids, ["."]))
        evidence = self.root / "evidence" / "alpha" / "pure"
        evidence.mkdir()
        scope_path, reference = evidence / "scope.json", evidence / "oracle.json"
        checkout = {"beforeSHA256": "a" * 64, "afterSHA256": "a" * 64}
        repository = str(prepared / "repository")
        # The same digest acceptance_profiles.prepare records in scope.json.
        scale.dump(scope_path, {key: recipe[key] for key in ("moduleMode", "indexTests", "cgo", "tags")} | {
            "profileID": "pure", "target": recipe["target"], "directoryFilters": [],
            "profileManifestSHA256": scale.manifest_entry_digest(self.paths["acceptance-profiles.json"], "alpha"),
            "original": {"roots": {"checkout": repository}, "workspace": "off", "patterns": ["./..."]}})
        archive = {"host": "linux/amd64", **{key: str(number) * 64 for number, key in
                                             enumerate(("archiveSHA256", "candidateSHA256", "backendSHA256", "sdkSHA256"), 1)}}
        probes = acceptance_suite.expected_probes(query_ids, "indexed", recipe)
        cell = acceptance_suite.freeze_case(archive, prepared, scope_path, "pure", "indexed", "alpha/pure/indexed", 7, probes)
        identity = cell["identity"]
        scale.dump(evidence / "preparation.json", {
            "status": "PASS", "scopeSHA256": identity["scopeSHA256"], "sdkSHA256": archive["sdkSHA256"], "corpus": "alpha",
            "profile": "pure", "sourceRevision": source["revision"], "queries": query_ids, "directoryFilters": [],
            "offlineGoEnvironment": oracle_test_scope.OFFLINE, "checkout": checkout,
            "mainModules": [{"directory": ".", "path": "example.test/alpha", "goVersion": "1.26"}]})
        # campaign-oracle copies the query catalog digest from the prepared source record.
        scale.dump(reference, {
            "status": "PASS", "scopeSHA256": identity["scopeSHA256"], "sourceRevision": source["revision"], "corpus": "alpha",
            "queryCatalogSHA256": source["queryCatalogSHA256"], "queries": query_ids, "analysisTarget": recipe["target"],
            "indexTests": True, "checkouts": {"source": checkout},
            "tools": {key: archive[key] for key in ("backendSHA256", "sdkSHA256")},
            "answers": {query["id"]: {"definition": [["checkout", query["file"], 1, 4, 1, 5]]} for query in queries}})
        plan = {"format": 1, "candidateRevision": "c" * 40, "frozenAt": "2026-01-01T00:00:00Z", "cells": [cell]}

        def accept():
            acceptance_suite.verify_frozen_scope(self.root, scope_path, reference, cell)
            sources = acceptance_profiles.load(self.paths["acceptance-sources.json"])
            digests = scale.manifest_entry_digests(self.paths["acceptance-sources.json"])
            return acceptance_verdict.reduce(plan, "d" * 64, [], sources, digests)

        verdict = accept()
        self.assertEqual(verdict["sourceManifestSHA256ByCorpus"], {"alpha": identity["sourceManifestSHA256"]})
        for name, change in self.other_corpus_edits("kubernetes"):
            with self.subTest(other=change.__name__), self.edited(name, change):
                self.assertEqual(accept()["sourceManifestSHA256ByCorpus"], verdict["sourceManifestSHA256ByCorpus"])

        def change_profile(document):
            document["corpora"]["alpha"]["pure"]["goplsdTestEdit"] = True

        def change_defaults(document):
            document["defaults"]["goplsdTestEdit"] = True

        refusals = [("acceptance-sources.json", mark_alpha_source, "does not match the pinned acceptance source"),
                    ("acceptance-profiles.json", change_profile, "scope differs from its pinned profile"),
                    ("acceptance-profiles.json", change_defaults, "scope differs from its pinned profile"),
                    ("acceptance-queries.json", flip_alpha_query, "independent oracle differs")]
        for name, change, reason in refusals:
            with (self.subTest(own=f"{name}:{change.__name__}"), self.edited(name, change),
                  self.assertRaisesRegex(ValueError, reason)):
                accept()

    def test_host_reports_bind_only_the_corpora_they_cover(self):
        revision, archive = "a" * 40, "b" * 64
        catalog = acceptance_profiles.load(self.paths["acceptance-profiles.json"])
        profiles = acceptance_suite.matrix(catalog, None)
        groups = acceptance_suite.profiles_by_corpus(profiles)

        def report(selected, selection):
            """Write a passing host report the way campaign-suite binds it, and return its current verdict."""
            excluded = acceptance_suite.excluded_cells(catalog, selected, acceptance_suite.FRONTENDS)
            keys = (f"{profile}/{frontend}" for profile in selected for frontend in acceptance_suite.FRONTENDS)
            row = {"candidateRevision": revision, "selection": selection, "archiveSHA256": archive,
                   "candidateSHA256": "1" * 64, "backendSHA256": "2" * 64, "sdkSHA256": "3" * 64,
                   "cells": {key: excluded.get(key, {"status": "PASS"}) for key in keys},
                   **acceptance_suite.corpus_bindings(acceptance_suite.profiles_by_corpus(selected),
                                                      acceptance_suite.pinned_digests())}

            def status():
                summary = acceptance_suite.summarize_host(row, selected, revision, acceptance_suite.pinned_digests(),
                                                          excluded, selection)
                return summary["status"]
            return row, status

        etcd, etcd_status = report(groups["etcd"], "corpus")
        self.assertEqual(set(etcd["sourceManifestSHA256ByCorpus"]), {"etcd"})
        _, whole_status = report(profiles, "pinned")
        self.assertEqual((etcd_status(), whole_status()), ("PASS", "PASS"))
        for name, change in self.entry_edits("kubernetes"):
            with self.subTest(other=change.__name__), self.edited(name, change):
                # The whole-host report also covers Kubernetes; the etcd report does not.
                self.assertEqual((etcd_status(), whole_status()), ("PASS", "BLOCKED"))
        for name, change in self.entry_edits("etcd"):
            with self.subTest(own=change.__name__), self.edited(name, change):
                self.assertEqual(etcd_status(), "BLOCKED")

    def test_mutation_control_follows_only_its_own_entry(self):
        name = "x-tools-analysis-type-error"
        controls = acceptance_profiles.load(self.paths["acceptance-controls.json"])["controls"]
        control = controls[name]
        answers = {control["query"]: {"definition": [["sdk", "src/go/ast/ast.go", 1, 0, 1, 3]]}}
        proof = {"control": name, "fixturePatchSHA256": acceptance_control.patch_digest(control),
                 "controlsManifestSHA256": acceptance_control.control_digest(name), "invalidStateCode": control["indexedError"],
                 "nativeDiagnostic": {"message": control["diagnosticText"], "severity": 1},
                 "restoredCheckout": {"beforeSHA256": "a" * 64, "afterSHA256": "a" * 64},
                 "originalFileSHA256": "b" * 64, "restoredFileSHA256": "b" * 64,
                 "oracleAnswers": answers, "restoredAnswers": answers}
        self.assertTrue(acceptance_control.verify_passing_control(proof, control))
        other = next(key for key in controls if key != name)

        def edit_other_control(document):
            document["controls"][other]["goplsdTestEdit"] = True

        def add_control(document):
            document["controls"]["goplsd-added-control"] = deepcopy(document["controls"][other])

        def edit_this_control(document):
            document["controls"][name]["goplsdTestEdit"] = True

        for change in (edit_other_control, add_control):
            with self.subTest(other=change.__name__), self.edited("acceptance-controls.json", change):
                self.assertTrue(acceptance_control.verify_passing_control(proof, control))
        for change in (edit_this_control, bump_format):
            with self.subTest(own=change.__name__), self.edited("acceptance-controls.json", change):
                self.assertFalse(acceptance_control.verify_passing_control(proof, control))


if __name__ == "__main__":
    unittest.main()
