import unittest

import restart_unserved_jobs as restart


def job(name, conclusion, runner="", steps=()):
    return {"name": name, "conclusion": conclusion, "runner_name": runner, "steps": list(steps)}


LOST = job("Test (macos-15)", "cancelled")
AGGREGATE = job("CI", "failure", "GitHub Actions 1", [{"name": "Require every gate to succeed"}])
PASSED = job("Test (ubuntu-24.04)", "success", "GitHub Actions 2", [{"name": "Run"}])


class DecisionTests(unittest.TestCase):
    def decide(self, *jobs, others=(), **run):
        run = {"id": 7, "event": "push", "head_repository": {"id": 1}, "conclusion": "failure", "run_attempt": 1, **run}
        return restart.decide(run, [run, *others], jobs)

    def test_restarts_only_jobs_without_a_machine(self):
        self.assertEqual(self.decide(PASSED, LOST, job("Gates", "skipped"), AGGREGATE), (["Test (macos-15)"], "no machine took these jobs"))

    def test_leaves_a_run_with_a_real_failure(self):
        steps = [{"name": "Run"}]
        for name, other in {
            "failed": job("Lint", "failure", "GitHub Actions 3", steps),
            "ended by its time limit": job("Lint", "cancelled", "GitHub Actions 3", steps),
            "time limit": job("Lint", "timed_out", "GitHub Actions 3", steps),
            "invalid workflow": job("Lint", "startup_failure"),
        }.items():
            with self.subTest(name):
                self.assertEqual(self.decide(LOST, other, AGGREGATE), ([], "a job really failed"))
        self.assertEqual(self.decide(PASSED, AGGREGATE)[0], [])

    def test_leaves_other_runs(self):
        # A run that a newer commit canceled also has jobs without a machine.
        self.assertEqual(self.decide(LOST, conclusion="cancelled")[0], [])
        self.assertEqual(self.decide(LOST, AGGREGATE, run_attempt=restart.MAX_ATTEMPTS)[0], [])
        self.assertNotEqual(self.decide(LOST, AGGREGATE, run_attempt=restart.MAX_ATTEMPTS - 1)[0], [])

    def test_leaves_a_run_with_a_newer_one_in_its_group(self):
        def other(number, event, repository=1):
            return {"id": number, "event": event, "head_repository": {"id": repository}}

        for event, newer, restarted in (
            ("push", other(8, "push"), False),
            ("push", other(8, "workflow_dispatch"), False),
            ("push", other(6, "push"), True),
            ("push", other(8, "pull_request"), True),
            ("pull_request", other(8, "pull_request"), False),
            ("pull_request", other(8, "pull_request", repository=2), True),
        ):
            with self.subTest(event=event, newer=newer):
                self.assertEqual(bool(self.decide(LOST, AGGREGATE, event=event, others=[newer])[0]), restarted)


if __name__ == "__main__":
    unittest.main()
