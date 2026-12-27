import unittest

import quickstart_check


class QuickStartTests(unittest.TestCase):
    def test_reads_the_commands_of_the_readme(self):
        script, client = quickstart_check.quick_start((quickstart_check.ROOT / "README.md").read_text(encoding="utf-8"))
        self.assertEqual(client["args"], ["mcp", "--auto-project", "--multi", "--resilient"])
        host = quickstart_check.for_host(script, "linux_arm64")
        self.assertIn(" t=linux_arm64\n", host)
        self.assertIn("goplsd daemon start\n", host)
        self.assertIn('export PATH="$HOME/.local/bin:$PATH"\n', host)
        local = quickstart_check.for_host(script, "linux_arm64", quickstart_check.ROOT)
        self.assertNotIn("https://", local)
        self.assertEqual(local.count(quickstart_check.ROOT.as_uri()), 2)

    def test_refuses_a_script_without_a_download(self):
        with self.assertRaises(ValueError):
            quickstart_check.for_host("v=v1.0.0 t=linux_amd64\n", "linux_arm64")

    def test_repeats_a_partial_answer(self):
        answers = iter(["PARTIAL ANSWER", "PARTIAL ANSWER", "greet"])
        limits = []

        def question(timeout):
            limits.append(timeout)
            return next(answers)

        self.assertEqual(quickstart_check.ask_until_complete(question, 60, pause=0), "greet")
        self.assertEqual(len(limits), 3)
        self.assertLess(max(limits), 60.01)  # The difference of two times can be rounded up.
        # At the end of the time, the last answer counts.
        self.assertEqual(quickstart_check.ask_until_complete(lambda timeout: "PARTIAL ANSWER", 0), "PARTIAL ANSWER")

if __name__ == "__main__":
    unittest.main()
