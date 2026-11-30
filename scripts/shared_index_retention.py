"""Measure retained base artifacts when the checkout that created them disappears."""

import argparse
from contextlib import ExitStack, contextmanager
import json
from pathlib import Path
import tempfile
import time

import scale
import scale_shared_index as measure
import shared_index_oracle as oracle

ARM = "prototype-reuse-on"
GHOST = {"file": "retentionprobe/probe.go", "anchor": "func Hold(", "token": "Hold", "includeDeclaration": True}
UNSUPPORTED = {"file": GHOST["file"], "anchor": "func (receiver) Method(", "token": "Method",
               "includeDeclaration": True}
MARKER = (b"package retentionprobe\n\nfunc Hold() int { return 42 }\n"
          b"\ntype receiver struct{}\n\nfunc (receiver) Method() {}\n")


@contextmanager
def checkouts(prepared, scratch, env):
    fixture = json.loads((prepared / "fixture.json").read_text(encoding="utf-8"))
    repository = prepared / "repository"
    with ExitStack() as stack:
        roots = []
        for label in ("owner", "survivor", "new"):
            root = scratch / label
            oracle.add_worktree(repository, root, fixture["revision"], env)
            stack.callback(scale.git, repository, "worktree", "remove", "--force", str(root), env=env)
            roots.append(root)
        yield roots


def attach(stack, args, env, runtime, root, name):
    client = stack.enter_context(measure.connect(args, env, runtime, ARM, root, name))
    client.initialize()
    return client


def release(client, generation):
    client.peer.call("release", {"checkout": client.context, "generation": generation})


def snapshot(args, runtime, tree):
    samples, median = measure.steady(args, tree)
    report = {"pssBytes": median, "samples": samples}
    report.update(measure.candidate_stats(runtime, args.timeout))
    return report


def allocator_probe(args, runtime, tree):
    before = tree.cpu_seconds()
    report = measure.candidate_stats(runtime, args.timeout, "probeAllocator")
    after = tree.cpu_seconds()
    report["cpuSeconds"] = after - before if None not in (before, after) else None
    report["afterScavenging"] = snapshot(args, runtime, tree)
    return report


def query(client, probe, *, generation=None, historical=False, offset=None):
    if offset is None:
        offset = oracle.query_point(client.root, probe)[0]
    return client.query(probe, offset, generation=generation, history_tags=[] if historical else None)


def independent_check(args, env, client, probes):
    selected, expected = oracle.oracle_answers(args, env, client.root, probes, ())
    for probe, answer in zip(probes, expected, strict=True):
        oracle.verify(client.root, selected, query(client, probe), answer)
    return [scale.semantic_digest(item) for item in expected]


def create_ghost(root):
    path = root / GHOST["file"]
    path.parent.mkdir()
    path.write_bytes(MARKER)


def change_root(root, mutations):
    for mutation in mutations:
        oracle.replace(root, mutation)


def shift_definition(root, relative):
    file = root / relative
    file.write_bytes(b"// Shift the location in this saved generation.\n\n" + file.read_bytes())


def change_config(root):
    # Add an annotation without changing the selected Go profile or graph.
    file = root / "go.mod"
    file.write_bytes(file.read_bytes() + b"\n// Shared-index retention generation.\n")


def churn(args, scratch, env, independent, roots, fixture):
    owner_root, survivor_root, new_root = roots
    mutations = fixture["variants"]["body"]
    relative = mutations[0]["file"]
    for root in (owner_root, survivor_root):
        create_ghost(root)
    stages = {}
    with measure.product(args, env, scratch, ARM) as tree, ExitStack() as survivors:
        with ExitStack() as owner_stack:
            attach(owner_stack, args, env, scratch, owner_root, "owner")
            survivor = attach(survivors, args, env, scratch, survivor_root, "survivor")
            stages["ownerAndPinnedSibling"] = snapshot(args, scratch, tree)
            independent_check(args, independent, survivor, [GHOST, *fixture["queries"]])
            ghost_offset = oracle.query_point(survivor_root, GHOST)[0]
            original_ghost = query(survivor, GHOST)
            oracle.reject(lambda: query(survivor, UNSUPPORTED))
            old_queries = [(probe, oracle.query_point(survivor_root, probe)[0], query(survivor, probe))
                           for probe in fixture["queries"]]
        stages["releasedOwnerWithUnchangedSibling"] = snapshot(args, scratch, tree)

        initial_version = survivor.generation
        (survivor_root / GHOST["file"]).unlink()
        (survivor_root / GHOST["file"]).parent.rmdir()
        change_root(survivor_root, mutations)
        shift_definition(survivor_root, relative)
        survivor.update()
        stages["positionShiftAndRemoval"] = {"work": survivor.work, "unsupportedTargetRejected": True}
        oracle.reject(lambda: query(survivor, GHOST, offset=ghost_offset))
        historical = query(survivor, GHOST, generation=initial_version, historical=True, offset=ghost_offset)
        if historical != original_ghost:
            raise ValueError("removing a package changed the pinned historical answer")
        independent_check(args, independent, survivor, fixture["queries"])
        for probe, offset, answer in old_queries:
            if query(survivor, probe, generation=initial_version, historical=True, offset=offset) != answer:
                raise ValueError("position shift changed a pinned historical answer")
        if query(survivor, old_queries[0][0])["definition"] == old_queries[0][2]["definition"]:
            raise ValueError("current definition retained its old position")
        release(survivor, initial_version)
        survivor.reject_stale(GHOST, ghost_offset, initial_version, historical=True)
        stages["prunedHistoricalSibling"] = snapshot(args, scratch, tree)

        prior = survivor.generation
        change_config(survivor_root)
        started = time.monotonic_ns()
        survivor.update()
        stages["configurationUpdate"] = {"work": survivor.work, "elapsedMs": (time.monotonic_ns() - started) / 1e6}
        release(survivor, prior)
        change_root(new_root, mutations)
        shift_definition(new_root, relative)
        change_config(new_root)
        newcomer = attach(survivors, args, env, scratch, new_root, "new")
        stages["newCheckout"] = {"work": newcomer.work}
        stages["divergedLivingSiblings"] = snapshot(args, scratch, tree)
        final_answers = [independent_check(args, independent, client, fixture["queries"])
                         for client in (survivor, newcomer)]
        if final_answers[0] != final_answers[1]:
            raise ValueError("matching final checkouts have different semantic results")
        if args.allocator_probe:
            stages["allocatorAfterChurn"] = allocator_probe(args, scratch, tree)
            for client in (survivor, newcomer):
                if independent_check(args, independent, client, fixture["queries"]) != final_answers[0]:
                    raise ValueError("allocator diagnostics changed a live snapshot")
        survivors.close()
        stages["releasedAll"] = snapshot(args, scratch, tree)
        if args.allocator_probe:
            stages["allocatorAfterRelease"] = allocator_probe(args, scratch, tree)
    return stages, final_answers[0]


def fresh(args, scratch, env, independent, roots, fixture, expected):
    started = time.monotonic()
    with measure.product(args, env, scratch, ARM) as tree, ExitStack() as stack:
        clients = [attach(stack, args, env, scratch, root, f"fresh-{i}") for i, root in enumerate(roots, 1)]
        report = snapshot(args, scratch, tree)
        report["wallSecondsIncludingSamples"] = time.monotonic() - started
        for client in clients:
            if independent_check(args, independent, client, fixture["queries"]) != expected:
                raise ValueError("fresh control differs from the post-churn snapshots")
        if args.allocator_probe:
            report["allocator"] = allocator_probe(args, scratch, tree)
        return report


def measure_once(args, scratch):
    fixture = oracle.manifest()["corpora"][args.corpus]
    owned = scratch / "repository"
    owned.mkdir()
    oracle_env = oracle.environment(scratch / "oracle", args.go, args.prepared)
    with checkouts(args.prepared, owned, oracle_env) as roots:
        churned_dir, control_dir = scratch / "churned", scratch / "fresh"
        env = oracle.environment(churned_dir, args.go, churned_dir)
        measure.seed_caches(args.prepared, churned_dir)
        control = oracle.environment(control_dir, args.go, control_dir)
        if args.allocator_probe:
            env["SHARED_INDEX_ALLOCATOR_DIAGNOSTIC"] = "1"
            control["SHARED_INDEX_ALLOCATOR_DIAGNOSTIC"] = "1"
        stages, expected = churn(args, churned_dir, env, oracle_env, roots, fixture)
        measure.seed_caches(args.prepared, control_dir)
        control_stages = fresh(args, control_dir, control, oracle_env, roots[1:], fixture, expected)
    return {"churn": stages, "freshControl": control_stages, "finalOracleDigests": expected}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("corpus", choices=oracle.manifest()["corpora"])
    parser.add_argument("--go", default="go")
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--candidate", type=scale.absolute_program, required=True)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--timeout", type=int, default=600)
    parser.add_argument("--repetitions", type=int, choices=(1, 2, 3), default=2)
    parser.add_argument("--allocator-probe", action="store_true", help="force collection and measure PSS outside decision runs")
    parser.add_argument("--smoke", action="store_true")
    args = parser.parse_args()
    args.layout = "plain"
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    args.prepared = args.prepared.resolve()
    tools = oracle.validate_tools(args, exact=not args.smoke)
    fixture = oracle.verify_prepared(args.prepared, args.corpus)
    build_info = scale.run(args.go, "version", "-m", args.candidate)
    candidate_vcs = dict(line.removeprefix("\tbuild\t").split("=", 1) for line in build_info.splitlines()
                         if line.startswith("\tbuild\tvcs.") and "=" in line)
    raw = {"fixture": fixture, "tools": tools, "candidateSHA256": scale.digest(args.candidate),
           "candidateVCS": candidate_vcs, "harnessSHA256": scale.digest(Path(__file__)),
           "smoke": args.smoke, "allocatorProbe": args.allocator_probe, "observations": []}
    for number in range(args.repetitions):
        with tempfile.TemporaryDirectory(prefix="si-retention-") as scratch:
            row = measure_once(args, Path(scratch).resolve())
        raw["observations"].append(row)
        scale.dump(args.output, raw)
        print(f"retention observation {number + 1} complete", flush=True)


if __name__ == "__main__":
    main()
