#!/usr/bin/env python3
"""Restart the jobs of a failed CI run that never got a machine.

GitHub cancels a job if no hosted runner takes it for some time. Such a job has
no runner and no steps. A run with any other failure stays as it is.
"""

import argparse
import json
import subprocess

AGGREGATE = "CI"  # Fails only because it needs the other jobs.
MAX_ATTEMPTS = 10


def unserved(jobs):
    """Return the names of the jobs without a machine, or none after a real failure."""
    names = []
    for job in jobs:
        if job["conclusion"] in ("success", "skipped", "neutral") or job["name"] == AGGREGATE:
            continue
        if job["conclusion"] != "cancelled" or job["runner_name"] or job["steps"]:
            return []
        names.append(job["name"])
    return names


def group(run):
    """Return what tells the concurrency groups of the runs of one branch apart.

    A pull request has a group of its own. All other events share the branch.
    """
    return run["event"] == "pull_request", run["head_repository"]["id"]


def decide(run, runs, jobs):
    """Return the jobs to restart and the reason for the decision.

    The argument runs has the last runs of the same workflow and branch.
    """
    if run["conclusion"] != "failure":
        return [], f"the run ended with {run['conclusion']}"
    if run["run_attempt"] >= MAX_ATTEMPTS:
        return [], f"this was attempt {run['run_attempt']}"
    # A restart takes the place of the newer run in its concurrency group.
    if any(other["id"] > run["id"] and group(other) == group(run) for other in runs):
        return [], "there is a newer run"
    names = unserved(jobs)
    return names, "no machine took these jobs" if names else "a job really failed"


def api(path, *arguments):
    result = subprocess.run(["gh", "api", path, *arguments], check=True, capture_output=True, text=True)
    return json.loads(result.stdout) if result.stdout.strip() else None


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("repository", help="as in owner/name")
    parser.add_argument("run", type=int, help="the ID of a completed run")
    parser.add_argument("--dry-run", action="store_true", help="only print the decision")
    options = parser.parse_args()
    actions = f"repos/{options.repository}/actions"
    run = api(f"{actions}/runs/{options.run}")
    runs = api(f"{actions}/workflows/{run['workflow_id']}/runs", "--method", "GET", "--raw-field", f"branch={run['head_branch']}",
               "--raw-field", "per_page=100")["workflow_runs"]
    jobs = api(f"{actions}/runs/{options.run}/jobs?per_page=100")
    if jobs["total_count"] > len(jobs["jobs"]):
        raise SystemExit("the run has more than 100 jobs")
    names, reason = decide(run, runs, jobs["jobs"])
    print(f"{'Restart' if names else 'Leave'} run {options.run}: {reason}")
    for name in names:
        print(f"  {name}")
    if names and not options.dry_run:
        api(f"{actions}/runs/{options.run}/rerun-failed-jobs", "--method", "POST")


if __name__ == "__main__":
    main()
