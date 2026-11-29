"""Verify package reuse, saved edits, and historical answers on the small fixture."""

import argparse
from pathlib import Path
import shutil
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
    controls = {item["name"]: item for item in oracle.manifest()["corpora"]["small"]["controls"]}
    rows = {}
    with measure.product(args, env, temporary, "prototype-reuse-on"):
        for name, control in controls.items():
            root = temporary / name
            shutil.copytree(prepared / "repository", root, ignore=shutil.ignore_patterns(".git"))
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
                    oracle.reject(lambda: client.query(query, offset, generation=previous))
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
                    oracle.reject(lambda: client.query(query, offset, generation=generation, history_tags=[]))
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
                    oracle.reject(lambda: client.query(query, offset, generation=generation))
                else:
                    raise ValueError("unrecognized frozen control")
                for prior in historical_versions:
                    release(client, prior)
                rows[name] = row
        lifecycle = verify_reopen(args, env, independent_env, temporary, prepared)
    return rows, lifecycle


def verify_reopen(args, env, independent_env, temporary, prepared):
    arm = "prototype-reuse-on"
    root = temporary / "lifecycle"
    shutil.copytree(prepared / "repository", root, ignore=shutil.ignore_patterns(".git"))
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
    with tempfile.TemporaryDirectory(prefix="si-control-") as scratch:
        results, lifecycle = verify_controls(args, args.prepared, Path(scratch).resolve())
    scale.dump(args.output, {"smoke": args.smoke, "tools": tools, "controls": results, "lifecycle": lifecycle,
                             "candidateSHA256": scale.digest(args.candidate),
                             "manifestSHA256": scale.digest(oracle.MANIFEST)})


if __name__ == "__main__":
    main()
