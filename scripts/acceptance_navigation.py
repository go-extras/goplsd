"""Read exact navigation answers from an independent private gopls session."""

import json
import os
from pathlib import Path
import tempfile

import scale
import shared_index_oracle as oracle


class CandidateFailure(ValueError):
    """The selected candidate failed after source and oracle preflight."""


def native_tools(go, backend, path):
    manifest = json.loads(path.read_text(encoding="utf-8"))
    digest = scale.digest(backend)
    patch = oracle.BASE_MANIFEST.parents[2] / "patches/gopls-v0.24.0-private-mcp.patch"
    if (manifest.get("format") != 1 or manifest.get("binarySHA256") != digest
            or manifest.get("patchSHA256") != scale.digest(patch) or "-goplsd." not in manifest.get("variant", "")):
        raise ValueError("private gopls does not match the pinned backend manifest")
    return {"backendSHA256": digest, "backendManifestSHA256": scale.digest(path),
            "sdkSHA256": scale.digest(go), "goVersion": scale.run(go, "version")}


def normalized_locations(scope, selected, response):
    if isinstance(response, dict):
        response = [response]
    if not isinstance(response, list) or not response:
        raise ValueError("missing required native navigation answer")
    locations = set()
    for item in response:
        path = oracle.location_path(item)
        identity = scope.identify(path)
        if identity not in selected or path.resolve(strict=True) != path:
            raise ValueError("native location outside selected source files")
        interval = item.get("targetSelectionRange") or item["range"]
        lines = path.read_text(encoding="utf-8").split("\n")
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


def query(peer, root, spec, scope, selected):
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
        response = peer.call("textDocument/" + operation, arguments)
        answers[operation] = normalized_locations(scope, selected, response)
    return answers


def indexed_answers(args, profile, environment, scope, selected, root, queries):
    import scale_indexed_mcp
    import scale_request_path

    # Keep the socket path short even when the fixture and its caches live far
    # below the caller's working directory.
    with tempfile.TemporaryDirectory(prefix="si-product-", dir=None if os.name == "nt" else "/tmp") as temporary:
        runtime = Path(temporary).resolve()
        config = runtime / "project.json"
        scale.dump(config, {"root": str(root), "discovery": "git", "directoryFilters": profile.get("directoryFilters", []),
                            "profiles": {"default": {"goos": environment["GOOS"], "goarch": environment["GOARCH"],
                                                     "cgo": environment["CGO_ENABLED"], "gowork": environment["GOWORK"],
                                                     "indexTests": profile["indexTests"], "tags": profile["tags"],
                                                     "buildFlags": [environment["GOFLAGS"]],
                                                     "env": profile.get("compilerEnvironment", {})}}})
        with tempfile.TemporaryFile() as log, scale_request_path.serve(args, runtime, environment, log):
            scale_request_path.control(args, runtime, environment, "project", "add", "--config", config)
            command = [args.broker, "mcp", "--indexed", "--root", root, "--runtime-dir", runtime]
            with scale.process(command, environment, root, "campaign-indexed-mcp", None) as proc:
                peer = scale.Peer(proc.stdout.fileno(), proc.stdin.fileno(), args.timeout, lsp=False)
                client = scale_indexed_mcp.IndexedMCP(peer, root, scale_indexed_mcp.INDEXED, profile["target"])
                client.initialize()
                catalog = peer.call("tools/list", {})
                required = {"goplsd_index_definition": {"uri", "byteOffset"},
                            "goplsd_index_references": {"uri", "byteOffset", "includeDeclaration"},
                            "goplsd_index_batch": {"queries"}}
                tools = {tool["name"]: tool for tool in catalog["tools"]}
                if catalog.get("nextCursor") or any(
                        name not in tools or not properties <= tools[name]["inputSchema"].get("properties", {}).keys()
                        for name, properties in required.items()):
                    raise ValueError("indexed tool catalog does not describe the required query inputs")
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
                        response = peer.call("tools/call", {"name": "goplsd_index_" + operation, "arguments": arguments})
                        payload = client.decode_call(response)
                        info = payload["scope"]
                        if (info["savedFiles"] is not True or info["tests"] is not profile["indexTests"]
                                or info["cgoEnabled"] != profile["cgo"]
                                or sorted(info["buildTags"] or []) != sorted(profile["tags"])):
                            raise ValueError("indexed response reports a different source profile")
                        context = response["_meta"][scale_indexed_mcp.CONTEXT_META]
                        observed = {"engine": payload["engine"], "profileKey": context["profileKey"],
                                    "identity": context["identity"], "scope": info}
                        if provenance is not None and provenance != observed:
                            raise ValueError("indexed profile or generation changed during the saved-file replay")
                        provenance = observed
                        answers[operation] = [list(span) for span in normalized_locations(scope, selected, payload["locations"])]
                    result[spec["id"]] = answers
        return result, catalog["tools"], provenance
