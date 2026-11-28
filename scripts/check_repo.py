#!/usr/bin/env python3
"""Validate local agent guidance and repository links without network access.

This repository deliberately uses a small YAML subset for skill frontmatter:
an unquoted name and a JSON-quoted description. This keeps the check dependency
free; it is a repository convention, not a general Agent Skills YAML parser.
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path
import re
import sys
from urllib.parse import unquote, urlsplit


SKILL_LIMIT = 5 * 1024
ENTRY_LIMIT = 5 * 1024
CATALOG_LIMIT = 4 * 1024
IGNORED_DIRS = {".git", ".cache", ".tools", "bin", "dist", "__pycache__", ".venv"}
LINK = re.compile(r"\[[^\]\n]*\]\(([^\s)]+)(?:\s+\"[^\"]*\")?\)")


def markdown_text(text: str) -> str:
    """Remove fenced and inline examples before checking Markdown links."""
    result = []
    fence = None
    for line in text.splitlines():
        if fence is not None:
            marker, length = fence
            if re.fullmatch(r" {0,3}" + re.escape(marker) + "{" + str(length) + r",}[ \t]*", line):
                fence = None
            continue
        match = re.match(r"^ {0,3}(`{3,}|~{3,})(.*)$", line)
        if match:
            marker = match.group(1)
            if marker[0] != "`" or "`" not in match.group(2):
                fence = (marker[0], len(marker))
                continue
        result.append(re.sub(r"`[^`]*`", "", line))
    return "\n".join(result)


def check_links(root: Path, path: Path, text: str) -> list[str]:
    errors = []
    for match in LINK.finditer(markdown_text(text)):
        target = match.group(1)
        url = urlsplit(target)
        if url.scheme or target.startswith("#"):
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
    for match in LINK.finditer(markdown_text(entry_text)):
        target = urlsplit(match.group(1))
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
            for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
                match = re.match(r"^\s*(?:-\s*)?uses:\s*[\"']?([^\s\"'#]+)", line)
                if match and not match.group(1).startswith("./"):
                    if not re.fullmatch(r"[^@]+@[a-f0-9]{40}", match.group(1)):
                        errors.append(f"{path.relative_to(root)}:{number}: action must use a full commit SHA")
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
