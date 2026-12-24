"""Compare exact saved-file navigation through the oracle and broker."""

from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile

import acceptance_guard
import check_gopls_fork as fork
import scale
import shared_index_oracle as oracle


class CandidateFailure(ValueError):
    """The selected candidate failed after source and oracle preflight."""


ENGINE_ARM = "shared-engine"
NATIVE_ENGINE = "native-gopls"
EMBEDDED_ENGINE = "goplsd-engine"
BACKEND_NAMES = frozenset({"gopls", "gopls.exe"})


def fallback_engine(engine):
    """Name the engine that answers outside the index for this candidate arm."""
    return EMBEDDED_ENGINE if engine else NATIVE_ENGINE


def require_engine_command(command):
    """Refuse a shared-engine service that was given a backend executable."""
    flags = [str(word).split("=", 1)[0].lstrip("-") for word in command[2:] if str(word).startswith("-")]
    if (len(command) < 2 or command[1] != "serve" or {"backend", "backend-manifest"}.intersection(flags)
            or any(flag not in command or flags.count(flag[2:]) != 1 for flag in ("--engine", "--share-packages"))):
        raise ValueError("the shared-engine candidate must start with --engine --share-packages and without --backend")



def process_tree(root):
    """Return (pid, name) for every live descendant of root, root excluded.

    Linux reads /proc; other hosts ask ps, which covers macOS.
    """
    children = {}
    names = {}
    if Path("/proc/self/stat").exists():
        for entry in Path("/proc").iterdir():
            if not entry.name.isdigit():
                continue
            try:
                stat = (entry / "stat").read_text(encoding="utf-8", errors="replace")
                names[int(entry.name)] = (entry / "comm").read_text(encoding="utf-8", errors="replace").strip()
            except OSError:
                continue  # The process exited while it was being read.
            # The command name in stat may contain spaces and parentheses.
            fields = stat[stat.rindex(")") + 2:].split()
            children.setdefault(int(fields[1]), []).append(int(entry.name))
    else:
        listing = subprocess.run(["ps", "-A", "-o", "pid=,ppid=,comm="], check=True, capture_output=True,
                                 text=True, timeout=30).stdout
        for line in listing.splitlines():
            pid, parent, name = line.split(None, 2)
            names[int(pid)] = Path(name.strip()).name
            children.setdefault(int(parent), []).append(int(pid))
    found, pending = [], list(children.get(root, []))
    while pending:
        pid = pending.pop()
        found.append((pid, names.get(pid, "")))
        pending.extend(children.get(pid, []))
    return sorted(found)



def embedded_binary(identity):
    """Read the running executable's digest, excluding process-local cache keys."""
    if not isinstance(identity, str):
        return None
    match = re.fullmatch(r"embedded:" + re.escape(fork.FORK) +
                         r"@v[0-9]+\.[0-9]+\.[0-9]+-goplsd\.[0-9]+:go[0-9]+\.[0-9]+\.[0-9]+:sha256:([a-f0-9]{64})", identity)
    return match[1] if match else None



def verify_engine_session(status, descendants):
    """Require the embedded engine and no backend process below the broker."""
    processes = status.get("backendProcesses")
    digest = embedded_binary(status.get("backend"))
    if not isinstance(processes, dict) or processes.get("engine") != "embedded" or not digest:
        raise ValueError("the shared-engine candidate did not report its embedded engine")
    native = sorted({name for _, name in descendants if name in BACKEND_NAMES})
    if native:
        raise ValueError(f"the shared-engine candidate started a backend process: {', '.join(native)}")
    return {"engine": processes["engine"], "backendProcesses": native, "candidateSHA256": digest}


def checked_engine(runtime, candidate, admission=None):
    if not isinstance(runtime, dict) or not isinstance(candidate, str) or not re.fullmatch(r"[a-f0-9]{64}", candidate):
        return False
    expected = {"engine": "embedded", "backendProcesses": [], "candidateSHA256": candidate}
    if admission is not None:
        expected["admission"] = admission
    return runtime.get("engineCheck") == expected


def native_tools(go, backend, path):
    manifest = json.loads(path.read_text(encoding="utf-8"))
    digest = scale.digest(backend)
    patch = oracle.BASE_MANIFEST.parents[2] / "patches/gopls-v0.24.0-private-mcp.patch"
    if (manifest.get("format") != 1 or manifest.get("binarySHA256") != digest
            or manifest.get("patchSHA256") != scale.digest(patch) or "-goplsd." not in manifest.get("variant", "")):
        raise ValueError("private gopls does not match the pinned backend manifest")
    return {"backendSHA256": digest, "backendManifestSHA256": scale.digest(path),
            "sdkSHA256": scale.digest(go), "goVersion": scale.run(go, "version")}


def alias_spelling(scope, path):
    """Spell an aliased location relative to the declared root it starts in, without private prefixes."""
    for name, root in scope.roots:
        for base in (root, Path(os.path.abspath(root))):
            if str(path).startswith(str(base) + os.sep):
                return f"{name}:{Path(str(path)[len(str(base)) + 1:]).as_posix()}"
    return "/".join(Path(path).parts[-6:])


def normalized_locations(scope, selected, response):
    if isinstance(response, dict):
        response = [response]
    if not isinstance(response, list) or not response:
        raise ValueError("missing required native navigation answer")
    locations = set()
    for item in response:
        path = oracle.location_path(item)
        physical = path.resolve(strict=True)
        identity = scope.root_relative(physical)
        if identity not in selected:
            through = f" through an alias: {alias_spelling(scope, path)}" if path != physical else ""
            raise ValueError(f"native location outside selected source files: {identity[0]}:{identity[1]}{through}")
        if path != physical and scope.selected_aliases.get(path) != physical:
            raise ValueError(f"native location outside selected source files: {identity[0]}:{identity[1]} "
                             f"through an unexpected alias: {alias_spelling(scope, path)}")
        interval = item.get("targetSelectionRange") or item["range"]
        lines = scope.lines(physical)
        start = oracle.checked_position(interval["start"], lines)
        end = oracle.checked_position(interval["end"], lines)
        if start >= end:
            raise ValueError("invalid native symbol span")
        for line, column in (start, end):
            try:
                lines[line].encode("utf-16-le")[:2 * column].decode("utf-16-le")
            except UnicodeDecodeError as error:
                raise ValueError("native range splits a UTF-16 surrogate pair") from error
        locations.add((*identity, *start, *end))
    return sorted(locations)


def query(peer, root, spec, scope, selected, trace=None):
    filename = root / spec["file"]
    if scope.identify(filename) not in selected:
        raise ValueError(f"query is outside the selected source profile: {spec['id']}")
    _, position = oracle.query_point(root, spec)
    params = {"textDocument": {"uri": filename.as_uri()}, "position": position}
    answers = {}
    for operation in spec["operations"]:
        arguments = params
        if operation == "references":
            arguments = dict(params, context={"includeDeclaration": spec["includeDeclaration"]})
        method = "textDocument/" + operation
        response = trace.call(operation, peer.call, method, arguments, probe=spec["id"]) if trace else peer.call(method, arguments)
        answers[operation] = [list(span) for span in normalized_locations(scope, selected, response)]
    return answers


def verify_definition_files(expected, answers):
    for query, location in expected.items():
        paths = {tuple(span[:2]) for span in answers.get(query, {}).get("definition", ())}
        if paths != {tuple(location)}:
            raise ValueError(f"the oracle did not resolve {query} to its pinned definition file")


def repeat_navigation(repeat_count, trace, initial, call):
    for round_number in range(1, repeat_count + 1):
        trace.round = round_number
        if call() != initial:
            raise ValueError(f"saved navigation changed in warm round {round_number}")
    trace.round = 0


def native_mcp_catalog(args, environment, root):
    with scale.process([args.backend, "mcp"], environment, root, "campaign-native-catalog-oracle", None) as proc:
        peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout, lsp=False)
        peer.initialize(root)
        catalog = peer.call("tools/list", {})
    if catalog.get("nextCursor") or not catalog.get("tools"):
        raise ValueError("private gopls did not provide a complete native catalog")
    return catalog["tools"]


@contextmanager
def product_peer(args, profile, environment, root, trace):
    with product_session(args, profile, environment, root, trace) as (peer, _):
        yield peer


@contextmanager
def engine_lifetime(args, daemon, directory, env, name, *, trace=None):
    """Check a standalone candidate before clients attach and after they disconnect."""
    if not getattr(args, "engine", False):
        yield
        return
    import scale_request_path

    def check(phase):
        try:
            require_engine_command(daemon.args)
            status = scale_request_path.control(args, directory, env, "status")
            observed = verify_engine_session(status, process_tree(daemon.pid))
            if observed["candidateSHA256"] != args.candidate_sha256:
                raise ValueError("the running engine differs from the standalone archive")
        except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
            raise CandidateFailure(f"{name} {phase}: {error}") from error
        args.engine_checks.append(dict(observed, service=name, phase=phase))
        return observed

    check("start")
    yield check
    observation = check("finish")
    if trace is not None:
        trace.engine_check = dict(observation, admission="accepted")


@contextmanager
def startup_reason(log, directory):
    """Add the last message of a service that did not start to the error."""
    try:
        yield
    except scale.StartupError as error:
        log.seek(0)
        lines = log.read().decode("utf-8", "replace").strip().splitlines()
        if not lines:
            raise
        # The error becomes a part of the published evidence.
        reason = re.sub(r"(?<![\w>.~-])(?:[A-Za-z]:)?[\\/](?:[^\\/:;,\"'`<>|]+[\\/])+", "<path>/", lines[-1].replace(str(directory), "<directory>"))
        raise scale.StartupError(f"{error}: {reason[:500]}") from error


@contextmanager
def product_session(args, profile, environment, root, trace):
    import scale_request_path

    if os.name == "nt":
        environment = scale.windows_user(environment)
    # Keep the socket path short even when the fixture and its caches live far
    # below the caller's working directory.
    with tempfile.TemporaryDirectory(prefix="si-product-", dir=None if os.name == "nt" else "/tmp") as temporary:
        directory = Path(temporary).resolve()
        # The service creates its own directory. On Windows it refuses one from
        # tempfile, because other accounts can have access to it.
        runtime = directory / "run"
        config = directory / "project.json"
        candidate_profile = {"goos": environment["GOOS"], "goarch": environment["GOARCH"],
                             "cgo": environment["CGO_ENABLED"], "gowork": environment["GOWORK"],
                             "indexTests": profile["indexTests"], "tags": profile["tags"],
                             "buildFlags": [environment["GOFLAGS"]], "env": profile.get("compilerEnvironment", {})}
        if "mcpTools" in profile:
            candidate_profile["settings"] = {"mcpTools": profile["mcpTools"]}
        scale.dump(config, {"root": str(root), "discovery": "git", "directoryFilters": profile.get("directoryFilters", []),
                            "profiles": {"default": candidate_profile}})
        budget = profile.get("maxInventoryBytes")
        with (tempfile.TemporaryFile() as log,
              startup_reason(log, directory),
              scale_request_path.serve(args, runtime, environment, log, inventory_bytes=budget) as daemon,
              trace.own(daemon.pid, "broker"),
              engine_lifetime(args, daemon, runtime, environment, "navigation", trace=trace) as check):
            startup = getattr(args, "service_initialization_timeout", None)
            if budget is not None or startup is not None:
                limits = scale_request_path.control(args, runtime, environment, "status")["manager"]["limits"]
                if startup is not None and limits.get("initializationTimeout") != startup * 1_000_000_000:
                    raise ValueError("broker startup limit differs from the requested deadline")
                if budget is not None:
                    trace.inventory_limit_bytes = limits["maxInventoryBytes"]
                    if trace.inventory_limit_bytes != budget:
                        raise ValueError("broker inventory limit differs from the frozen profile")
            scale_request_path.control(args, runtime, environment, "project", "add", "--config", config)
            lsp = args.frontend == "lsp"
            command = [args.broker, "lsp" if lsp else "mcp", "--root", root, "--runtime-dir", runtime]
            if args.frontend in ("indexed", "hybrid"):
                command.append("--" + args.frontend)
            with scale.process(command, environment, root, "campaign-" + args.frontend, trace.tree) as proc:
                peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout, lsp=lsp)
                try:
                    trace.call("initialize", peer.initialize, root)
                except scale.RPCError:
                    # An intentional refusal is a measured outcome too.
                    if check is not None:
                        trace.engine_check = dict(check("refusal"), admission="refused")
                    raise
                try:
                    yield peer, runtime
                finally:
                    peer.close()


def verify_mcp_catalog(catalog, profile, frontend, native_reference=None):
    expected = None
    if frontend == "native":
        reference = {tool["name"]: tool for tool in native_reference}
        # The oracle is a private backend, which does not have the engine tools.
        # They are optional unless the profile turns them on or off.
        engine = acceptance_guard.native_catalog(acceptance_guard.ENGINE_CATALOG)
        settings, observed = profile.get("mcpTools") or {}, {tool.get("name") for tool in catalog["tools"]}
        expected = set(reference) | {name for name in engine if settings.get(name, name in observed)}
    else:
        reference = acceptance_guard.native_catalog()
    checked = acceptance_guard.check_catalog(catalog, frontend, reference,
                                             settings=profile.get("mcpTools"),
                                             index_available=profile.get("hybridIndexAvailable", True),
                                             expected_names=expected)
    if catalog.get("nextCursor") or checked["status"] != "PASS":
        raise ValueError(f"MCP tool catalog differs from the admitted profile: {checked['problems']}")
    if frontend != "native":
        prefix = "goplsd_index_" if frontend == "indexed" else "goplsd_"
        required = {prefix + "definition": {"uri", "byteOffset"},
                    prefix + "references": {"uri", "byteOffset", "includeDeclaration"}}
        if "goplsd_index_batch" in checked["tools"]:
            required["goplsd_index_batch"] = {"queries"}
        tools = {tool["name"]: tool for tool in catalog["tools"]}
        for name, fields in required.items():
            schema = tools[name].get("inputSchema")
            properties = schema.get("properties") if isinstance(schema, dict) else None
            if not isinstance(properties, dict) or not fields <= properties.keys():
                raise ValueError(f"MCP tool catalog does not describe the required query inputs for {name}")
    return catalog["tools"]


def verify_navigation_context(profile, frontend, observed, fallback=NATIVE_ENGINE):
    native_hybrid = frontend == "hybrid" and not profile.get("hybridIndexAvailable", True)
    if not isinstance(observed, dict) or not isinstance(observed.get("scope"), dict):
        raise ValueError("MCP navigation reports a different source profile")
    info = observed["scope"]
    tests = (info.get("tests") is profile["indexTests"] if frontend == "indexed" else
             info.get("testScope") == ("native-workspace" if native_hybrid else "included" if profile["indexTests"] else "excluded"))
    tags = info.get("buildTags")
    if (info.get("savedFiles") is not True or not tests or info.get("cgoEnabled") is not profile["cgo"]
            or (info.get("goos"), info.get("goarch")) != tuple(profile["target"].split("/"))
            or tags is not None and (not isinstance(tags, list) or not all(isinstance(tag, str) for tag in tags))
            or sorted(tags or []) != sorted(profile["tags"])):
        raise ValueError("MCP navigation reports a different source profile")
    engine = fallback if native_hybrid else "shared-index"
    if observed.get("engine") != engine or native_hybrid and observed.get("coverage") != "native-workspace":
        raise ValueError("MCP navigation reports a different engine or coverage")
    identity = observed.get("identity")
    if (not isinstance(observed.get("profileKey"), str) or not observed["profileKey"]
            or not isinstance(identity, dict) or not isinstance(identity.get("contextId"), str) or not identity["contextId"]
            or any(type(identity.get(key)) is not int or identity[key] <= 0 for key in ("backendEpoch", "generation"))):
        raise ValueError("MCP navigation lacks profile or generation provenance")


def navigation_context(profile, frontend, payload, response, fallback=NATIVE_ENGINE):
    import scale_indexed_mcp

    context = response["_meta"][scale_indexed_mcp.CONTEXT_META]
    observed = {"engine": payload["engine"], "profileKey": context.get("profileKey"),
                "identity": context.get("identity"), "scope": payload["scope"]}
    if payload["engine"] == fallback:
        observed["coverage"] = payload.get("coverage")
    verify_navigation_context(profile, frontend, observed, fallback)
    return observed


def mcp_answers(peer, profile, frontend, scope, selected, root, queries, trace, fallback=NATIVE_ENGINE):
    import scale_indexed_mcp

    client = scale_indexed_mcp.IndexedMCP(peer, root, scale_indexed_mcp.INDEXED, profile["target"])
    tool_prefix = "goplsd_index_" if frontend == "indexed" else "goplsd_"
    native_hybrid = frontend == "hybrid" and not profile.get("hybridIndexAvailable", True)
    result = {}
    provenance = None
    for spec in queries:
        file = root / spec["file"]
        if scope.identify(file) not in selected:
            raise ValueError(f"query is outside the selected source profile: {spec['id']}")
        offset, _ = oracle.query_point(root, spec)
        answers = {}
        for operation in spec["operations"]:
            arguments = {"uri": file.as_uri(), "byteOffset": offset}
            if operation == "references":
                arguments["includeDeclaration"] = spec["includeDeclaration"]
            response = trace.call(operation, peer.call, "tools/call",
                                  {"name": tool_prefix + operation, "arguments": arguments}, probe=spec["id"])
            if native_hybrid:
                payload = response.get("structuredContent", {})
                if response.get("isError") or payload.get("engine") != fallback or payload.get("coverage") != "native-workspace":
                    error = response.get("_meta", {}).get(scale_indexed_mcp.ERROR_META, {}).get("code", "unknown")
                    raise ValueError(f"native-workspace hybrid query did not succeed: {error}")
            else:
                payload = client.decode_call(response)
            observed = navigation_context(profile, frontend, payload, response, fallback)
            if provenance is not None and provenance != observed:
                raise ValueError("indexed profile or generation changed during the saved-file replay")
            provenance = observed
            answers[operation] = [list(span) for span in normalized_locations(scope, selected, payload["locations"])]
        result[spec["id"]] = answers
    return result, provenance


def indexed_batches(peer, profile, scope, selected, root, queries, trace, maximum):
    import scale_indexed_mcp

    client = scale_indexed_mcp.IndexedMCP(peer, root, scale_indexed_mcp.INDEXED, profile["target"])
    work = []
    for spec in queries:
        file = root / spec["file"]
        if scope.identify(file) not in selected:
            raise ValueError(f"query is outside the selected source profile: {spec['id']}")
        offset, _ = oracle.query_point(root, spec)
        for operation in spec["operations"]:
            arguments = {"operation": operation, "uri": file.as_uri(), "byteOffset": offset}
            if operation == "references":
                arguments["includeDeclaration"] = spec["includeDeclaration"]
            work.append((spec["id"], operation, arguments))
    answers = {spec["id"]: {} for spec in queries}
    provenance = None
    for start in range(0, len(work), maximum):
        batch = work[start:start + maximum]
        response = trace.call("indexed-batch", peer.call, "tools/call",
                              {"name": "goplsd_index_batch", "arguments": {"queries": [args for _, _, args in batch]}})
        payload = client.decode_call(response)
        observed = navigation_context(profile, "indexed", payload, response)
        if provenance is not None and provenance != observed:
            raise ValueError("indexed profile or generation changed between saved-file batches")
        provenance = observed
        for (key, operation, _), result in zip(batch, payload["results"], strict=True):
            answers[key][operation] = [list(span) for span in normalized_locations(scope, selected, result["locations"])]
    return answers, provenance


def navigation_refusals(peer, scope, selected, root, queries, profile, frontend, trace):
    import scale_indexed_mcp

    observed = {}
    for spec in queries:
        source = root / spec["file"]
        expected_code = profile[frontend + "Refusals"][spec["id"]]
        vendor_origin = spec["scope"] == "vendor-origin"
        if vendor_origin and (profile["moduleMode"] != "vendor" or not source.is_relative_to(root / "vendor")):
            raise ValueError(f"vendor refusal probe is outside the selected vendor tree: {spec['id']}")
        if (scope.identify(source) in selected) != (vendor_origin or expected_code == "permission_denied"):
            raise ValueError(f"refusal probe has an unexpected origin scope: {spec['id']}")
        offset, _ = oracle.query_point(root, spec)
        prefix = "goplsd_index_" if frontend == "indexed" else "goplsd_"
        responses = {}
        for operation in spec["operations"]:
            arguments = {"uri": source.as_uri(), "byteOffset": offset}
            if operation == "references":
                arguments["includeDeclaration"] = spec["includeDeclaration"]
            response = trace.call(operation, peer.call, "tools/call", {"name": prefix + operation, "arguments": arguments},
                                  probe=spec["id"])
            payload = response.get("structuredContent") or {}
            meta = response.get("_meta", {})
            responses[operation] = {"outcome": "REFUSED" if response.get("isError") is True and not payload.get("locations") else "ACCEPTED",
                                    "errorCode": meta.get(scale_indexed_mcp.ERROR_META, {}).get("code"),
                                    "fallback": payload.get("engine") in (NATIVE_ENGINE, EMBEDDED_ENGINE)}
        outcome = next(iter(responses.values()))
        if any(response != outcome for response in responses.values()):
            outcome = {"outcome": "MIXED", "errorCode": None, "fallback": any(row["fallback"] for row in responses.values())}
        observed[spec["id"]] = dict(outcome, operations=responses)
    return observed


def product_answers(args, profile, environment, scope, selected, root, queries, trace, native_reference=None, refusals=()):
    if args.frontend == "indexed" and profile.get("indexedAdmission"):
        try:
            with product_peer(args, profile, environment, root, trace):
                admission = {"outcome": "ACCEPTED", "errorCode": None, "fallback": False}
        except scale.RPCError as error:
            admission = {"outcome": "REFUSED", "errorCode": error.failure, "fallback": False}
        return {}, None, None, {"profile-admission": admission}
    fallback = fallback_engine(getattr(args, "engine", False))
    with product_peer(args, profile, environment, root, trace) as peer:
        if args.frontend == "lsp":
            def navigation():
                return {spec["id"]: query(peer, root, spec, scope, selected, trace) for spec in queries}

            answers = navigation()
            repeat_navigation(profile.get("warmRepeats", 0), trace, answers, navigation)
            return answers, None, {"engine": fallback}, {}
        listed = trace.call("tools/list", peer.call, "tools/list", {})
        catalog = verify_mcp_catalog(listed, profile, args.frontend, native_reference)
        if args.frontend == "native":
            return None, catalog, None, {}
        def navigation():
            return mcp_answers(peer, profile, args.frontend, scope, selected, root, queries, trace, fallback)

        answers, provenance = navigation()
        repeat_navigation(profile.get("warmRepeats", 0), trace, (answers, provenance), navigation)
        return answers, catalog, provenance, navigation_refusals(peer, scope, selected, root, refusals, profile, args.frontend, trace)
