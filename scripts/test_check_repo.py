"""Regression fixtures for checks that protect repository guidance."""

from pathlib import Path
import tempfile
import unittest

import check_repo


class GuidanceChecks(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.skill = self.root / ".agents/skills/example/SKILL.md"
        self.skill.parent.mkdir(parents=True)
        self.skill.write_text(
            '---\nname: example\ndescription: "Use when investigating a failing fixture."\n---\n\n# Example\n\nInspect the failing fixture.\n',
            encoding="utf-8",
        )
        (self.root / "AGENTS.md").write_text(
            "# Guidance\n\n[Example](.agents/skills/example/SKILL.md)\n", encoding="utf-8"
        )
        (self.root / "CLAUDE.md").write_text("@AGENTS.md\n", encoding="utf-8")

    def test_valid_guidance_and_code_example(self):
        (self.root / "README.md").write_text(
            "# Example\n\n```markdown\n[Example](not-a-real-file)\n```\n",
            encoding="utf-8",
        )
        self.assertEqual(check_repo.validate(self.root), [])

    def test_skill_name_must_match_directory(self):
        text = self.skill.read_text(encoding="utf-8").replace("name: example", "name: wrong")
        self.skill.write_text(text, encoding="utf-8")
        self.assertTrue(any("must match directory" in error for error in check_repo.validate(self.root)))

    def test_missing_skill_routing_is_rejected(self):
        (self.root / "AGENTS.md").write_text("# Guidance\n", encoding="utf-8")
        self.assertTrue(any("routing table" in error for error in check_repo.validate(self.root)))

    def test_skill_route_inside_code_example_is_rejected(self):
        (self.root / "AGENTS.md").write_text(
            "# Guidance\n\n```markdown\n[Example](.agents/skills/example/SKILL.md)\n```\n",
            encoding="utf-8",
        )
        self.assertTrue(any("routing table" in error for error in check_repo.validate(self.root)))

    def test_nested_markdown_example_is_not_a_live_link(self):
        (self.root / "README.md").write_text(
            "# Example\n\n````markdown\n```text\n[Example](not-a-real-file.md)\n```\n````\n",
            encoding="utf-8",
        )
        self.assertEqual(check_repo.validate(self.root), [])

    def test_inline_code_delimiters_hide_only_complete_examples(self):
        examples = [
            "Use ``[Example](missing.md)`` with [guidance](AGENTS.md).",
            "Use ```[Example](missing.md)``` with [guidance](AGENTS.md).",
            "Use ``a ` character and [Example](missing.md)``.",
            "Use ``an example\n[Example](missing.md)\non several lines``.",
        ]
        for example in examples:
            with self.subTest(example=example):
                (self.root / "README.md").write_text(example + "\n", encoding="utf-8")
                self.assertEqual(check_repo.validate(self.root), [])

    def test_live_links_survive_inline_code_removal(self):
        examples = [
            "Use ``[Example](ignored.md)`` then [Live](missing.md).",
            "Unmatched ``[Live](missing.md)` delimiter.",
            r"Escaped \`[Live](missing.md)\` delimiters.",
        ]
        for example in examples:
            with self.subTest(example=example):
                (self.root / "README.md").write_text(example + "\n", encoding="utf-8")
                self.assertTrue(any("missing.md" in error for error in check_repo.validate(self.root)))

    def test_inline_example_does_not_provide_a_skill_route(self):
        (self.root / "AGENTS.md").write_text(
            "Example: ``[Example](.agents/skills/example/SKILL.md)``.\n", encoding="utf-8"
        )
        self.assertTrue(any("routing table" in error for error in check_repo.validate(self.root)))

    def test_missing_or_outside_local_link_is_rejected(self):
        (self.root / "README.md").write_text(
            "[Missing](missing.md)\n[Outside](../outside.md)\n", encoding="utf-8"
        )
        errors = check_repo.validate(self.root)
        self.assertTrue(any("missing local link" in error for error in errors))
        self.assertTrue(any("escapes repository" in error for error in errors))

    def test_moving_action_tag_is_rejected(self):
        workflow = self.root / ".github/workflows/ci.yml"
        workflow.parent.mkdir(parents=True)
        workflow.write_text("jobs:\n  check:\n    steps:\n      - uses: actions/checkout@v7\n", encoding="utf-8")
        self.assertTrue(any("full commit SHA" in error for error in check_repo.validate(self.root)))
        workflow.write_text(
            "jobs:\n  check:\n    steps:\n      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1\n",
            encoding="utf-8",
        )
        self.assertEqual(check_repo.validate(self.root), [])

    def workflow_errors(self, text):
        workflow = self.root / ".github/workflows/ci.yml"
        workflow.parent.mkdir(parents=True, exist_ok=True)
        workflow.write_text(text, encoding="utf-8")
        return check_repo.validate(self.root)

    def test_quoted_and_flow_style_action_keys_are_checked(self):
        examples = [
            'jobs:\n  check:\n    steps:\n      - "uses": actions/checkout@v7\n',
            "jobs: {check: {steps: [{ 'uses': 'actions/checkout@v7' }]}}\n",
            'jobs:\n  check:\n    "uses": org/repo/.github/workflows/check.yml@main\n',
        ]
        for example in examples:
            with self.subTest(example=example):
                self.assertTrue(any("full commit SHA" in error for error in self.workflow_errors(example)))

    def test_duplicate_workflow_keys_are_rejected(self):
        examples = [
            'jobs:\n  check:\n    steps:\n      - uses: ./one\n        "uses": ./two\n',
            'jobs: {}\n"jobs": {}\n',
            'on: push\n"on": pull_request\njobs: {}\n',
        ]
        for example in examples:
            with self.subTest(example=example):
                self.assertTrue(any("duplicate" in error for error in self.workflow_errors(example)))

    def test_yaml_syntax_errors_and_merge_keys_are_rejected(self):
        for example in ["jobs: [\n", "jobs: {check: {<<: {uses: org/repo@main}}}\n"]:
            with self.subTest(example=example):
                self.assertTrue(any("YAML" in error for error in self.workflow_errors(example)))

    def test_pinned_aliases_and_local_actions_are_accepted(self):
        self.assertEqual(self.workflow_errors(
            "on: push\njobs:\n  check:\n    steps:\n"
            "      - uses: &checkout actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1\n"
            "      - uses: *checkout\n"
            "      - {uses: './.github/actions/local'}\n"
            "  reuse:\n    uses: ./.github/workflows/local.yml\n"
        ), [])

    def test_run_strings_are_not_action_references(self):
        self.assertEqual(self.workflow_errors(
            "jobs:\n  check:\n    env: {uses: ordinary-value}\n    steps:\n"
            "      - run: |\n          uses: not-an-action@main\n"
        ), [])

    def test_invalid_description_and_size_budget(self):
        self.skill.write_text(
            "---\nname: example\ndescription: 12\n---\n" + "x" * check_repo.SKILL_LIMIT,
            encoding="utf-8",
        )
        errors = check_repo.validate(self.root)
        self.assertTrue(any("description must" in error for error in errors))
        self.assertTrue(any("skill budget" in error for error in errors))


if __name__ == "__main__":
    unittest.main()
