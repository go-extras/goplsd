"""Qualify go-ethereum's cgo native routing and pure-Go isolation (#249).

go-ethereum builds crypto.Ecrecover, SigToPub and VerifySignature from
crypto/recover_nocgo.go with CGO_ENABLED=0 and from crypto/recover_cgo.go,
which wraps the secp256k1 C library of crypto/secp256k1, with cgo. The ckzg
tag selects crypto/kzg4844/kzg4844_ckzg_cgo.go. The driver binds the pure-go,
native-cgo and native-cgo-ckzg campaign profiles, each with its independent
private gopls oracle, and serves all three from one daemon on the read-only
prepared checkout and on disposable worktrees. pure-go is answered by the
saved-file index, by hybrid navigation and by `goplsd lsp`. The cgo profiles
must be refused by strict indexed mode and answered by hybrid native routing.
The story adds simultaneous ckzg and pure-go queries, at least 100
alternating batches, a type error at the cgo wrapper boundary, a change to a
header that the secp256k1 preamble includes, a profile whose C compiler does
not exist, and a cache-preserving restart. The binding, result and budget
rules are those of acceptance_hugo.py and acceptance_prometheus.py, whose
helpers this driver reuses; each acceptance criterion of #249 is reduced from
named cells.

With --engine, the standalone archive supplies the only candidate executable.
The private gopls is used exclusively as an oracle. Both service lifetimes
must use the embedded engine from that archive with no gopls child.

With --calibrate the driver never starts goplsd. It measures the budgeted
metrics with each profile's independent private gopls on the same prepared
inputs and freezes the performance budget for the candidate digest.
"""

import argparse
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import hashlib
import json
import math
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading
import time
from types import SimpleNamespace

import acceptance_guard as guard
import acceptance_hugo as hugo
import acceptance_navigation as navigation
import acceptance_overlays as overlays
import acceptance_profiles as profiles
import acceptance_prometheus as prometheus
import acceptance_restart as restart
import acceptance_runtime as runtime
import acceptance_suite
import acceptance_tailscale as tailscale
import acceptance_verdict
import oracle_test_scope
import scale
import scale_indexed_mcp
import scale_request_path
import shared_index_oracle as oracle


CORPUS = "go-ethereum"
REVISION = "849a9dfaabc9875c506b10bde7d0c64a3bfa26af"
NESTED_MODULES = {
    "cmd/keeper": "github.com/ethereum/go-ethereum/cmd/keeper",
    "cmd/keeper/mocks/bloomfilter": "github.com/holiman/bloomfilter/v2",
    "cmd/keeper/mocks/fastssz": "github.com/ferranbt/fastssz",
}
# The catalog default; pure-go names no target of its own. The cgo profiles analyze the native host.
TARGET = "linux/amd64"
INDEXED, CGO, CKZG = "pure-go", "native-cgo", "native-cgo-ckzg"
PROFILES = (INDEXED, CGO, CKZG)
CGO_PROFILES = (CGO, CKZG)
TAGS = {INDEXED: [], CGO: [], CKZG: ["ckzg"]}
RECOVER_QUERIES = ("crypto-ecrecover", "crypto-public-key-recovery", "crypto-verify-signature")
KZG_QUERY, WRAPPER_QUERY = "kzg-commitment-wrapper", "secp256k1-cgo-wrapper"
DEPENDENCY_QUERY = "crypto-ecdsa-dependency"
DISTINGUISHING = (*RECOVER_QUERIES, KZG_QUERY)
RECOVER_FILES = {False: "crypto/recover_nocgo.go", True: "crypto/recover_cgo.go"}
KZG_DIR, KZG_PACKAGE = "crypto/kzg4844", "github.com/ethereum/go-ethereum/crypto/kzg4844"
KZG_FILES = {INDEXED: f"{KZG_DIR}/kzg4844_ckzg_nocgo.go", CGO: f"{KZG_DIR}/kzg4844_ckzg_nocgo.go",
             CKZG: f"{KZG_DIR}/kzg4844_ckzg_cgo.go"}
KZG_EMBEDDED = ["trusted_setup.json"]
SECP_DIR = "crypto/secp256k1"
SECP_FILE = f"{SECP_DIR}/secp256.go"
CGO_PACKAGES = ["crypto", KZG_DIR]
# What strict indexed mode and hybrid navigation must answer for the cgo profiles. acceptance_suite.expected_probes
# derives the same outcomes from each recipe; check_catalog requires the recipes to name exactly these.
INDEX_PROFILE_CODE = "unsupported_index_profile"
HYBRID_REFUSALS = {DEPENDENCY_QUERY: "permission_denied"}
NATIVE_COVERAGE = "native-workspace"
# Native diagnostics of these files must agree with gopls check on the clean tree for each cgo profile.
CLEAN_FILES = (RECOVER_FILES[True], SECP_FILE)
REPOSITORY = tailscale.REPOSITORY
# (worktree, profile). The wrapper worktree holds pure-go next to native-cgo, so the wrapper type error has an
# unaffected profile in the same checkout; the header worktree is reloaded by the header cell.
WORKTREE_CONTEXTS = (("wrapper", CGO), ("wrapper", INDEXED), ("header", CGO), ("plain", CKZG))
WRAPPER_WORKTREE, HEADER_WORKTREE = "wrapper", "header"
WRAPPER_FILE, BYSTANDER_FILE = RECOVER_FILES[True], RECOVER_FILES[False]
IMPORTS_END = b'\t"github.com/ethereum/go-ethereum/crypto/secp256k1"\n)\n'
UNDEFINED = "goplsdGethUndefined"
EDIT_LINE = f"var _ = {UNDEFINED}\n".encode()
# The header is taken from the cgo preamble of secp256.go at the pinned revision, which includes
# "./libsecp256k1/src/secp256k1.c", "./libsecp256k1/src/modules/recovery/main_impl.h", two precomputed tables and
# "ext.h". header_layout checks this before any agent starts. ext.h is the only header that lies in the package
# directory itself.
HEADER_INCLUDE = "ext.h"
HEADER = f"{SECP_DIR}/{HEADER_INCLUDE}"
HEADER_MARKER = "goplsdGethHeaderMarker"
HEADER_LINE = f"#error {HEADER_MARKER}\n".encode()
# Preregistered native refresh of the header change. None is recorded only; True and False are judged.
# - Without a reload the contract promises nothing. A source-only change reaches the existing keeper as watched-file
#   events and the keeper is not rebuilt (docs/runtime.md:557-567; internal/watch/path.go:238-247 counts .h as a Go
#   input). gopls v0.24 asks clients to watch only Go and module files (internal/cache/snapshot.go:833-838 in the
#   gopls module) and associates only Go and assembly files with packages (internal/cache/metadata/graph.go:103-117),
#   so the event invalidates no package and the keeper keeps the cgo output generated before the change.
#   docs/shared-engine-architecture.md:452-453 states the same boundary: sessions see C-family changes only on their
#   next restart, as with a backend.
# - The frozen explicit reload is `goplsd context close --id CONTEXT_ID` (docs/runtime.md:690) followed by a new
#   client. The go command keys cgo output on the files of the package directory (docs/indexed-cgo-feasibility.md:55-56
#   and its "Package-local header changed" row), so a new keeper sees ext.h change even with the warm build cache, and
#   its native diagnostics must report the error. After the restore a second reload must clear it and answer the oracle.
#   `goplsd context refresh` is not a reload: it only establishes the observed disk inventory
#   (internal/manager/lease.go:832-845), which is the no-reload path above.
HEADER_EXPECTATION = {"changedWithoutReload": None, "changedAfterReload": True,
                      "restoredWithoutReload": None, "restoredAfterReload": False}
# The negative lane registers native-cgo once more with a C compiler that does not exist. The contract requires an
# explicit setup failure: a refused registration, attach or probe with one of these codes (docs/contracts.md:91,98).
# Any answer, even an empty one, is a partial analysis and fails the cell.
MISSING_PROFILE = "native-cgo-missing-cc"
MISSING_CC = "/nonexistent/goplsd-acceptance/cc"
MISSING_CODES = ("invalid_configuration", "workspace_load_failed")
# One probe that needs cgo output and one that does not.
MISSING_PROBES = (WRAPPER_QUERY, "block-header")
MISSING_MARKER = "C compiler"
# What the source predicts, recorded next to the observation for the first shakedown. Nothing looks up CC before
# an attach: internal/project/config.go:181-184 accepts CC as an environment key, workspace profile resolution
# does not resolve it, internal/supervisor/barrier.go:136 lists packages without -compiled, so cgo never runs, and
# internal/keeper/keeper.go:646 fails the initial load only on a gopls error message. Stock gopls v0.24 with a
# missing CC loads, reports "C compiler ... not found" as a package error and still answers definitions.
MISSING_PREDICTION = ("admitted: the attach succeeds and navigation answers, with the missing compiler reported only "
                      "as a package diagnostic; the cell then fails")
CKZG_ROUNDS = 10
NATIVE_FAILURE = "native-workspace hybrid query did not succeed: "
DIAGNOSTIC_SECTION = re.compile(r"^File `(.+)` has the following diagnostics:$", re.M)
ERROR_LINE = re.compile(r"^\d+:\d+-\d+:\d+: \[Error\] ")
NAVIGATION_METRICS = tailscale.NAVIGATION_METRICS
RECOVERY_CASES = ("wrapperEdit",)
BUDGET_METRICS = (*NAVIGATION_METRICS, "recoveryMs")
BUDGETED_PROFILES = PROFILES
CELLS = ("profiles", "sdk", "concurrent", "pureGo", "nativeCgo", "indexedRefusal", "ckzg", "worktrees", "wrapperEdit",
         "headerChange", "missingCompiler", "restart", "checkouts", "performance")
# Each acceptance criterion of #249 and the cells whose evidence decides it.
CRITERIA = {
    "distinctDefinitions": ("concurrent", "pureGo", "nativeCgo", "ckzg", "worktrees"),
    "indexedRefusal": ("indexedRefusal",),
    "hybridRouting": ("pureGo", "nativeCgo", "indexedRefusal"),
    "wrapperDiagnostics": ("nativeCgo", "wrapperEdit", "headerChange"),
    "missingPrerequisites": ("profiles", "missingCompiler"),
    "oracleAgreement": ("concurrent", "pureGo", "nativeCgo", "ckzg", "worktrees", "wrapperEdit", "headerChange",
                        "restart"),
    "checkoutPaths": ("concurrent", "worktrees", "wrapperEdit", "checkouts"),
    "measuredLifecycle": ("concurrent", "wrapperEdit", "headerChange", "restart", "performance"),
    "perCellEvidence": CELLS,
}

Blocked = tailscale.Blocked
combine, isolation_problem, refusal_verdict = tailscale.combine, tailscale.isolation_problem, tailscale.refusal_verdict
retired_verdict, insert_line = tailscale.retired_verdict, tailscale.insert_line
cell_status, product_phase = tailscale.cell_status, tailscale.product_phase
evidence_failure = tailscale.evidence_failure
unexpected_status, safe_digest, git_environment = (tailscale.unexpected_status, tailscale.safe_digest,
                                                   tailscale.git_environment)
native_check, definition_file = prometheus.native_check, prometheus.definition_file


def remedy(name):
    return (f"prepare it with `shared_index_oracle.py prepare-profile --prepared PREPARED --profile {name} "
            "--native-preflight --go GO --directory NEW_DIRECTORY` on the measured host, capture its oracle with "
            "`shared_index_oracle.py campaign-oracle` over the recorded query IDs, and pass both with --scope and "
            "--oracle")


def whole_module(spec):
    """Whether a prepared scope selects the whole root module with no directory filters.

    The anchor-package closure of the go-ethereum probes includes the root package, so preparation
    (acceptance_profiles.py, the selected == ["."] case) selects ./... without filters.
    """
    return spec.get("directoryFilters") == [] and spec["original"].get("patterns") == ["./..."]


def nested_module_evidence(repository, files):
    """Check that ./... stops at every nested module of the pinned checkout."""
    tracked = scale.git(repository, "ls-tree", "-r", "-z", "--name-only", REVISION, env=git_environment())
    declared = {path for path in tracked.split("\0") if path == "go.mod" or path.endswith("/go.mod")}
    if declared != {"go.mod", *(f"{root}/go.mod" for root in NESTED_MODULES)}:
        raise Blocked("the set of go-ethereum module declarations differs from the fixture")
    rows = {}
    for root, module in NESTED_MODULES.items():
        path = repository / root / "go.mod"
        if path.resolve(strict=True) != path or not path.is_file():
            raise Blocked(f"{root} has no direct module declaration")
        names = re.findall(r"^module[ \t]+(\S+)", path.read_text(encoding="utf-8"), flags=re.MULTILINE)
        if names != [module]:
            raise Blocked(f"{root} declares a different module")
        count = sum(owner == "checkout" and relative.startswith(root + "/") for owner, relative in files)
        if count:
            raise Blocked(f"the root module selection crosses the {root} boundary")
        rows[root] = {"module": module, "goModSHA256": scale.digest(path), "selectedGoFiles": count}
    return rows


def expected_recipe(name):
    """The target, tags, definition files and refusals the story pins for one profile."""
    cgo = name in CGO_PROFILES
    files = {query: ["checkout", RECOVER_FILES[cgo]] for query in RECOVER_QUERIES}
    files[KZG_QUERY] = ["checkout", KZG_FILES[name]]
    recipe = {"target": "host" if cgo else TARGET, "cgo": cgo, "tags": TAGS[name], "definitionFiles": files,
              "embedFiles": {KZG_PACKAGE: KZG_EMBEDDED}}
    if cgo:
        files[WRAPPER_QUERY] = ["checkout", SECP_FILE]
        recipe.update(indexedAdmission=INDEX_PROFILE_CODE, hybridRefusals=dict(HYBRID_REFUSALS),
                      cgoCompilePackages=list(CGO_PACKAGES))
    return recipe


def check_catalog():
    """Require the pinned catalogs to hold the probes, files and refusals this story names."""
    catalog = {query["id"]: query for query in profiles.corpus_queries(CORPUS)}
    for name in (*DISTINGUISHING, WRAPPER_QUERY, DEPENDENCY_QUERY, *MISSING_PROBES):
        if name not in catalog or "definition" not in catalog[name]["operations"]:
            raise ValueError(f"the go-ethereum query catalog lacks the definition probe {name}")
    if catalog[WRAPPER_QUERY]["file"] != WRAPPER_FILE or catalog[DEPENDENCY_QUERY]["scope"] != "dependency":
        raise ValueError("the go-ethereum wrapper or dependency probe is not the one this story names")
    recipes = {}
    for name in PROFILES:
        recipe, modules, selected = profiles.load_recipe({"corpus": CORPUS}, name)
        wanted = expected_recipe(name)
        ids = {query["id"] for query in selected}
        needed = set(DISTINGUISHING) | ({WRAPPER_QUERY, DEPENDENCY_QUERY, *MISSING_PROBES} if wanted["cgo"] else set())
        if (recipe["target"] != wanted["target"] or recipe["tags"] != wanted["tags"]
                or recipe["cgo"] is not wanted["cgo"]
                or modules != ["."] or recipe["workspace"] != "off" or recipe["selection"] != "anchor-packages"
                or recipe["moduleMode"] != "readonly" or recipe["indexTests"] is not True
                or recipe.get("directoryFilters") or recipe.get("indexedRefusals")
                or recipe.get("indexedAdmission") != wanted.get("indexedAdmission")
                or recipe.get("hybridRefusals", {}) != wanted.get("hybridRefusals", {})
                or recipe.get("cgoCompilePackages") != wanted.get("cgoCompilePackages")
                or {key: recipe.get("definitionFiles", {}).get(key) for key in wanted["definitionFiles"]}
                != wanted["definitionFiles"] or recipe.get("embedFiles") != wanted["embedFiles"]
                or not needed <= ids or (WRAPPER_QUERY in ids) is not wanted["cgo"]):
            raise ValueError(f"the pinned {name} profile differs from the cgo routing story")
        recipes[name] = recipe
    return recipes


def expected_routes(recipe, ids, engine_arm=False):
    """What each frontend must do with a profile's probes, as the campaign suite expects it."""
    return {frontend: acceptance_suite.expected_probes(ids, frontend, recipe, engine_arm)
            for frontend in ("indexed", "hybrid", "lsp")}


def route_engine(probes):
    """The one engine that a frontend's accepted probes must report, or None."""
    engines = {row["engine"] for row in probes.values() if "engine" in row}
    return engines.pop() if len(engines) == 1 else None


def admission_code(routes):
    return routes["indexed"].get("profile-admission", {}).get("errorCode")


def hybrid_codes(routes):
    return {query: row["errorCode"] for query, row in routes["hybrid"].items() if row["outcome"] == "REFUSE"}


def primary_frontend(spec):
    """Strict indexed mode for an index-eligible profile, hybrid native routing for one the index refuses."""
    return "hybrid" if spec.get("indexedAdmission") else "indexed"


def navigation_profile(spec):
    return dict(tailscale.navigation_profile(spec), hybridIndexAvailable=spec.get("hybridIndexAvailable", True))


def settings(spec, go, cache):
    """The registered profile: GOWORK off, the anchor-package filters and, with cgo, the pinned compiler settings."""
    registered = dict(tailscale.settings(spec, go, cache, spec.get("compilerEnvironment")),
                      settings={"directoryFilters": list(spec["directoryFilters"])})
    if spec["cgo"]:
        registered["cgo"] = "1"
    return registered


def missing_compiler_settings(registered):
    """The same registered cgo profile with a C compiler that does not exist."""
    return dict(registered, env=dict(registered["env"], CC=MISSING_CC))


def preamble_includes(source):
    """The files the cgo preamble of one Go source includes with quotes, in order.

    The preamble is the block comment right before `import "C"`; a source without one includes nothing.
    """
    end = source.find('\nimport "C"\n')
    head = source[:end].rstrip() if end >= 0 else ""
    if not head.endswith("*/") or "/*" not in head:
        return []
    block = head[head.rfind("/*") + 2:-2]
    return re.findall(r'^\s*#\s*include\s+"([^"]+)"', block, re.M)


def header_layout(repository):
    """Check that the secp256k1 preamble includes the header the story changes, from the package directory."""
    source = (repository / SECP_FILE).read_text(encoding="utf-8")
    includes = preamble_includes(source)
    header = repository / HEADER
    if HEADER_INCLUDE not in includes or not header.is_file() or header.parent != (repository / SECP_FILE).parent:
        raise Blocked(f"the cgo preamble of {SECP_FILE} does not include {HEADER_INCLUDE} from its package directory")
    if not header.read_bytes().endswith(b"\n"):
        raise Blocked(f"{HEADER} does not end with a newline")
    return {"includes": includes, "header": HEADER, "sha256": scale.digest(header)}


def append_line(path, line):
    """Append one whole line to a file that ends with a newline; return the original bytes."""
    original = path.read_bytes()
    if not original.endswith(b"\n") or not line.endswith(b"\n"):
        raise Blocked(f"{path.name} cannot take a whole appended line")
    path.write_bytes(original + line)
    return original


def native_failure(error):
    """The typed code of a failed native-workspace hybrid query, or None."""
    text = str(error)
    if isinstance(error, ValueError) and text.startswith(NATIVE_FAILURE):
        return text.removeprefix(NATIVE_FAILURE)
    return None


def error_lines(text, path):
    """The error diagnostics a go_diagnostics text reports for one file, one line each."""
    sections = DIAGNOSTIC_SECTION.split(text)
    found = []
    for name, body in zip(sections[1::2], sections[2::2]):
        if name == str(path) or Path(name).resolve() == Path(path).resolve():
            found += [line for line in body.splitlines() if ERROR_LINE.match(line)]
    return found


# Verdicts.


def routes_verdict(name, observed, oracle_answers, wanted, engines):
    """Every route of one profile resolves the pinned files and answers as its oracle does, with its engine.

    observed maps a route to {"answers", "engine"}; wanted maps a query to its pinned [root, path]; engines maps a
    route to the engine the campaign suite expects, or to None for a route without engine provenance.
    """
    for query, location in wanted.items():
        if definition_file(oracle_answers, query) != location:
            return "BLOCKED", f"the {name} oracle does not resolve {query} to {location[1]}"
    for route, engine in engines.items():
        row = observed.get(route)
        if not isinstance(row, dict) or not isinstance(row.get("answers"), dict):
            return "BLOCKED", f"no {route} answers for {name}"
        for query, location in wanted.items():
            found = definition_file(row["answers"], query)
            if found != location:
                return "FAIL", f"{name} via {route} resolved {query} to {found}, not {location[1]}"
        differing = sorted(query for query in set(oracle_answers) | set(row["answers"])
                           if row["answers"].get(query) != oracle_answers.get(query))
        if differing:
            return "FAIL", f"{name} via {route} differs from its oracle for {', '.join(differing)}"
        if engine is not None and row.get("engine") != engine:
            return "FAIL", f"{name} via {route} reported engine {row.get('engine')!r}, not {engine}"
    return "PASS", None


def clean_verdict(name, observed, oracle_states):
    """Native diagnostics report no error in a clean wrapper file where gopls check reports none."""
    for relative in CLEAN_FILES:
        state = (oracle_states or {}).get(relative)
        if not isinstance(state, dict) or state.get("marker") is not False:
            return "BLOCKED", f"gopls check does not report {relative} clean for {name}"
        row = (observed or {}).get(relative)
        if not isinstance(row, dict) or not isinstance(row.get("errors"), list):
            return "BLOCKED", f"no native diagnostics were recorded for {relative} in {name}"
        if row["errors"]:
            return "FAIL", f"native diagnostics report an error in the clean {relative} for {name}: {row['errors'][0]}"
    return "PASS", None


def native_cgo_verdict(rows):
    """Hybrid routing answers each cgo profile natively, as its oracle does, within the native workspace scope."""
    for name, row in sorted(rows.items()):
        context = row.get("context") or {}
        observed = {"hybrid": {"answers": row.get("answers"), "engine": context.get("engine")}}
        status, reason = routes_verdict(name, observed, row["oracle"], row["wanted"], {"hybrid": row["engine"]})
        if status != "PASS":
            return status, reason
        scope = context.get("scope") or {}
        if (context.get("coverage") != NATIVE_COVERAGE or scope.get("testScope") != NATIVE_COVERAGE
                or scope.get("cgoEnabled") is not True):
            return "FAIL", f"the {name} hybrid answers do not report the native workspace scope with cgo"
        for query, code in sorted(row["codes"].items()):
            status, reason = refusal_verdict((row.get("refusals") or {}).get(query), code)
            if status != "PASS":
                return "FAIL", f"the {name} hybrid {query} probe: {reason}"
        status, reason = clean_verdict(name, row.get("diagnostics"), row.get("oracleDiagnostics"))
        if status != "PASS":
            return status, reason
    missing = [name for name in CGO_PROFILES if name not in rows]
    if missing:
        return "BLOCKED", "no product evidence for " + ", ".join(missing)
    return "PASS", None


def indexed_refusal_verdict(rows):
    """Strict indexed mode refuses each cgo profile with its code; only the eligible profile offers index batches."""
    for name in CGO_PROFILES:
        row = rows.get(name)
        if row is None:
            continue
        status, reason = refusal_verdict(row.get("indexed"), row.get("code"))
        if status != "PASS":
            return "FAIL", f"strict indexed {name}: {reason}"
        catalog = row.get("catalog") or {}
        if catalog.get("problem"):
            return "FAIL", f"the hybrid {name} catalog: {catalog['problem']}"
        if catalog.get("batch") is not False:
            return "FAIL", f"the hybrid {name} catalog advertises goplsd_index_batch"
    eligible = (rows.get(INDEXED) or {}).get("catalog")
    if eligible is not None and (eligible.get("problem") or eligible.get("batch") is not True):
        return "FAIL", "the hybrid pure-go catalog does not offer goplsd_index_batch as an eligible profile must"
    missing = [name for name in PROFILES if name not in rows]
    if missing:
        return "BLOCKED", "no evidence for " + ", ".join(missing)
    return "PASS", None


def ckzg_verdict(observed, wanted):
    """Every simultaneous round of pure-go and native-cgo-ckzg resolves the KZG wrapper as its own oracle does."""
    for name, row in sorted(observed.items()):
        if definition_file({KZG_QUERY: row["oracle"]}, KZG_QUERY) != wanted[name]:
            return "BLOCKED", f"the {name} oracle does not resolve {KZG_QUERY} to {wanted[name][1]}"
        if not row["rounds"]:
            return "BLOCKED", f"no simultaneous {name} rounds were recorded"
        for number, answer in enumerate(row["rounds"]):
            if answer != row["oracle"]:
                found = definition_file({KZG_QUERY: answer}, KZG_QUERY)
                return "FAIL", f"{name} resolved {KZG_QUERY} to {found} in simultaneous round {number}"
    missing = [name for name in (INDEXED, CKZG) if name not in observed]
    if missing:
        return "BLOCKED", "no simultaneous evidence for " + ", ".join(missing)
    if observed[INDEXED]["oracle"] == observed[CKZG]["oracle"]:
        return "BLOCKED", "the pure-go and ckzg oracles do not distinguish the KZG wrapper"
    return "PASS", None


def wrapper_verdict(diagnostics, oracle_states, refusal, code):
    """The wrapper type error: native diagnostics as in hugo, and strict indexed mode still refuses the profile."""
    status, reason = refusal_verdict(refusal, code)
    if status != "PASS":
        reason = f"the strict indexed {CGO} client during the type error: {reason}"
    return combine((status, reason), hugo.diagnostics_verdict(diagnostics, oracle_states))


def header_verdict(observed, oracle_states):
    """Judge the header change against HEADER_EXPECTATION; oracle_states come from gopls check with fresh caches."""
    states = oracle_states or {}
    markers = {state: (states.get(state) or {}).get("marker") for state in ("before", "changed", "restored")}
    if markers != {"before": False, "changed": True, "restored": False}:
        return "BLOCKED", "gopls check with a fresh build cache does not separate the header error from a clean header"
    for key, wanted in HEADER_EXPECTATION.items():
        if wanted is None:
            continue
        row = (observed.get(key) or {}).get("diagnostics")
        if isinstance(row, dict) and row.get("error"):
            return "FAIL", f"no native diagnostics {key}: {row['error']}"
        if not isinstance(row, dict) or type(row.get("marker")) is not bool:
            return "BLOCKED", f"no native diagnostics were recorded {key}"
        if row["marker"] is not wanted:
            return "FAIL", f"native diagnostics {'lack' if wanted else 'still report'} the header error {key}"
    answers = (observed.get("restoredAfterReload") or {}).get("answers")
    if not isinstance(answers, dict) or answers.get("status") != "PASS":
        return "BLOCKED", "no oracle answers were recorded after the restore and its reload"
    return "PASS", None


def missing_compiler_verdict(row):
    """A missing C compiler must fail setup explicitly with a preregistered code, never answer."""
    if not isinstance(row, dict):
        return "BLOCKED", "no outcome was recorded for the missing compiler"
    if row.get("compilerExists") is not False:
        return "BLOCKED", f"the missing compiler path {MISSING_CC} exists or was not checked"
    if row.get("stage") == "registration":
        if row.get("errorCode") in MISSING_CODES:
            return "PASS", None
        return "FAIL", f"the registration was refused with {row.get('errorCode')!r}, not {MISSING_CODES}"
    probes = row.get("probes") or {}
    if set(probes) != set(MISSING_PROBES):
        return "BLOCKED", "not every missing-compiler probe was recorded"
    answered = sorted(query for query, probe in probes.items() if probe.get("outcome") != "REFUSED")
    if answered:
        return "FAIL", (f"the profile without its C compiler answered {', '.join(answered)}: a partial analysis, "
                        "not an explicit setup failure")
    for query, probe in sorted(probes.items()):
        if probe.get("errorCode") not in MISSING_CODES or probe.get("fallback") is not False:
            return "FAIL", f"{query} was refused with {probe.get('errorCode')!r}, not {MISSING_CODES}"
        if probe.get("late"):
            return "FAIL", f"{query} was refused only after the deadline"
    return "PASS", None


def worst_metrics(navigation_rows, recovery):
    """Keep measured breaches visible even when another required row is incomplete."""
    measured, missing = {}, []

    def include(name, row, keys):
        for key in keys:
            value = row.get(key) if isinstance(row, dict) else None
            if not acceptance_verdict.metric(value):
                missing.append(f"{name}.{key}")
            else:
                measured[key] = max(measured.get(key, value), value)

    for name in BUDGETED_PROFILES:
        row = navigation_rows.get(name)
        include(name, row.get("metrics") if isinstance(row, dict) else None, NAVIGATION_METRICS)
    for name in RECOVERY_CASES:
        include(name, recovery.get(name), ("recoveryMs",))
    return measured, missing


def performance_verdict(measured, budget, candidate, started, missing_rows=()):
    if budget is None:
        return "BLOCKED", ("no frozen go-ethereum performance budget; freeze one from an oracle-only calibration "
                           "before candidate timing and pass it with --budget")
    return prometheus.performance_verdict(measured, budget, candidate, started, missing_rows)


def reduce_cells(cells):
    criteria = {}
    for name, needed in CRITERIA.items():
        statuses = {cell: cell_status(cells.get(cell)) for cell in needed}
        failed = [cell for cell, status in statuses.items() if status == "FAIL"]
        blocked = [cell for cell, status in statuses.items() if status == "BLOCKED"]
        criteria[name] = {"status": "FAIL" if failed else "BLOCKED" if blocked else "PASS", "cells": list(needed),
                          "failed": failed, "blocked": blocked}
    statuses = {row["status"] for row in criteria.values()}
    return "FAIL" if "FAIL" in statuses else "BLOCKED" if "BLOCKED" in statuses else "PASS", criteria


def probe_counts(cells):
    """Accepted navigation by profile and frontend, refused probes and native fallbacks across the cells."""
    def evidence(cell):
        return (cells.get(cell) or {}).get("evidence") or {}

    concurrent = evidence("concurrent").get("profiles", {})
    rows = [row.get("indexed") for row in evidence("indexedRefusal").get("profiles", {}).values()]
    for row in evidence("nativeCgo").get("profiles", {}).values():
        rows += list((row.get("refusals") or {}).values())
    rows.append(evidence("wrapperEdit").get("indexedRefusal"))
    rows += list(((evidence("missingCompiler").get("observed") or {}).get("probes") or {}).values())
    rows = [row for row in rows if isinstance(row, dict)]
    return {"acceptedByProfile": {name: row["probes"]["accepted"] for name, row in concurrent.items()},
            "frontendByProfile": {name: row["frontend"] for name, row in concurrent.items()},
            "refused": sum(1 for row in rows if row.get("outcome") == "REFUSED"),
            "answeredWhereRefusalWasRequired": sum(1 for row in rows if row.get("outcome") != "REFUSED"),
            "fallbacks": sum(1 for row in rows if row.get("fallback")),
            "navigation": ("indexed for pure-go and hybrid native routing for the cgo profiles; pure-go is also "
                           "asked through hybrid and goplsd lsp")}


def safe_entry_digest(path):
    try:
        return scale.manifest_entry_digest(path, CORPUS)
    except (OSError, ValueError):
        return None


# Binding.


def bind_profile(args, prepared, repository, scope_path, oracle_path, work, host):
    """Bind one prepared scope to its oracle and check its offline native inputs before any agent starts."""
    spec = json.loads(scope_path.read_text(encoding="utf-8"))
    record = json.loads(oracle_path.read_text(encoding="utf-8"))
    name = spec.get("profileID")
    if name not in PROFILES:
        raise Blocked(f"the scope names profile {name!r}, which is not part of this story")
    wanted = expected_recipe(name)
    _, queries = restart.verify_inputs(args, record, prepared, scope_path)
    target = host if wanted["target"] == "host" else wanted["target"]
    cgo = wanted["cgo"]
    if (spec["target"] != target or spec["tags"] != wanted["tags"] or spec["cgo"] is not cgo
            or spec["moduleMode"] != "readonly" or spec["indexTests"] is not True
            or spec["original"]["workspace"] != "off" or not whole_module(spec)
            or {identity: Path(path).resolve() for identity, path in spec["original"]["roots"].items()}
            != {"checkout": repository}
            or spec.get("indexedAdmission") != wanted.get("indexedAdmission")
            or spec.get("hybridIndexAvailable", True) is cgo
            or spec.get("hybridRefusals", {}) != wanted.get("hybridRefusals", {}) or spec.get("indexedRefusals")
            or spec.get("cgoCompilePackages") != wanted.get("cgoCompilePackages")
            or bool(spec.get("compilerEnvironment")) is not cgo or bool(spec.get("compiler")) is not cgo):
        raise Blocked(f"the {name} scope is not the pinned profile over the prepared repository on this host")
    if record["analysisTarget"] != spec["target"] or record["indexTests"] is not spec["indexTests"]:
        raise Blocked(f"the {name} oracle reports a different source profile")
    navigation.verify_definition_files(wanted["definitionFiles"], record["answers"])
    recipe, _, selected = profiles.load_recipe({"corpus": CORPUS}, name)
    prometheus.selection_problem(name, record["answers"], selected)
    refused = sorted(wanted.get("hybridRefusals", {}))
    for query in refused:
        # As campaign-replay requires: a native dependency refusal needs an oracle target outside the checkout.
        definition = record["answers"][query]["definition"]
        if not definition or any(span[0] not in ("sdk", "modcache") for span in definition):
            raise Blocked(f"the {name} oracle does not resolve {query} outside the checkout")
    refusals = oracle.read_campaign_queries(prepared, refused)[1] if refused else []
    work.mkdir()
    (work / "environment").mkdir()
    env, fixed = oracle.campaign_environment(args.go, spec, work / "environment", args.timeout)
    roots, env, patterns = oracle.campaign_scope(spec["original"], env, work / "build")
    version = scale.run(args.go, "env", "GOVERSION", env=env, timeout=args.timeout)
    preflight = tailscale.native_preflight(args.go, repository, env, spec["tags"], args.timeout, scratch=work,
                                           tests=spec["indexTests"])
    if preflight["status"] != "PASS":
        raise Blocked(f"{name} lacks complete offline native inputs ({preflight['reason']}); {remedy(name)}")
    scope = oracle_test_scope.Scope(roots, fixed)
    packages = oracle_test_scope.graph(args.go, repository, dict(env, GOCACHE=str(work / "scope-build")), patterns,
                                       spec["tags"], args.timeout, tests=spec["indexTests"])
    files = scope.selected_sources(packages, spec["indexTests"])
    inactive = [query["id"] for query in queries if scope.identify(repository / query["file"]) not in files]
    if inactive:
        raise Blocked(f"the {name} selection omits query sources: {', '.join(inactive)}")
    cache = Path(spec["moduleCache"]).resolve(strict=True)
    # Hybrid navigation answers every selected probe but the preregistered refusals.
    return SimpleNamespace(name=name, spec=spec, record=record,
                           queries=[query for query in queries if query["id"] not in refused], refusals=refusals,
                           expected={key: value for key, value in record["answers"].items() if key not in refused},
                           routes=expected_routes(recipe, [query["id"] for query in selected],
                                                  getattr(args, "engine", False)),
                           frontend=primary_frontend(spec), env=env, fixed=fixed, patterns=patterns, files=files,
                           nestedModules=nested_module_evidence(repository, files),
                           version=version, cache=cache, ownCache=cache, aliases=dict(scope.selected_aliases),
                           preflight=preflight, packages=len(packages), scopePath=scope_path, oraclePath=oracle_path,
                           work=work, profile=navigation_profile(spec))


def in_story_order(bound):
    return {name: bound[name] for name in PROFILES if name in bound}


def bind_profiles(args, prepared, repository, work, system):
    bound, blocked = {}, {}
    for index, (scope_path, oracle_path) in enumerate(zip(args.scope, args.oracle, strict=True)):
        try:
            profile = bind_profile(args, prepared, repository, scope_path.resolve(strict=True),
                                   oracle_path.resolve(strict=True), work / f"profile-{index}", system["target"])
        except (OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError) as error:
            blocked[str(scope_path)] = {"reason": scale.error_text(error)}
            continue
        if profile.name in bound:
            raise ValueError(f"the profile {profile.name} was supplied twice")
        bound[profile.name] = profile
    for name in PROFILES:
        if name not in bound:
            blocked.setdefault(name, {"reason": "not supplied or not bound", "remedy": remedy(name)})
    bound = in_story_order(bound)
    rows = {name: {"analysisTarget": profile.spec["target"], "tags": profile.spec["tags"], "cgo": profile.spec["cgo"],
                   "frontend": profile.frontend, "compiler": profile.spec.get("compiler"),
                   "mode": "host-target analysis" if profile.spec["target"] == system["target"]
                   else "cross-target analysis", "execution": "none", "nativePreflight": profile.preflight,
                   "nestedModules": profile.nestedModules,
                   "packages": profile.packages, "selectedGoFiles": len(profile.files), "goVersion": profile.version,
                   "refusals": sorted(query["id"] for query in profile.refusals),
                   "scopeSHA256": scale.digest(profile.scopePath), "oracleSHA256": scale.digest(profile.oraclePath)}
            for name, profile in bound.items()}
    cell = {"status": "BLOCKED" if blocked else "PASS",
            "reason": "; ".join(f"{name}: {row['reason']}" for name, row in blocked.items()) or None,
            "evidence": {"host": system, "profiles": rows, "blocked": blocked}}
    return bound, cell


def module_caches(bound):
    caches = {name: profile.ownCache for name, profile in bound.items()}
    caches.update(shared=next(iter(bound.values())).cache)
    return caches


def verified_source(prepared, repository):
    source = json.loads((prepared / "source.json").read_text(encoding="utf-8"))
    if source.get("corpus") != CORPUS or source.get("revision") != REVISION:
        raise Blocked("the prepared source is not the pinned go-ethereum revision")
    git_env = git_environment()
    oracle.verify_prepared_checkout(repository, source, git_env)
    return git_env


# Oracle diagnostics.


def checked_env(profile):
    return prometheus.tagged_env(profile.env, profile.spec["tags"])


def oracle_clean_states(args, root, bound):
    """gopls check on the clean wrapper files of each cgo profile.

    The check prints nothing for a clean file and names the file in every diagnostic, so output that names the
    file sets marker. Any other output naming it can only block the clean comparison, never pass it.
    """
    return {name: {relative: native_check(args, root, checked_env(bound[name]), relative, relative)
                   for relative in CLEAN_FILES}
            for name in CGO_PROFILES if name in bound}


def oracle_wrapper_states(args, root, edited, bystander):
    """Capture private gopls diagnostics for the type error after the imports of crypto/recover_cgo.go."""
    baseline = guard.snapshot_checkout(root)["sha256"]
    path = root / WRAPPER_FILE
    original, _ = insert_line(path, IMPORTS_END, EDIT_LINE)
    try:
        states = {"edited": native_check(args, root, checked_env(edited), WRAPPER_FILE, UNDEFINED),
                  "bystander": native_check(args, root, checked_env(bystander), BYSTANDER_FILE, UNDEFINED)}
    finally:
        path.write_bytes(original)
    states["restored"] = native_check(args, root, checked_env(edited), WRAPPER_FILE, UNDEFINED)
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the oracle edit did not restore the wrapper worktree")
    if not states["edited"]["marker"] or states["bystander"]["marker"] or states["restored"]["marker"]:
        raise Blocked("private gopls does not separate the cgo wrapper type error from the pure-go build")
    return states


def oracle_header_states(args, root, profile, work):
    """Capture private gopls diagnostics for the header error, each state with its own empty build cache."""
    baseline = guard.snapshot_checkout(root)["sha256"]

    def checked(state):
        return native_check(args, root, dict(checked_env(profile), GOCACHE=str(work / f"header-oracle-{state}")),
                            SECP_FILE, HEADER_MARKER)

    states = {"before": checked("before")}
    original = append_line(root / HEADER, HEADER_LINE)
    try:
        states["changed"] = checked("changed")
    finally:
        (root / HEADER).write_bytes(original)
    states["restored"] = checked("restored")
    if guard.snapshot_checkout(root)["sha256"] != baseline:
        raise Blocked("the oracle header change did not restore the header worktree")
    if states["before"]["marker"] or not states["changed"]["marker"] or states["restored"]["marker"]:
        raise Blocked(f"private gopls does not report the {HEADER} error with a fresh build cache")
    return states


class Story(prometheus.Story):
    """One daemon serving pure-go through the index and both cgo profiles through hybrid routing."""

    def check_engine(self, lifetime, phase):
        try:
            navigation.require_engine_command(self.daemon.args)
            status = scale_request_path.control(self.args, self.directory, self.env, "status")
            check = navigation.verify_engine_session(status, navigation.process_tree(self.daemon.pid))
            if check["candidateSHA256"] != self.args.candidate_sha256:
                raise ValueError("the running engine differs from the standalone archive")
        except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
            raise navigation.CandidateFailure(f"lifetime {lifetime} {phase}: {error}") from error
        self.result.setdefault("engineChecks", []).append(dict(check, lifetime=lifetime, phase=phase))

    @contextmanager
    def service(self, number):
        with super().service(number) as owner:
            if self.args.engine:
                self.check_engine(number, "start")
            yield owner
            if self.args.engine:
                self.check_engine(number, "finish")

    # Views and clients.

    def view(self, checkout, registered, profile=None, tags=None, frontend=None):
        """A view asked through frontend, by default the profile's primary one; only primary views are isolated."""
        source = self.bound[registered] if profile is None else profile
        view = super().view(checkout, registered, profile, tags)
        view.frontend = frontend or source.frontend
        view.primary = view.frontend == source.frontend
        if not view.primary:
            view.label = f"{view.label}/{view.frontend}"
        return view

    def launched(self, view, frontend=None):
        return super().launched(view, frontend or view.frontend)

    def read(self, view, trace, queries=None, peer=None):
        """Ask through the view's frontend; a refused native-workspace query keeps its typed code."""
        peer = self.clients[view.label].peer if peer is None else peer
        try:
            return navigation.mcp_answers(peer, view.profile, view.frontend, view.scope, view.files, view.root,
                                          view.queries if queries is None else queries, trace,
                                          navigation.fallback_engine(self.args.engine))
        except ValueError as error:
            code = native_failure(error)
            if code is None:
                raise
            raise scale.RPCError("tools/call", None, {"code": code}) from error

    def remember(self, view, context):
        # A secondary frontend shares the context of the primary view of the same checkout and profile.
        if view.primary:
            super().remember(view, context)

    def ask_once(self, view):
        """Attach one client, record its first complete pass and close it; the answers are judged by the caller."""
        deadline = time.monotonic() + self.args.timeout
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            client = trace.call("attach", self.open_client, view, deadline)
            self.keep(view, client)
            try:
                answers, context, retried = self.ready_read(view, trace, deadline)
            finally:
                self.close_client(view.label)
        return {"answers": answers, "context": context, "readRetries": retried, "attachRetries": client.retries,
                "runtime": trace.record()}

    def lsp_answers(self, view):
        """Ask every query of a view through the candidate's editor connection."""
        deadline = time.monotonic() + self.args.timeout
        command = [self.args.broker, "lsp", "--root", view.root, "--runtime-dir", self.directory, "--profile",
                   view.registered]
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            with scale.process(command, self.env, view.root, f"geth-lsp-{view.registered}", None) as proc:
                peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), self.args.timeout, lsp=True)
                trace.call("initialize", peer.initialize, view.root)
                answers = {query["id"]: navigation.query(peer, view.root, query, view.scope, view.files, trace)
                           for query in view.queries}
                tailscale.in_time(deadline, f"{view.label} answered")
                peer.close()
        return {"answers": answers, "runtime": trace.record()}

    def hybrid_catalog(self, view):
        """List the tools of a hybrid client and check them against the admitted catalog for this profile."""
        deadline, retries = time.monotonic() + self.args.timeout, []
        while True:
            try:
                with self.launched(view, "hybrid") as peer:
                    listed = peer.call("tools/list", {})
                break
            except (scale.RPCError, tailscale.LauncherExit) as error:
                code = tailscale.attach_code(error)
                if code not in tailscale.ATTACH_RETRY or time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(f"the {view.label} hybrid attach was refused: {code}") from error
                retries.append(code)
                time.sleep(.5)
        names = sorted(tool.get("name") for tool in listed.get("tools") or () if isinstance(tool, dict))
        try:
            navigation.verify_mcp_catalog(listed, view.profile, "hybrid")
            problem = None
        except (ValueError, guard.EvidenceError) as error:
            problem = str(error)[:300]
        return {"tools": names, "batch": "goplsd_index_batch" in names, "problem": problem, "retries": retries}

    def diagnose(self, checkout, registered, relative, marker, frontend="hybrid"):
        """Native diagnostics of one file, as in prometheus, with the error lines go_diagnostics reports for it."""
        root = self.root(checkout)
        deadline, retries = time.monotonic() + self.args.timeout, []
        selection = ["--root", root, *(["--hybrid"] if frontend == "hybrid" else []), "--profile", registered]
        while True:
            agent = overlays.Agent(self.args, self.directory, self.env, root, selection)
            try:
                refused = agent.open()
            except BaseException:
                agent.close()
                raise
            if refused is None:
                break
            agent.close()
            if refused not in tailscale.ATTACH_RETRY or time.monotonic() >= deadline:
                raise navigation.CandidateFailure(
                    f"the {checkout}/{registered} {frontend} attach was refused: {refused}")
            retries.append(refused)
            time.sleep(.5)
        try:
            while True:
                (kind, code, result), closed = agent.tool("go_diagnostics", {"files": [str(root / relative)]})
                if kind == "ok":
                    tailscale.in_time(deadline, f"native diagnostics for {checkout}/{registered} arrived")
                    break
                if closed or code != "not_ready" or time.monotonic() >= deadline:
                    raise navigation.CandidateFailure(
                        f"native diagnostics for {checkout}/{registered} ended with {kind} {code!r}")
                retries.append(code)
                time.sleep(.5)
        finally:
            agent.close()
        text = tailscale.diagnostic_text(result)
        if not text:
            raise navigation.CandidateFailure(f"native diagnostics for {checkout}/{registered} returned no text")
        return {"file": relative, "profile": registered, "checkout": checkout, "frontend": frontend,
                "marker": marker in text,
                "errors": [line.replace(str(root), "<checkout>") for line in error_lines(text, root / relative)],
                "retries": retries, "textSHA256": hashlib.sha256(text.encode()).hexdigest(),
                "excerpt": text.replace(str(root), "<checkout>")[:600]}

    def observed_diagnostics(self, checkout, registered, relative, marker):
        """Native diagnostics that the caller records, with a refusal recorded instead of raised."""
        try:
            return self.diagnose(checkout, registered, relative, marker)
        except navigation.CandidateFailure as error:
            return {"error": str(error)[:300]}

    def observed_answers(self, view):
        """One new client's answers, recorded as matching or not; a refusal is recorded with its code."""
        try:
            row = self.ask_once(view)
        except (scale.RPCError, ValueError, EOFError, OSError) as error:
            return {"kind": "error", "code": tailscale.failure_code(error), "message": str(error)[:300]}
        return {"kind": "ok", "matches": row["answers"] == view.expected, "context": row["context"]["identity"]}

    def reload(self, view):
        """The frozen explicit reload: drop the view's client and close its context with `goplsd context close`."""
        self.close_client(view.label)
        listed = self.control("context", "list")
        ids = sorted({row["contextId"] for row in listed
                      if Path(row["root"]).resolve() == view.root.resolve() and row["profile"] == view.registered})
        if len(ids) != 1:
            raise navigation.CandidateFailure(f"context list shows {len(ids)} contexts for {view.label}")
        started = time.monotonic()
        closed = self.control("context", "close", "--id", ids[0])
        return {"contextId": ids[0], "navigationContextId": (self.contexts.get(view.label) or {}).get("contextId"),
                "closeMs": (time.monotonic() - started) * 1000, "closed": closed}

    # Registration.

    def registration(self, missing=False):
        """Every bound profile; missing adds native-cgo once more with a C compiler that does not exist."""
        go = self.args.go
        registered = {name: settings(profile.spec, go, profile.cache) for name, profile in self.bound.items()}
        if missing:
            base = self.bound[CGO]
            registered[MISSING_PROFILE] = missing_compiler_settings(settings(base.spec, go, base.cache))
        first = next(iter(self.bound))
        return {"root": str(self.repository), "discovery": "git", "directoryFilters": [], "defaultProfile": first,
                "profiles": registered}

    def counters(self):
        return tailscale.store_counters(scale_indexed_mcp.service_state(self.args, self.directory, self.env))

    def unchanged(self, checkout, baseline, what):
        if guard.snapshot_checkout(self.trees[checkout])["sha256"] != baseline:
            raise navigation.CandidateFailure(f"{what} left the {checkout} worktree changed")

    def alternate_batches(self, labels, batches=prometheus.ALTERNATING_BATCHES):
        """Ask each open client's complete query set in turn, rotating the order each round.

        An indexed client sends strict batches; a hybrid native client has no
        batch tool and asks every query. A generation may advance; the context
        and the profile key a view attached to may not.
        """
        order = []
        rounds = math.ceil(batches / len(labels))
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            for number in range(rounds):
                shift = number % len(labels)
                for label in labels[shift:] + labels[:shift]:
                    view = self.views[label]
                    peer = self.clients[label].peer
                    if view.frontend == "indexed":
                        if label not in self.batch_limits:
                            self.batch_limits[label] = tailscale.edits.batch_limit(peer, view.profile, trace)
                        answers, context = navigation.indexed_batches(peer, view.profile, view.scope, view.files,
                                                                      view.root, view.queries, trace,
                                                                      self.batch_limits[label])
                    else:
                        answers, context = self.read(view, trace)
                    if answers != view.expected:
                        raise navigation.CandidateFailure(
                            f"{label} answered another identity's result in round {number}")
                    attached = self.contexts[label]
                    if (context["profileKey"] != attached["profileKey"]
                            or context["identity"]["contextId"] != attached["contextId"]):
                        raise navigation.CandidateFailure(
                            f"{label} answered from another context or profile key in round {number}")
                    order.append({"round": number, "label": label, "frontend": view.frontend,
                                  "generation": context["identity"]["generation"]})
        return {"rounds": rounds, "batches": order, "runtime": trace.record()}

    # Cells.

    def concurrent(self):
        """Attach every profile to the prepared checkout through its primary frontend, time it, then alternate."""
        rows = {}
        for name, profile in self.bound.items():
            view = self.view(REPOSITORY, name)
            deadline = time.monotonic() + self.args.timeout
            with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
                client = trace.call("attach", self.open_client, view, deadline)
                self.keep(view, client)
                answers, context, retried = self.ready_read(view, trace, deadline)
                if answers != view.expected:
                    raise navigation.CandidateFailure(f"{view.label} differs from its independent oracle")
                navigation.repeat_navigation(self.args.warm_repeats, trace, (answers, context),
                                             lambda view=view, trace=trace: self.read(view, trace))
            recorded = trace.record()
            self.remember(view, context)
            rows[name] = {"answers": answers, "context": context, "runtime": recorded, "frontend": view.frontend,
                          "tags": profile.spec["tags"], "cgo": profile.spec["cgo"], "attachRetries": client.retries,
                          "readRetries": retried,
                          "metrics": tailscale.metrics_row(recorded, answers, self.args.warm_repeats),
                          "probes": {"accepted": sum(len(operations) for operations in answers.values()),
                                     "refused": 0, "fallbacks": 0}}
            self.doctor[name] = self.doctor_row(name)
        alternation = self.alternate_batches([f"{REPOSITORY}/{name}" for name in self.bound])
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        missing = self.missing(*PROFILES)
        return {"status": "BLOCKED" if missing else "PASS",
                "reason": "no prepared profile for " + ", ".join(missing) if missing else None,
                "evidence": {"profiles": rows, "alternation": alternation, "contexts": dict(self.contexts),
                             "execution": "source analysis only"}}

    def pure_go(self):
        """pure-go through strict indexed mode, hybrid navigation and goplsd lsp: one oracle, recover_nocgo.go."""
        self.require(INDEXED)
        profile = self.bound[INDEXED]
        indexed = self.cells["concurrent"]["evidence"]["profiles"][INDEXED]
        hybrid = self.ask_once(self.view(REPOSITORY, INDEXED, frontend="hybrid"))
        native = self.lsp_answers(self.view(REPOSITORY, INDEXED, frontend="lsp"))
        observed = {"indexed": {"answers": indexed["answers"], "engine": indexed["context"]["engine"]},
                    "hybrid": {"answers": hybrid["answers"], "engine": hybrid["context"]["engine"]},
                    # goplsd lsp reports no engine; it is the native route by construction.
                    "native": {"answers": native["answers"], "engine": None}}
        engines = {"indexed": route_engine(profile.routes["indexed"]), "hybrid": route_engine(profile.routes["hybrid"]),
                   "native": None}
        wanted = expected_recipe(INDEXED)["definitionFiles"]
        status, reason = routes_verdict(INDEXED, observed, profile.expected, wanted, engines)
        return {"status": status, "reason": reason, "evidence": {
            "definitions": {route: {query: definition_file(row["answers"], query) for query in wanted}
                            for route, row in observed.items()},
            "engines": {"expected": engines, "observed": {route: row["engine"] for route, row in observed.items()}},
            "hybrid": {key: hybrid[key] for key in ("context", "readRetries", "attachRetries", "runtime")},
            "native": {"frontend": "goplsd lsp", "runtime": native["runtime"]}}}

    def native_cgo(self):
        """Both cgo profiles through hybrid native routing: oracle answers, scope, refusals and clean diagnostics."""
        concurrent = self.cells["concurrent"]["evidence"]["profiles"]
        rows = {}
        for name in CGO_PROFILES:
            if name not in self.bound:
                continue
            profile = self.bound[name]
            view = self.view(REPOSITORY, name)
            if view.label not in self.clients:
                self.reconnect(view)
            peer = self.clients[view.label].peer
            refusals = {query["id"]: self.settled(lambda query=query: self.classify(peer, view, query, "goplsd_"))
                        for query in profile.refusals}
            diagnostics = {relative: self.diagnose(REPOSITORY, name, relative, UNDEFINED) for relative in CLEAN_FILES}
            rows[name] = {"oracle": profile.expected, "answers": concurrent[name]["answers"],
                          "context": concurrent[name]["context"], "wanted": expected_recipe(name)["definitionFiles"],
                          "engine": route_engine(profile.routes["hybrid"]), "codes": hybrid_codes(profile.routes),
                          "refusals": refusals, "diagnostics": diagnostics,
                          "oracleDiagnostics": (self.extras.get("cleanOracle") or {}).get(name)}
        if not rows:
            raise Blocked("needs a prepared cgo profile")
        status, reason = native_cgo_verdict(rows)
        return {"status": status, "reason": reason, "evidence": {"profiles": {
            name: {key: value for key, value in row.items() if key not in ("oracle", "answers")}
            | {"definitions": {query: definition_file(row["answers"], query) for query in row["wanted"]}}
            for name, row in rows.items()}}}

    def indexed_refusal(self):
        """Strict indexed mode refuses the cgo profiles; hybrid catalogs offer index batches only to pure-go."""
        rows = {}
        for name, profile in self.bound.items():
            catalog = self.hybrid_catalog(self.view(REPOSITORY, name))
            if name == INDEXED:
                rows[name] = {"catalog": catalog}
                continue
            view = self.view(REPOSITORY, name, frontend="indexed")
            query = next(query for query in profile.queries if query["id"] == RECOVER_QUERIES[0])
            rows[name] = {"indexed": self.settled(lambda view=view, query=query: self.attach_refusal(view, query)),
                          "code": admission_code(profile.routes), "catalog": catalog}
        status, reason = indexed_refusal_verdict(rows)
        return {"status": status, "reason": reason, "evidence": {"profiles": rows}}

    def ckzg(self):
        """Ask pure-go and native-cgo-ckzg for the KZG wrapper at the same time, round after round."""
        self.require(INDEXED, CKZG)
        views = [self.view(REPOSITORY, INDEXED), self.view(REPOSITORY, CKZG)]
        for view in views:
            if view.label not in self.clients:
                self.reconnect(view)
        rounds = {view.registered: [] for view in views}
        barrier, failures = threading.Barrier(len(views)), []
        with runtime.Trace() as trace, trace.own(self.daemon.pid, "broker"):
            def ask(view):
                queries = [query for query in view.queries if query["id"] == KZG_QUERY]
                try:
                    for number in range(CKZG_ROUNDS):
                        barrier.wait(timeout=self.args.timeout)
                        answers, context = self.read(view, trace, queries=queries)
                        rounds[view.registered].append({"round": number, "answer": answers[KZG_QUERY],
                                                        "identity": context["identity"]})
                except threading.BrokenBarrierError as error:
                    failures.append((1, error))
                except BaseException as error:  # Raised again in the calling thread.
                    failures.append((0, error))
                    barrier.abort()

            workers = [threading.Thread(target=ask, args=(view,)) for view in views]
            for worker in workers:
                worker.start()
            for worker in workers:
                worker.join()
        if failures:
            raise min(failures, key=lambda failure: failure[0])[1]
        observed = {view.registered: {"oracle": view.expected[KZG_QUERY],
                                      "rounds": [row["answer"] for row in rounds[view.registered]]} for view in views}
        wanted = {name: expected_recipe(name)["definitionFiles"][KZG_QUERY] for name in observed}
        status, reason = ckzg_verdict(observed, wanted)
        return {"status": status, "reason": reason, "evidence": {
            "rounds": rounds, "definitions": {name: definition_file({KZG_QUERY: row["oracle"]}, KZG_QUERY)
                                              for name, row in observed.items()},
            "runtime": trace.record()}}

    def worktrees(self):
        rows = {}
        for checkout, name in WORKTREE_CONTEXTS:
            if name not in self.bound:
                continue
            view = self.view(checkout, name)
            rows[view.label] = self.reconnect(view)
        alternation = self.alternate_batches(list(self.clients))
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        missing = sorted({name for _, name in WORKTREE_CONTEXTS} - set(self.bound))
        return {"status": "BLOCKED" if missing else "PASS",
                "reason": "no prepared profile for " + ", ".join(missing) if missing else None,
                "evidence": {"contexts": rows, "alternation": alternation, "isolation": dict(self.contexts)}}

    def wrapper_edit(self):
        """A type error at the cgo wrapper boundary fails only native-cgo in that worktree, natively."""
        self.require(CGO, INDEXED)
        states = self.extras.get("wrapperOracle")
        if states is None:
            raise Blocked(self.extras.get("wrapperOracleReason") or "no oracle diagnostics for the wrapper type error")
        root = self.trees[WRAPPER_WORKTREE]
        edited = self.view(WRAPPER_WORKTREE, CGO)
        bystanders = [self.view(WRAPPER_WORKTREE, INDEXED), self.view(REPOSITORY, CGO)]
        indexed = self.view(WRAPPER_WORKTREE, CGO, frontend="indexed")
        query = next(query for query in edited.queries if query["id"] == RECOVER_QUERIES[0])
        _, line = tailscale.edit_point((root / WRAPPER_FILE).read_bytes(), IMPORTS_END, EDIT_LINE, WRAPPER_FILE)
        moved = tailscale.shift_answers(edited.expected, WRAPPER_FILE, line)
        if moved == edited.expected:
            raise Blocked("the wrapper edit moves no frozen answer")
        before = {view.label: self.await_answers(view, view.expected)["context"]["identity"]
                  for view in (edited, *bystanders)}
        baseline = guard.snapshot_checkout(root)["sha256"]
        original, _ = insert_line(root / WRAPPER_FILE, IMPORTS_END, EDIT_LINE)
        try:
            # Native operations reconcile saved files before dispatch (docs/runtime.md:557-567), so the first
            # answer after the write must follow it from a successor generation of the same context.
            following = self.await_answers(edited, moved, successor=before[edited.label])
            unaffected = {view.label: self.await_answers(view, view.expected, same_context=before[view.label])
                          for view in bystanders}
            refusal = self.settled(lambda: self.attach_refusal(indexed, query))
            diagnostics = {"edited": self.diagnose(WRAPPER_WORKTREE, CGO, WRAPPER_FILE, UNDEFINED),
                           "bystander": self.diagnose(WRAPPER_WORKTREE, INDEXED, BYSTANDER_FILE, UNDEFINED),
                           "otherCheckout": self.diagnose(REPOSITORY, CGO, WRAPPER_FILE, UNDEFINED)}
            before_repair = self.quiet()
        finally:
            (root / WRAPPER_FILE).write_bytes(original)
            repaired_at = time.monotonic()
        repair = self.attach_answers(edited, since=repaired_at, keep=False)
        resident = self.existing(edited)
        status, reason = retired_verdict(resident)
        if status != "PASS":
            raise navigation.CandidateFailure(f"after the repair: {reason}")
        self.reconnect(edited)
        diagnostics["restored"] = self.diagnose(WRAPPER_WORKTREE, CGO, WRAPPER_FILE, UNDEFINED)
        self.unchanged(WRAPPER_WORKTREE, baseline, "the wrapper type error")
        status, reason = wrapper_verdict(diagnostics, states, refusal, admission_code(self.bound[CGO].routes))
        return {"status": status, "reason": reason,
                "evidence": {"insertedLine": line, "edited": following, "bystanders": unaffected,
                             "indexedRefusal": refusal, "diagnostics": diagnostics, "oracle": states,
                             "resident": resident, "beforeRepair": before_repair, "repair": repair,
                             "recoveryMs": repair["elapsedMs"]}}

    def header_probe(self, view):
        return {"diagnostics": self.observed_diagnostics(HEADER_WORKTREE, view.registered, SECP_FILE, HEADER_MARKER),
                "answers": self.observed_answers(view)}

    def header_change(self):
        """Change ext.h in a disposable worktree; record native refresh and judge only the frozen reload."""
        self.require(CGO)
        states = self.extras.get("headerOracle")
        if states is None:
            raise Blocked(self.extras.get("headerOracleReason") or "no oracle diagnostics for the header change")
        root = self.trees[HEADER_WORKTREE]
        view = self.view(HEADER_WORKTREE, CGO)
        baseline = guard.snapshot_checkout(root)["sha256"]
        rows = {"before": {"answers": self.reconnect(view),
                           "diagnostics": self.diagnose(HEADER_WORKTREE, CGO, SECP_FILE, HEADER_MARKER)}}
        original = append_line(root / HEADER, HEADER_LINE)
        try:
            rows["changedWithoutReload"] = self.header_probe(view)
            reload = self.reload(view)
            rows["changedAfterReload"] = dict(self.header_probe(view), reload=reload)
        finally:
            (root / HEADER).write_bytes(original)
            restored_at = time.monotonic()
        rows["restoredWithoutReload"] = self.header_probe(view)
        reload = self.reload(view)
        rows["restoredAfterReload"] = {"reload": reload, "answers": self.reconnect(view, since=restored_at),
                                       "diagnostics": self.observed_diagnostics(HEADER_WORKTREE, CGO, SECP_FILE,
                                                                                HEADER_MARKER)}
        self.unchanged(HEADER_WORKTREE, baseline, "the header change")
        status, reason = header_verdict(rows, states)
        return {"status": status, "reason": reason,
                "evidence": {"header": self.extras.get("header"), "change": HEADER_LINE.decode(),
                             "expectation": HEADER_EXPECTATION, "observed": rows, "oracle": states,
                             "freshWithoutReload": rows["changedWithoutReload"]["diagnostics"].get("marker"),
                             "restoreToAnswerMs": rows["restoredAfterReload"]["answers"]["elapsedMs"]}}

    def missing_compiler(self):
        """Register native-cgo with a C compiler that does not exist; setup must fail explicitly."""
        self.require(CGO)
        row = {"compiler": MISSING_CC, "compilerExists": Path(MISSING_CC).exists(), "prediction": MISSING_PREDICTION}
        if row["compilerExists"] or not Path(MISSING_CC).is_absolute():
            raise Blocked(f"the missing compiler path {MISSING_CC} exists on this host")
        registered = False
        try:
            try:
                row["registration"] = self.update_project("project-missing-compiler.json", missing=True)
                registered = True
            except subprocess.CalledProcessError as error:
                row.update(stage="registration", outcome="REFUSED", errorCode=control_code(error),
                           message=(error.output or "")[:300])
            else:
                view = self.view(REPOSITORY, MISSING_PROFILE, profile=self.bound[CGO])
                queries = {query["id"]: query for query in self.bound[CGO].queries}
                row["probes"] = {name: self.settled(lambda query=queries[name]: self.hybrid_refusal(view, query))
                                 for name in MISSING_PROBES}
                if any(probe.get("outcome") != "REFUSED" for probe in row["probes"].values()):
                    # Whether the admitted context reports the compiler at all; recorded, not judged.
                    row["diagnostics"] = self.observed_diagnostics(REPOSITORY, MISSING_PROFILE, SECP_FILE,
                                                                   MISSING_MARKER)
        finally:
            if registered:
                row["restore"] = self.update_project("project-restored.json")
        retained = self.reconnect(self.view(REPOSITORY, CGO))
        status, reason = missing_compiler_verdict(row)
        return {"status": status, "reason": reason,
                "evidence": {"observed": row, "codes": list(MISSING_CODES), "retained": retained}}

    def restart(self, saved):
        """After a cache-preserving restart pure-go restores its artifacts and every profile answers its oracle."""
        rows = {}
        before = self.counters()
        for name in self.bound:
            view = self.view(REPOSITORY, name)
            observed = self.reconnect(view)
            observed["metrics"] = runtime.metrics(observed["runtime"], view.expected)
            after = self.counters()
            observed["store"] = {key: after[key] - before[key] for key in tailscale.STORE_COUNTERS}
            # The store holds indexed artifacts only; a native view must not touch it at all.
            if observed["store"]["storeErrors"] or view.frontend == "indexed" and observed["store"]["typeChecks"]:
                raise navigation.CandidateFailure(
                    f"after the restart {view.label} did not answer from restored artifacts: {observed['store']}")
            rows[view.label], before = observed, after
        if INDEXED in self.bound and before["storeHits"] <= 0:
            raise navigation.CandidateFailure(f"the cache-preserving restart did not restore clean artifacts: {before}")
        problem = isolation_problem(self.contexts)
        if problem:
            raise navigation.CandidateFailure(problem)
        missing = self.missing(*PROFILES)
        return {"status": "BLOCKED" if missing else "PASS",
                "reason": "no prepared profile for " + ", ".join(missing) if missing else None,
                "evidence": {"saved": saved, "store": before, "contexts": rows}}

    def run(self):
        with restart.owned_runtime() as directory:
            self.directory = directory
            self.result["serviceEnvironment"] = {key: self.env.get(key) for key in ("GOTOOLCHAIN", "GOPROXY", "GOSUMDB",
                                                                                      "GOFLAGS")}
            with self.service(1) as owner:
                self.phase("concurrent", self.register, record=False)
                self.phase("concurrent", self.concurrent)
                self.phase("pureGo", self.pure_go)
                self.phase("nativeCgo", self.native_cgo)
                self.phase("indexedRefusal", self.indexed_refusal)
                self.phase("ckzg", self.ckzg)
                self.phase("worktrees", self.worktrees)
                self.phase("wrapperEdit", self.wrapper_edit)
                self.phase("headerChange", self.header_change)
                self.phase("missingCompiler", self.missing_compiler)
                self.close_clients()
                saved = self.phase("restart", lambda: tailscale.drained_store(
                    scale_indexed_mcp.wait_for_saves(self.args, directory, self.env)), record=False)
            self.result["lifetimes"] = {"first": owner.record()}
            if self.cells.get("restart", {}).get("status") == "BLOCKED":
                return
            with self.service(2) as owner:
                self.phase("restart", lambda: self.restart(saved))
            self.result["lifetimes"]["second"] = owner.record()


def control_code(error):
    """The typed code of a refused control command, read from its JSON reply."""
    try:
        reply = json.loads(error.output or "")
    except (TypeError, ValueError):
        return tailscale.stderr_code(str(error.output or ""))
    failure = reply.get("error") if isinstance(reply, dict) else None
    return failure.get("code") if isinstance(failure, dict) else None


def run(args, work, result):
    cells = result["cells"]
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    try:
        result["system"] = dict(runtime.observed_system(args.go, repository), goVersion=scale.run(args.go, "version"))
    except (AttributeError, ImportError, OSError, ValueError, subprocess.SubprocessError) as error:
        result["system"] = {"error": scale.failure_reason(error)}
    recipes = check_catalog()
    git_env = verified_source(prepared, repository)
    system = result["system"]
    if "error" in system:
        raise Blocked(f"the host identity could not be recorded: {system['error']}")
    bound, sdk, story = {}, None, None
    cleanup = result.setdefault("worktreeCleanup", [])
    try:
        with ExitStack() as stack:
            upstream = stack.enter_context(guard.read_only_checkout(repository))
            result["checkouts"] = {"repository": upstream}
            result["stage"] = "profiles"
            bound, cells["profiles"] = bind_profiles(args, prepared, repository, work, system)
            if not bound:
                raise Blocked("no prepared go-ethereum profile passed its offline preflight; " + remedy(INDEXED))
            problem = prometheus.warm_samples_problem(bound, args.warm_repeats, BUDGETED_PROFILES)
            if problem:
                raise Blocked(problem)
            if {profile.record["checkouts"]["source"]["afterSHA256"] for profile in bound.values()} \
                    != {upstream["beforeSHA256"]}:
                raise Blocked("source bytes do not match the independent oracles")
            result["stage"] = "shared module cache"
            shared, result["moduleCache"] = hugo.share_module_cache(args, bound, repository, work)
            sdk = {"resolved": {"path": str(args.go), "sha256": scale.digest(args.go),
                                "version": next(iter(bound.values())).version,
                                "goVersionOutput": scale.run(args.go, "version")},
                   "label": "standard Go SDK pinned by the campaign profiles",
                   "profileVersions": {name: profile.version for name, profile in bound.items()},
                   "pinnedVersions": {name: recipes[name]["sdk"] for name in bound},
                   "toolchainModules": {"before": {name: tailscale.toolchain_modules(cache)
                                                   for name, cache in module_caches(bound).items()}}}
            result["stage"] = "worktrees"
            base = prometheus.base_commit(repository, REVISION, git_env, args.timeout)
            names = sorted({checkout for checkout, name in WORKTREE_CONTEXTS if name in bound})
            trees = stack.enter_context(tailscale.worktrees(repository, base, names, work / "trees", git_env,
                                                            args.timeout, cleanup))
            for name, root in trees.items():
                if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                    raise Blocked(f"the {name} worktree differs from the checkout the oracles saw")
            result["checkouts"]["base"] = base
            extras = {}
            result["stage"] = "oracle diagnostics"
            try:
                extras["header"] = header_layout(repository)
            except (OSError, ValueError) as error:
                extras["headerOracleReason"] = str(error)
            if WRAPPER_WORKTREE in trees:
                try:
                    extras["cleanOracle"] = oracle_clean_states(args, trees[WRAPPER_WORKTREE], bound)
                except (OSError, ValueError, subprocess.SubprocessError) as error:
                    extras["cleanOracleReason"] = scale.error_text(error)
                if {CGO, INDEXED} <= bound.keys():
                    try:
                        extras["wrapperOracle"] = oracle_wrapper_states(args, trees[WRAPPER_WORKTREE], bound[CGO],
                                                                        bound[INDEXED])
                    except (OSError, ValueError, subprocess.SubprocessError) as error:
                        extras["wrapperOracleReason"] = scale.error_text(error)
            if HEADER_WORKTREE in trees and "header" in extras:
                try:
                    extras["headerOracle"] = oracle_header_states(args, trees[HEADER_WORKTREE], bound[CGO], work)
                except (OSError, ValueError, subprocess.SubprocessError) as error:
                    extras["headerOracleReason"] = scale.error_text(error)
            result["preAgent"] = dict(extras)
            result["stage"] = "pre-product checks"
            if guard.snapshot_checkout(repository)["sha256"] != upstream["beforeSHA256"]:
                raise Blocked("preflight or an oracle changed the prepared checkout")
            for name, root in trees.items():
                if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                    raise Blocked(f"the oracle diagnostics left the {name} worktree changed")
            cached = tailscale.cache_state(shared)
            story = Story(args, work, repository, trees, bound, extras, result)
            try:
                with product_phase(result):
                    story.run()
            except navigation.CandidateFailure as error:
                result.update(reason=str(error), failedStage=result["stage"], productFailure=True)
            finally:
                result["checkouts"]["worktrees"] = {name: guard.snapshot_checkout(root)["sha256"]
                                                    for name, root in trees.items()}
                result["checkouts"]["moduleCacheChanges"] = tailscale.changed_files(cached,
                                                                                   tailscale.cache_state(shared))
    except guard.EvidenceError as error:
        cells["checkouts"] = evidence_failure(error, result)
    if sdk is not None:
        sdk["doctor"] = story.doctor if story else {}
        reduce_story(args, result, bound, sdk)


def reduce_story(args, result, bound, sdk):
    cells = result["cells"]
    if "checkouts" not in cells:
        cells["checkouts"] = tailscale.checkouts_verdict(result["checkouts"])
    sdk["toolchainModules"]["after"] = {name: tailscale.toolchain_modules(cache)
                                        for name, cache in module_caches(bound).items()}
    sdk["sdkSHA256After"] = scale.digest(args.go)
    sdk["serviceEnvironment"] = result.get("serviceEnvironment") or {}
    status, reason = tailscale.sdk_verdict(sdk)
    cells["sdk"] = {"status": status, "reason": reason, "evidence": sdk}
    concurrent = (cells.get("concurrent") or {}).get("evidence", {}).get("profiles", {})
    recoveries = {cell: (cells.get(cell) or {}).get("evidence") for cell in RECOVERY_CASES}
    worst, missing = worst_metrics(concurrent, recoveries)
    status, reason = performance_verdict(worst, args.budget, scale.digest(args.broker),
                                         datetime.fromisoformat(result["startedAt"]), missing)
    cells["performance"] = {"status": status, "reason": reason,
                            "evidence": {"measured": worst, "budget": args.budget} if worst else {}}
    result["probes"] = probe_counts(cells)


# Oracle-only calibration.


RECOVERY_NOTE = ("one resident private gopls serves native-cgo on the wrapper worktree while every profile's private "
                 "gopls stays loaded on the prepared checkout; it returns the frozen answers, is told about the type "
                 "error in crypto/recover_cgo.go through workspace/didChangeWatchedFiles and must publish it, the "
                 "sampled processes get the candidate's bounded quiet wait, and it is told about the restore the same "
                 "way; the time runs from the restore to the end of the first complete pass with every frozen answer")


def oracle_navigation(args, bound, repository, build, processes):
    """Time one private gopls per profile on the prepared checkout, each sampled with the earlier ones loaded."""
    rows, running = {}, {}
    for name in BUDGETED_PROFILES:
        profile = bound[name]
        with tailscale.sampled_oracles(running) as trace:
            client = processes.enter_context(hugo.oracle_client(args, profile, repository, build, trace))
            answers = client.ask(trace)
            if answers != profile.expected:
                raise Blocked(f"the {name} private gopls differs from its frozen oracle record")
            navigation.repeat_navigation(args.warm_repeats, trace, answers,
                                         lambda client=client, trace=trace: client.ask(trace))
        running[client.pid] = name
        recorded = trace.record()
        rows[name] = {"tags": profile.spec["tags"], "cgo": profile.spec["cgo"], "runningOracles": len(running),
                      "runtime": recorded, "metrics": tailscale.metrics_row(recorded, answers, args.warm_repeats)}
    return rows, running


def published_error(peer, path, line, deadline):
    """Read what the resident private gopls publishes until it reports the undefined name at line of path."""
    while True:
        try:
            message = peer.receive(deadline)
        except TimeoutError as error:
            raise Blocked("the resident private gopls did not publish the frozen wrapper type error") from error
        parameters = message.get("params") or {}
        if message.get("method") == "textDocument/publishDiagnostics" and oracle.location_path(parameters) == path:
            for item in parameters["diagnostics"]:
                if (item.get("severity") == 1 and item["range"]["start"]["line"] == line
                        and UNDEFINED in item["message"]):
                    return {key: item[key] for key in ("message", "range", "severity")}
        peer.observe(message)


def oracle_recoveries(args, profile, root, build, running):
    """The private gopls counterpart of the wrapperEdit recovery, timed as the product's repair is."""
    path = root / WRAPPER_FILE
    changed = {"changes": [{"uri": path.as_uri(), "type": tailscale.FILE_CHANGED}]}
    baseline = guard.snapshot_checkout(root)["sha256"]
    with ExitStack() as processes:
        with tailscale.sampled_oracles(running) as start:
            resident = processes.enter_context(hugo.oracle_client(args, profile, root, build, start))
        loaded = {**running, resident.pid: f"{profile.name} on the {WRAPPER_WORKTREE} worktree"}
        with tailscale.sampled_oracles(loaded) as trace:
            if resident.ask(trace) != profile.expected:
                raise Blocked("the resident private gopls differs from its frozen oracle record before the edit")
            original, inserted = insert_line(path, IMPORTS_END, EDIT_LINE)
            try:
                resident.peer.send(method="workspace/didChangeWatchedFiles", params=changed)
                deadline = time.monotonic() + args.timeout
                published = published_error(resident.peer, path, inserted, deadline)
                _, attempts = tailscale.resident_until(
                    resident, trace, lambda answers: answers != profile.expected, deadline,
                    "the resident private gopls kept the frozen answers during the type error")
                checked = native_check(args, root, dict(checked_env(profile), GOCACHE=str(build)), WRAPPER_FILE,
                                       UNDEFINED)
                if not checked["marker"]:
                    raise Blocked("gopls check did not confirm the frozen wrapper type error")
                edited = {"published": published, "answers": "differ from the frozen answers",
                          "rejectedPasses": attempts, "independentCheck": checked,
                          # The candidate waits the same way before its repair.
                          "beforeRestore": tailscale.quiet_wait(trace.tree.cpu_seconds) if trace.tree else None}
            finally:
                path.write_bytes(original)
                restored = time.monotonic_ns()
                deadline = time.monotonic() + args.timeout
            resident.peer.send(method="workspace/didChangeWatchedFiles", params=changed)
            answered, attempts = tailscale.resident_until(
                resident, trace, lambda answers: answers == profile.expected, deadline,
                "the resident private gopls did not return the frozen answers after the restore")
        if guard.snapshot_checkout(root)["sha256"] != baseline:
            raise Blocked("the oracle edit did not restore the wrapper worktree")
        row = {"edited": edited, "restoredAtMs": trace.millis(restored), "answeredAtMs": trace.millis(answered),
               "recoveryMs": (answered - restored) / 1e6, "rejectedPasses": attempts, "runningOracles": len(loaded),
               "runtime": trace.record()}
    return {"wrapperEdit": row}, {"loaded": sorted(loaded.values()), "runtime": start.record()}


def calibrated_values(samples):
    values, missing = worst_metrics(samples.get("navigation", {}), samples.get("recovery", {}))
    if missing:
        raise Blocked("the calibration did not measure " + ", ".join(missing))
    return values


def calibrate(args, work, result):
    prepared = args.prepared.resolve(strict=True)
    repository = (prepared / "repository").resolve(strict=True)
    result["system"] = dict(runtime.observed_system(args.go, repository), goVersion=scale.run(args.go, "version"))
    check_catalog()
    git_env = verified_source(prepared, repository)
    result["oracle"] = dict(navigation.native_tools(args.go, args.backend, args.manifest),
                            engine="independent private gopls", command="gopls serve")
    samples = result["samples"]
    with ExitStack() as stack:
        upstream = stack.enter_context(guard.read_only_checkout(repository))
        result["checkouts"] = {"repository": upstream}
        result["stage"] = "profiles"
        bound, cell = bind_profiles(args, prepared, repository, work, result["system"])
        result["profiles"] = {key: cell["evidence"][key] for key in ("profiles", "blocked")}
        if cell["status"] != "PASS":
            raise Blocked("the calibration needs every pinned profile: " + cell["reason"])
        problem = prometheus.warm_samples_problem(bound, args.warm_repeats, BUDGETED_PROFILES)
        if problem:
            raise Blocked(problem)
        if {profile.record["checkouts"]["source"]["afterSHA256"] for profile in bound.values()} \
                != {upstream["beforeSHA256"]}:
            raise Blocked("source bytes do not match the independent oracles")
        result["stage"] = "shared module cache"
        _, result["moduleCache"] = hugo.share_module_cache(args, bound, repository, work)
        for profile in bound.values():
            profile.repository = repository
        build = work / "calibration-build"
        result["cacheStates"] = {"module": "prepared, shared by every profile",
                                 "goBuild": "empty at the start, shared by every oracle process"}
        result["warmRepeats"] = args.warm_repeats
        result["loadBefore"] = tailscale.load_average()
        result["recoveryMethod"] = {"resident": CGO, "pollSeconds": tailscale.POLL_SECONDS, "note": RECOVERY_NOTE}
        with ExitStack() as oracles:
            result["stage"] = "navigation"
            samples["navigation"], running = oracle_navigation(args, bound, repository, build, oracles)
            result["stage"] = "worktrees"
            base = prometheus.base_commit(repository, REVISION, git_env, args.timeout)
            trees = stack.enter_context(tailscale.worktrees(repository, base, [WRAPPER_WORKTREE], work / "trees",
                                                            git_env, args.timeout,
                                                            result.setdefault("worktreeCleanup", [])))
            root = trees[WRAPPER_WORKTREE]
            if guard.snapshot_checkout(root)["sha256"] != upstream["beforeSHA256"]:
                raise Blocked(f"the {WRAPPER_WORKTREE} worktree differs from the checkout the oracles saw")
            result["stage"] = "recovery"
            samples["recovery"], samples["recoveryResident"] = oracle_recoveries(args, bound[CGO], root, build, running)
        result["loadAfter"] = tailscale.load_average()


def calibration_main(args):
    result = {"status": "BLOCKED", "stage": "preflight", "mode": "calibration",
              "scope": "independent private gopls calibration", "startedAt": datetime.now(timezone.utc).isoformat(),
              "samples": {}}
    try:
        if args.budget_output.exists() or not args.budget_output.parent.is_dir():
            raise Blocked("--budget-output must name a new file in an existing directory; "
                          "a frozen budget is never replaced")
        with bound_candidate(args, result) as work:
            calibrate(args, work, result)
        result["measured"] = calibrated_values(result["samples"])
        result.update(status="PASS", stage="complete")
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result["reason"] = scale.error_text(error)
    except Exception as error:  # A malformed reply must still leave a result file.
        result["reason"] = scale.failure_reason(error)
    result.setdefault("candidateSHA256", safe_digest(args.broker))
    profile_catalog = safe_entry_digest(profiles.PROFILES)
    query_catalog = safe_entry_digest(oracle.ACCEPTANCE_QUERIES)
    result.update(tool={"name": "acceptance_go_ethereum.py", "mode": "calibrate",
                        "driverSHA256": safe_digest(Path(__file__))},
                  corpus=CORPUS, sourceRevision=REVISION, profileCatalogSHA256=profile_catalog,
                  queryCatalogSHA256=query_catalog)
    if not tailscale.save_result(args.output, result) or result["status"] != "PASS":
        return 1
    try:
        tailscale.write_budget(args.budget_output, tailscale.freeze_budget(
            result["measured"], scale.digest(args.output), result["candidateSHA256"], datetime.now(timezone.utc)))
    except OSError as error:
        print(f"no budget was published: {error}", file=sys.stderr)
        return 1
    return 0


def parse_args(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prepared", type=Path, required=True,
                        help="prepared go-ethereum source (repository/, source.json)")
    parser.add_argument("--scope", type=Path, action="append", required=True,
                        help="a prepared profile's scope.json; repeat once per profile")
    parser.add_argument("--oracle", type=Path, action="append", required=True,
                        help="the campaign-oracle result for the --scope in the same position")
    restart.add_candidate_options(parser)
    parser.add_argument("--go", default="go")
    parser.add_argument("--budget", type=Path, help="a performance budget frozen for this candidate")
    parser.add_argument("--calibrate", action="store_true",
                        help="measure the budgeted metrics with independent private gopls only and freeze a budget")
    parser.add_argument("--budget-output", type=Path, help="with --calibrate, the new budget file to write")
    parser.add_argument("--warm-repeats", type=int, default=5)
    parser.add_argument("--output", type=Path, required=True,
                        help="the result file; with --calibrate, the raw calibration")
    parser.add_argument("--log-dir", type=Path, help="a new directory for the service logs")
    parser.add_argument("--timeout", type=int, default=600)
    args = parser.parse_args(argv)
    if args.timeout <= 0 or not 1 <= args.warm_repeats <= 20:
        parser.error("--timeout must be positive and --warm-repeats between 1 and 20")
    if len(args.scope) != len(args.oracle):
        parser.error("give one --oracle for each --scope")
    if args.calibrate:
        if args.budget or args.log_dir:
            parser.error("--calibrate starts no service and freezes a new budget; it takes no --budget or --log-dir")
        if args.budget_output is None or args.budget_output.resolve() == args.output.resolve():
            parser.error("--calibrate needs --budget-output, a file other than --output")
    elif args.budget_output or args.log_dir is None:
        parser.error("--budget-output needs --calibrate, and a candidate run needs --log-dir")
    restart.check_candidate_flags(parser, args)
    inputs = args
    if args.engine:
        inputs = SimpleNamespace(**vars(args))
        inputs.broker, inputs.backend, inputs.manifest = args.archive, args.oracle_backend, args.oracle_backend_manifest
    overwritten = prometheus.overwritten_inputs(inputs)
    if overwritten:
        parser.error(", ".join("--" + name.replace("_", "-") for name in overwritten) + " must not name an input file")
    repository = (args.prepared / "repository").resolve()
    for name in ("output", "budget_output", "log_dir"):
        destination = getattr(args, name)
        if destination is not None and destination.resolve().is_relative_to(repository):
            parser.error(f"--{name.replace('_', '-')} must be outside the prepared checkout")
    return args


@contextmanager
def bound_candidate(args, result):
    """Keep the isolated broker alive through the final integrity check, including during calibration."""
    with tempfile.TemporaryDirectory(prefix="si-geth-", ignore_cleanup_errors=True) as directory:
        work = Path(directory).resolve()
        if not args.engine:
            result["inputs"] = tailscale.input_digests(args)
            args.go = scale.resolve_go(scale.absolute_program(args.go))
            args.manifest = args.manifest.resolve(strict=True)
        restart.bind_candidate(args, work, result)
        if args.engine:
            result["inputs"] = tailscale.input_digests(args)
        yield work
        restart.verify_candidate(args, result)


def main(argv):
    args = parse_args(argv)
    if args.calibrate:
        return calibration_main(args)
    result = {"status": "BLOCKED", "stage": "preflight", "startedAt": datetime.now(timezone.utc).isoformat(),
              "cells": {}}
    try:
        with bound_candidate(args, result) as work:
            args.budget = json.loads(args.budget.read_text(encoding="utf-8")) if args.budget else None
            args.log_dir.mkdir(parents=True)
            args.frontend, args.extended, args.mode = "indexed", True, "wall"
            run(args, work, result)
        result["stage"] = "complete"
    except navigation.CandidateFailure as error:
        result.update(reason=str(error), productFailure=True)
    except restart.Blocked as error:
        result["reason"] = str(error)
    except (EOFError, OSError, KeyError, TypeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        result.update(reason=scale.error_text(error), productFailure=unexpected_status(result) == "FAIL")
    except Exception as error:  # A malformed reply must still leave a result file.
        result.update(reason=scale.failure_reason(error), productFailure=unexpected_status(result) == "FAIL")
    status, criteria = reduce_cells(result["cells"])
    if result.get("productFailure"):
        status = "FAIL"
    elif status == "PASS" and result.get("reason"):
        status = "BLOCKED"
    profile_catalog = safe_entry_digest(profiles.PROFILES)
    query_catalog = safe_entry_digest(oracle.ACCEPTANCE_QUERIES)
    result.setdefault("candidateSHA256", safe_digest(args.broker))
    result.update(status=status, criteria=criteria, corpus=CORPUS, sourceRevision=REVISION,
                  driverSHA256=safe_digest(Path(__file__)),
                  profileCatalogSHA256=profile_catalog, queryCatalogSHA256=query_catalog)
    return 0 if tailscale.save_result(args.output, result) and status == "PASS" else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
