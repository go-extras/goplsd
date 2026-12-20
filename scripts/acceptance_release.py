"""Run and verify the semantic gate for a release with standalone ZIPs."""

import argparse
from contextlib import contextmanager
from pathlib import Path
import subprocess
import tempfile

import acceptance_suite as suite
import engine_upgrade_smoke
import release
import scale


@contextmanager
def engine_options(directory, target, revision):
    """Use the retained lifecycle archive and an independently unpacked oracle."""
    if target not in suite.CAMPAIGN_HOSTS:
        raise ValueError("Expected a semantic campaign host")
    slug = target.replace("/", "-")
    native = release.read_json(directory / f"qualification-{slug}.json")
    lifecycle = release.read_json(directory / f"engine-lifecycle-{slug}.json")
    with tempfile.TemporaryDirectory(prefix="campaign-oracle-") as work:
        oracle = Path(work) / "native"
        manifest = release.extract_archive(release.sibling(directory, native["archive"]), native["sha256"], oracle)
        if (native["target"] != target or native["revision"] != revision or manifest["dirty"]
                or manifest["revision"] != revision or target != manifest["goos"] + "/" + manifest["goarch"]):
            raise ValueError("Oracle archive does not match the candidate revision and platform")

        version = manifest["version"]
        archive = release.sibling(directory, release.standalone_name(version, target))
        digest = lifecycle["archiveSHA256"]
        engine = release.verify_archive(archive, digest, engine=True)
        identity = engine_upgrade_smoke.candidate_report(engine, digest, slug, version, revision)
        if any(lifecycle.get(key) != value for key, value in identity.items()):
            raise ValueError("Standalone archive does not match the lifecycle record")
        yield ["--engine", "--archive", str(archive), "--sha256", digest,
               "--oracle-backend", str(oracle / "bin/gopls"),
               "--oracle-backend-manifest", str(oracle / "bin/gopls.manifest.json")]


def run_engine(directory, target, revision, output):
    with engine_options(directory, target, revision) as options:
        return suite.host_run([*options, "--revision", revision, "--output", str(output)])


def verify_host(row, expected, groups, excluded):
    if (not isinstance(row, dict) or row.get("status") != "PASS" or suite.host_identity(row) != expected
            or not isinstance(row.get("corpora"), dict) or row["corpora"].keys() != groups.keys()):
        raise ValueError("Incomplete campaign or mismatched host identity")
    for corpus, part in row["corpora"].items():
        if not isinstance(part, dict) or part.get("status") != "PASS" or suite.host_identity(part) != expected:
            raise ValueError(f"Failed or mismatched semantic campaign for {corpus}")

    cells = row.get("cells")
    required = {f"{profile}/{frontend}" for profiles in groups.values() for profile in profiles
                for frontend in suite.FRONTENDS}
    if not isinstance(cells, dict) or cells.keys() != required:
        raise ValueError("Semantic campaign must include every pinned cell exactly once")
    for name, result in cells.items():
        if name in excluded:
            if result != excluded[name]:
                raise ValueError(f"Unexpected semantic campaign exclusion for {name}")
        elif not isinstance(result, dict) or result.get("status") != "PASS":
            raise ValueError(f"Semantic campaign cell did not pass for {name}")


def manifest_bytes(revision, path):
    return subprocess.check_output(["git", "show", f"{revision}:{path.relative_to(release.ROOT).as_posix()}"],
                                   cwd=release.ROOT)


def frozen_inputs(revision):
    # Staging may run from a newer default branch. Use the same files at
    # collection and staging, even if a later commit changes a profile.
    with tempfile.TemporaryDirectory(prefix="campaign-pins-") as directory:
        digests = {}
        for field, path in suite.campaign_manifests().items():
            pinned = Path(directory) / path.name
            pinned.write_bytes(manifest_bytes(revision, path))
            digests[field] = scale.manifest_entry_digests(pinned)
        return scale.read_manifest(Path(directory) / suite.acceptance_profiles.PROFILES.name), digests


def verify_pair(native, engine, revision, packages, standalone, archives):
    """Check both aggregate reports against the pinned catalog and verified ZIPs."""
    catalog, digests = frozen_inputs(revision)
    profiles = suite.matrix(catalog, None)
    groups = suite.profiles_by_corpus(profiles)
    bindings = suite.corpus_bindings(groups, digests)
    excluded = suite.excluded_cells(catalog, profiles, suite.FRONTENDS)
    for summary, arm in ((native, None), (engine, suite.ENGINE_ARM)):
        if (not isinstance(summary, dict) or summary.get("scope") != f"{arm or 'native'} host semantic matrix"
                or summary.get("arm") != arm or summary.get("status") != "PASS"
                or summary.get("candidateRevision") != revision or summary.get("matrixJobResult") != "success"
                or not isinstance(summary.get("hosts"), dict) or summary["hosts"].keys() != set(suite.CAMPAIGN_HOSTS)
                or any(summary.get(name) != values for name, values in bindings.items())):
            raise ValueError("Expected successful native and standalone semantic campaigns on the frozen inputs")

    for host in suite.CAMPAIGN_HOSTS:
        expected = packages[host]
        verify_host(native["hosts"][host], expected, groups, excluded)
        package = standalone[host]
        candidate = dict(expected, archiveSHA256=archives[package["archive"]], candidateSHA256=package["brokerSHA256"])
        verify_host(engine["hosts"][host], candidate, groups, excluded)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", type=Path, required=True)
    parser.add_argument("--target", required=True, choices=[host.replace("/", "-") for host in suite.CAMPAIGN_HOSTS])
    parser.add_argument("--revision", required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    return run_engine(args.directory, args.target.replace("-", "/"), args.revision, args.output)


if __name__ == "__main__":
    raise SystemExit(main())
