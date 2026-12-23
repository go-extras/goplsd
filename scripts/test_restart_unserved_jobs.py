import unittest

import restart_unserved_jobs as restart


def job(name, conclusion, runner="", steps=()):
    return {"name": name, "conclusion": conclusion, "runner_name": runner, "steps": list(steps)}


LOST = job("Test (macos-15)", "cancelled")
AGGREGATE = job("CI", "failure", "GitHub Actions 1", [{"name": "Require every gate to succeed"}])
PASSED = job("Test (ubuntu-24.04)", "success", "GitHub Actions 2", [{"name": "Run"}])


class DecisionTests(unittest.TestCase):
    def decide(self, *jobs, newest=7, **run):
        return restart.decide({"id": 7, "conclusion": "failure", "run_attempt": 1, **run}, newest, jobs)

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
        self.assertEqual(self.decide(LOST, AGGREGATE, newest=8)[0], [])
        self.assertEqual(self.decide(LOST, AGGREGATE, newest=None)[0], [])
        self.assertEqual(self.decide(LOST, AGGREGATE, run_attempt=restart.MAX_ATTEMPTS)[0], [])
        self.assertNotEqual(self.decide(LOST, AGGREGATE, run_attempt=restart.MAX_ATTEMPTS - 1)[0], [])


if __name__ == "__main__":
    unittest.main()
