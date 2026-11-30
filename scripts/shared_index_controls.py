"""Verify package reuse, saved edits, and historical answers on the small fixture."""

import argparse
from pathlib import Path
import tempfile

import scale
import scale_shared_index as measure
import shared_index_oracle as oracle


LOOKUP = {"file": "api/lookup.go", "anchor": "func Lookup(", "token": "Lookup", "includeDeclaration": True}
DEPENDENCY = {"file": "api/lookup.go", "anchor": "dependency.Value()", "token": "Value", "includeDeclaration": True}


def compare(args, env, client, query, extra_files=()):
    selected, (expected,) = oracle.oracle_answers(args, env, client.root, [query], client.tags, extra_files)
    offset, _ = oracle.query_point(client.root, query)
    result = client.query(query, offset)
    return oracle.verify(client.root, selected, result, expected)


def release(client, version):
    client.peer.call("release", {"checkout": client.context, "generation": version})


def changed_refs(result, old_file, new_file):
    files = {span[0] for span in result["references"]}
    if old_file in files or new_file and new_file not in files:
        raise ValueError("references did not follow saved file configuration")


def verify_controls(args, prepared, temporary):
    env = oracle.environment(temporary, args.go, temporary)
    measure.seed_caches(prepared, temporary)
    independent = temporary / "oracle"
    independent_env = oracle.environment(independent, args.go, temporary)
    fixture = oracle.manifest()["corpora"]["small"]
    controls = {item["name"]: item for item in fixture["controls"]}
    rows = {}
    with measure.product(args, env, temporary, "prototype-reuse-on"):
        for name, control in controls.items():
            root = temporary / name
            oracle.write_small_files(root, fixture)
            with measure.connect(args, env, temporary, "prototype-reuse-on", root, name) as client:
                client.initialize()
                row = {"attach": client.work, "updates": []}
                query = control.get("query", LOOKUP)
                previous_answers = compare(args, independent_env, client, query)
                generation = client.generation
                historical_versions = set()
                offset = oracle.query_point(root, query)[0]
                raw_previous = client.query(query, offset)

                def update(tags=None):
                    previous = client.generation
                    historical_versions.add(previous)
                    client.update(tags)
                    row["updates"].append(client.work)
                    client.reject_stale(query, offset, previous)
                    return previous

                if name == "replacement-at-same-module-path":
                    prior = compare(args, independent_env, client, DEPENDENCY, ["dependency-a/value.go"])
                    oracle.replace(root, control)
                    update()
                    result = compare(args, independent_env, client, DEPENDENCY, ["dependency-b/value.go"])
                    if result["definition"][0][0] == prior["definition"][0][0] or not client.work["typeCheckActions"]:
                        raise ValueError("new module replacement reused the old resolution")
                elif name == "build-tag-change":
                    update(control["tags"])
                    result = compare(args, independent_env, client, query)
                    changed_refs(result, None, "tagged/extra.go")
                elif name == "add-delete-rename":
                    for change in control["operations"]:
                        if "rename" in change:
                            (root / change["rename"]).rename(root / change["to"])
                            unavailable, available = change["rename"], change["to"]
                        elif "add" in change:
                            (root / change["add"]).write_text(change["content"], encoding="utf-8")
                            unavailable, available = None, change["add"]
                        else:
                            (root / change["delete"]).unlink()
                            unavailable, available = change["delete"], "client/extra.go"
                        previous = update()
                        result = compare(args, independent_env, client, query)
                        changed_refs(result, unavailable, available)
                        release(client, previous)
                        historical_versions.discard(previous)
                elif name == "position-shift":
                    target = root / control["file"]
                    target.write_bytes(control["prepend"].encode() + target.read_bytes())
                    update()
                    result = compare(args, independent_env, client, query)
                    historical = client.query(query, offset, generation=generation, history_tags=[])
                    if historical != raw_previous or result["definition"] == previous_answers["definition"]:
                        raise ValueError("new and historical definition positions were not separated")
                    release(client, generation)
                    historical_versions.discard(generation)
                    client.reject_stale(query, offset, generation, historical=True)
                elif name == "same-size-mtime-write":
                    original = (root / control["file"]).stat()
                    oracle.replace(root, control)
                    current = (root / control["file"]).stat()
                    if (original.st_size, original.st_mtime_ns) != (current.st_size, current.st_mtime_ns):
                        raise ValueError("control did not preserve the source stat")
                    update()
                    compare(args, independent_env, client, query)
                    if client.work["typeCheckActions"] == 0:
                        raise ValueError("equal size and mtime reused changed source")
                elif name == "stale-generation-or-wrong-worktree":
                    selected = oracle.source_files(args.go, root, independent_env, (), args.timeout)
                    oracle.negative_verifier_controls(root, selected, previous_answers, prepared / "w01")
                    update()
                    client.reject_stale(query, offset, generation)
                else:
                    raise ValueError("unrecognized frozen control")
                for prior in historical_versions:
                    release(client, prior)
                rows[name] = row
        lifecycle = verify_reopen(args, env, independent_env, temporary, prepared, fixture)
        bindings = verify_scoped_bindings(args, env, independent_env, temporary, fixture)
    return rows, lifecycle, bindings


def verify_reopen(args, env, independent_env, temporary, prepared, fixture):
    arm = "prototype-reuse-on"
    root = temporary / "lifecycle"
    oracle.write_small_files(root, fixture)
    sibling = prepared / "w01"
    with measure.connect(args, env, temporary, arm, sibling, "immutable-sibling") as pinned:
        pinned.initialize()
        frozen = compare(args, independent_env, pinned, LOOKUP)
        initial = measure.candidate_stats(temporary, args.timeout)
        with measure.connect(args, env, temporary, arm, root, "reopen") as client:
            client.initialize()
            previous = client.generation
            target = root / "api/lookup.go"
            target.write_bytes(b"// New generation.\n\n" + target.read_bytes())
            client.update()
            edited = compare(args, independent_env, client, LOOKUP)
            if edited == frozen or compare(args, independent_env, pinned, LOOKUP) != frozen:
                raise ValueError("updating one checkout changed the pinned sibling")
            release(client, previous)
        released = measure.candidate_stats(temporary, args.timeout)
        if released["uniquePayloads"] != initial["uniquePayloads"] or released["generations"] != 1:
            raise ValueError("closing the edited checkout retained unleased artifacts")
        with measure.connect(args, env, temporary, arm, root, "reopen") as client:
            client.initialize()
            if client.generation == previous or compare(args, independent_env, client, LOOKUP) != edited:
                raise ValueError("reopen did not publish a new checkout incarnation")
    final = measure.candidate_stats(temporary, args.timeout)
    if final["uniquePayloads"] or final["generations"] or final["liveCheckouts"]:
        raise ValueError("closing all checkouts retained package payloads")
    return {"basePayloads": initial["uniquePayloads"], "releasedPayloads": released["uniquePayloads"],
            "finalPayloads": final["uniquePayloads"], "pinnedSiblingVerified": True}



def verify_scoped_bindings(args, env, independent_env, temporary, fixture):
    root = temporary / "scoped-bindings"
    oracle.write_small_files(root, fixture)
    source = "api/bindings.go"
    (root / source).write_text("""package api

type Embedded struct{}
type Holder struct{ Embedded }

func Switch(input any) int {
	switch v := input.(type) {
	case int:
		return v
	case string:
		return len(v)
	}
	return 0
}
""", encoding="utf-8")
    cases = {
        "switch-header": ("switch v :=", "v", oracle.OPERATIONS),
        "switch-case": ("return v", "v", oracle.OPERATIONS),
        "embedded-type-use": ("{ Embedded }", "Embedded", ("definition",)),
        "embedded-type-declaration": ("type Embedded", "Embedded", oracle.OPERATIONS),
    }
    selected = oracle.source_files(args.go, root, independent_env, (), args.timeout)
    with measure.connect(args, env, temporary, "prototype-reuse-on", root, "scoped-bindings") as client:
        client.initialize()
        with oracle.oracle(args, independent_env, root, ()) as native:
            for name, (anchor, token, operations) in cases.items():
                query = {"file": source, "anchor": anchor, "token": token, "includeDeclaration": True}
                offset, position = oracle.query_point(root, query)
                expected = oracle.project_answer(root, native.query(query, position))
                actual = client.query(query, offset)
                for operation in operations:
                    got = oracle.normalize(root, selected, actual[operation])
                    want = oracle.normalize(root, selected, expected[operation])
                    if got != want:
                        raise ValueError(f"{name} {operation} differs from the independent oracle")
    return {name: list(operations) for name, (_, _, operations) in cases.items()}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--candidate", type=scale.absolute_program, required=True)
    parser.add_argument("--timeout", type=int, default=120)
    parser.add_argument("--smoke", action="store_true")
    args = parser.parse_args()
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    args.prepared = args.prepared.resolve()
    args.layout = "plain"
    tools = oracle.validate_tools(args, exact=not args.smoke)
    oracle.verify_prepared(args.prepared, "small")
    with tempfile.TemporaryDirectory(prefix="si-control-") as scratch:
        results, lifecycle, bindings = verify_controls(args, args.prepared, Path(scratch).resolve())
    scale.dump(args.output, {"smoke": args.smoke, "tools": tools, "controls": results, "lifecycle": lifecycle,
                             "scopedBindings": bindings,
                             "candidateSHA256": scale.digest(args.candidate),
                             "manifestSHA256": scale.digest(oracle.MANIFEST)})


if __name__ == "__main__":
    main()
