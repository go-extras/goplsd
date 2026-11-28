#!/usr/bin/env python3
"""Validate local agent guidance and repository links without network access.

Skill frontmatter uses a repository-specific two-field convention. Markdown
links and GitHub workflow mappings are inspected through their syntax parsers.
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path
import re
import sys
from urllib.parse import unquote, urlsplit

from markdown_it import MarkdownIt
import yaml


SKILL_LIMIT = 5 * 1024
ENTRY_LIMIT = 5 * 1024
CATALOG_LIMIT = 4 * 1024
IGNORED_DIRS = {".git", ".cache", ".tools", "bin", "dist", "__pycache__", ".venv"}
MARKDOWN = MarkdownIt("commonmark")


def markdown_links(text: str, *, images: bool = True):
    """Yield actual Markdown destinations, excluding inline and block code."""
    for block in MARKDOWN.parse(text):
        for token in block.children or ():
            if token.type == "link_open":
                yield token.attrGet("href")
            elif images and token.type == "image":
                yield token.attrGet("src")


class WorkflowLoader(yaml.BaseLoader):
    """Read only strings/containers, preserving keys such as YAML 1.2's on."""

    def construct_mapping(self, node, deep=False):
        result = {}
        for key_node, value_node in node.value:
            if not isinstance(key_node, yaml.ScalarNode):
                raise yaml.constructor.ConstructorError(
                    None, None, "workflow keys must be scalars", key_node.start_mark
                )
            key = self.construct_object(key_node, deep=deep)
            if key in result:
                raise yaml.constructor.ConstructorError(
                    None, None, f"duplicate workflow key: {key}", key_node.start_mark
                )
            if key == "<<":
                raise yaml.constructor.ConstructorError(
                    None, None, "YAML merge keys are not supported in workflows", key_node.start_mark
                )
            result[key] = self.construct_object(value_node, deep=deep)
        return result


def check_workflow(root: Path, path: Path) -> list[str]:
    label = path.relative_to(root)
    try:
        workflow = yaml.load(path.read_text(encoding="utf-8"), Loader=WorkflowLoader)
    except yaml.YAMLError as error:
        return [f"{label}: invalid workflow YAML: {error}"]
    if not isinstance(workflow, dict) or not isinstance(workflow.get("jobs"), dict):
        return [f"{label}: workflow jobs must be a mapping"]

    errors = []

    def check_reference(mapping, location):
        if "uses" not in mapping:
            return
        reference = mapping["uses"]
        if isinstance(reference, str) and reference.startswith("./"):
            return
        if not isinstance(reference, str) or not re.fullmatch(r"[^@]+@[a-f0-9]{40}", reference):
            errors.append(f"{label}:{location}: action must use a full commit SHA")

    for name, job in workflow["jobs"].items():
        if not isinstance(job, dict):
            errors.append(f"{label}:jobs.{name}: job must be a mapping")
            continue
        check_reference(job, f"jobs.{name}")
        steps = job.get("steps", [])
        if not isinstance(steps, list):
            errors.append(f"{label}:jobs.{name}: steps must be a sequence")
            continue
        for index, step in enumerate(steps):
            if not isinstance(step, dict):
                errors.append(f"{label}:jobs.{name}.steps[{index}]: step must be a mapping")
                continue
            check_reference(step, f"jobs.{name}.steps[{index}]")
    return errors


def check_links(root: Path, path: Path, text: str) -> list[str]:
    errors = []
    for target in markdown_links(text):
        url = urlsplit(target)
        if url.scheme or url.netloc or target.startswith("#"):
            continue
        destination = (path.parent / unquote(url.path)).resolve()
        if not destination.is_relative_to(root):
            errors.append(f"{path.relative_to(root)}: local link escapes repository: {target}")
        elif not destination.exists():
            errors.append(f"{path.relative_to(root)}: missing local link: {target}")
    return errors


def read_skill(path: Path) -> tuple[str, str]:
    text = path.read_text(encoding="utf-8")
    match = re.match(r"\A---\nname: ([a-z0-9-]+)\ndescription: (.+)\n---\n", text)
    if not match:
        raise ValueError("expected name and JSON-quoted description frontmatter")
    name, encoded = match.groups()
    description = json.loads(encoded)
    if len(name) > 64 or name.startswith("-") or name.endswith("-") or "--" in name:
        raise ValueError("invalid skill name")
    if name != path.parent.name:
        raise ValueError("skill name must match directory")
    if not isinstance(description, str) or not 1 <= len(description) <= 1024:
        raise ValueError("description must contain 1–1024 characters")
    if not text[match.end():].strip():
        raise ValueError("skill body is empty")
    return name, description


def validate(root: Path) -> list[str]:
    root = root.resolve()
    errors = []
    entry = root / "AGENTS.md"
    adapter = root / "CLAUDE.md"
    for path in (entry, adapter):
        if not path.is_file():
            errors.append(f"missing {path.name}")
        elif path.stat().st_size > ENTRY_LIMIT:
            errors.append(f"{path.name}: exceeds {ENTRY_LIMIT}-byte entry budget")
    if adapter.is_file() and adapter.read_text(encoding="utf-8").strip() != "@AGENTS.md":
        errors.append("CLAUDE.md must import @AGENTS.md without duplicating instructions")

    skills = sorted((root / ".agents" / "skills").glob("*/SKILL.md"))
    if not skills:
        errors.append("no repository skills found")
    catalog_bytes = 0
    names = set()
    entry_text = entry.read_text(encoding="utf-8") if entry.is_file() else ""
    routes = set()
    for destination in markdown_links(entry_text, images=False):
        target = urlsplit(destination)
        if not target.scheme and not target.netloc:
            routes.add((root / unquote(target.path)).resolve())
    for path in skills:
        label = path.relative_to(root)
        if path.stat().st_size > SKILL_LIMIT:
            errors.append(f"{label}: exceeds {SKILL_LIMIT}-byte skill budget")
        try:
            name, description = read_skill(path)
        except ValueError as error:
            errors.append(f"{label}: {error}")
            continue
        if name in names:
            errors.append(f"{label}: duplicate skill name {name}")
        names.add(name)
        catalog_bytes += len((name + description).encode("utf-8"))
        if path.resolve() not in routes:
            errors.append(f"{label}: missing from AGENTS.md routing table")
    if catalog_bytes > CATALOG_LIMIT:
        errors.append(f"skill metadata exceeds {CATALOG_LIMIT}-byte catalog budget")

    for path in root.rglob("*.md"):
        if any(part in IGNORED_DIRS for part in path.relative_to(root).parts):
            continue
        errors.extend(check_links(root, path, path.read_text(encoding="utf-8")))

    for pattern in ("*.yml", "*.yaml"):
        for path in (root / ".github" / "workflows").glob(pattern):
            errors.extend(check_workflow(root, path))
    return errors


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path(__file__).resolve().parents[1])
    args = parser.parse_args()
    errors = validate(args.root)
    if errors:
        for error in errors:
            print(error, file=sys.stderr)
        return 1
    print("Repository guidance, local links, and workflow action pins are valid.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
