"""The frozen scenario of the worktree demo: its plan, its edits and its answer checks.

Nothing here starts a process. Both arms execute the same plan. See docs/demo.md.
"""

import json
import re

OUTCOMES = ("ok", "wrong", "stale", "foreign", "refused", "timeout", "transport", "skipped")
IDENTICAL = "identical"


def probes(manifest, selection):
    known = {probe["id"]: probe for probe in manifest["probes"]}
    names = list(known) if selection == "all" else selection
    if missing := [name for name in names if name not in known]:
        raise ValueError(f"unknown demo probes: {missing}")
    return names


class Plan:
    """Expand the stages into steps and give every request, attachment and edit an identity."""

    def __init__(self, manifest):
        self.manifest = manifest
        self.steps = []
        self.tasks = []
        self.active = []
        self.attached = {}  # tree -> variant on disk when it attaches
        self.variants = {}  # tree -> current variant while the plan expands
        for stage in manifest["stages"]:
            for step in stage["steps"]:
                self.steps.extend(self.expand(stage["id"], step))
        self.trees = max(self.attached)
        if sorted(self.attached) != list(range(1, self.trees + 1)):
            raise ValueError("demo worktrees must attach once each, without a gap")

    def task(self, stage, kind, tree=None, **fields):
        task = dict(id=len(self.tasks) + 1, stage=stage, kind=kind, tree=tree, **fields)
        self.tasks.append(task)
        return task

    def request(self, stage, tree, probe, group):
        return self.task(stage, "query", tree, probe=probe, variant=self.variants[tree], group=group)

    def trees_of(self, selection):
        trees = list(self.active) if selection == "active" else list(selection)
        if missing := [tree for tree in trees if tree not in self.active]:
            raise ValueError(f"demo queries worktrees that are not attached: {missing}")
        return trees

    def attach(self, stage, tree, variant=IDENTICAL):
        if tree in self.attached:
            raise ValueError(f"demo worktree {tree} attaches twice")
        if variant != IDENTICAL and variant not in self.manifest["variants"]:
            raise ValueError(f"unknown demo variant: {variant}")
        self.attached[tree] = self.variants[tree] = variant
        self.active.append(tree)
        first = self.manifest["probes"][0]["id"]
        return {"kind": "attach", "stage": stage, "tree": tree, "variant": variant,
                "task": self.task(stage, "attach", tree, variant=variant),
                "first": self.request(stage, tree, first, "first")}

    def queries(self, stage, trees, names, repeat, group):
        # Every client sends its own requests in order. The clients run side by side
        # and start at different symbols.
        lanes = []
        for position, tree in enumerate(trees):
            shift = position % len(names)
            order = names[shift:] + names[:shift]
            lanes.append([self.request(stage, tree, name, group) for _ in range(repeat) for name in order])
        return {"kind": "queries", "stage": stage, "lanes": lanes}

    def expand(self, stage, step):
        kind = step["kind"]
        if kind == "start":
            return [{"kind": "start", "stage": stage, "task": self.task(stage, "start")}]
        if kind == "attach":
            return [self.attach(stage, tree, step.get("variant", IDENTICAL)) for tree in step["trees"]]
        if kind == "queries":
            trees = self.trees_of(step["trees"])
            return [self.queries(stage, trees, probes(self.manifest, step["probes"]), step["repeat"],
                                 "single" if len(trees) == 1 else "concurrent")]
        if kind == "edit":
            tree, variant = step["tree"], step["variant"]
            self.trees_of([tree])
            base = self.manifest["variants"][variant].get("base", IDENTICAL)
            if self.variants[tree] != base:
                raise ValueError(f"demo edit {variant} needs {base}, worktree {tree} has {self.variants[tree]}")
            self.variants[tree] = variant
            return [{"kind": "edit", "stage": stage, "tree": tree, "variant": variant,
                     "task": self.task(stage, "edit", tree, variant=variant)}]
        if kind == "grow":
            names, out = probes(self.manifest, step["probes"]), []
            for tree in range(step["from"], step["to"] + 1):
                out.append(self.attach(stage, tree, step.get("variants", {}).get(str(tree), IDENTICAL)))
                out.append(self.queries(stage, [tree], names, 1, "single"))
                rounds = step["milestoneRounds"] if tree in step["milestones"] else step["round"]
                out.append(self.queries(stage, list(self.active), names, rounds, "concurrent"))
            return out
        if kind == "background":
            names = probes(self.manifest, "all")
            lanes = [[self.request(stage, tree, names[(position + number) % len(names)], "background")
                      for number in range(step["count"])] for position, tree in enumerate(self.trees_of(step["trees"]))]
            during = []
            for inner in step["during"]:
                # Every inner step waits for the one before it, and for its own time.
                items = self.expand(stage, inner)
                items[0]["delayMs"] = inner.get("delayMs", 0)
                during.extend(items)
            busy = {lane[0]["tree"] for lane in lanes}
            if busy & {item["tree"] for item in during if item["kind"] == "edit"}:
                raise ValueError("a background client of this demo step asks about a worktree that is edited")
            return [{"kind": "background", "stage": stage, "lanes": lanes, "periodMs": step["periodMs"], "during": during}]
        raise ValueError(f"unknown demo step: {kind}")


def control(manifest, case):
    """The manifest of one control run. The last worktree joins with the variant of the case, or not at all."""
    plan = manifest["controls"]
    variant, stages = plan["cases"][case], json.loads(json.dumps(plan["stages"]))
    during = [step for stage in stages for outer in stage["steps"] for step in outer.get("during", ())]
    if [step["trees"] for step in during] != [[plan["joining"]]] * len(during) or not during or during[0]["kind"] != "attach":
        raise ValueError("a demo control must attach one worktree and ask only about it")
    during[0]["variant"] = variant
    if variant is None:
        for stage in stages:
            for outer in stage["steps"]:
                if "during" in outer:
                    outer["during"] = []
    return dict(manifest, stages=stages)


def edits(manifest, variant, tree):
    """Return the replacements of one variant without those of its base."""
    if variant == IDENTICAL:
        return []
    return [dict(edit, new=edit["new"].replace("{tree}", str(tree))) for edit in manifest["variants"][variant]["edits"]]


def lineage(manifest, variant):
    """List a variant and its bases, oldest first."""
    chain = []
    while variant != IDENTICAL:
        chain.insert(0, variant)
        variant = manifest["variants"][variant].get("base", IDENTICAL)
    return [IDENTICAL, *chain]


def apply(root, manifest, variant, tree):
    """Replace each pinned text once and return the changed paths."""
    changed = []
    for edit in edits(manifest, variant, tree):
        path = root / edit["file"]
        text = path.read_text(encoding="utf-8")
        if text.count(edit["old"]) != 1:
            raise ValueError(f"the demo edit {variant} does not match {edit['file']} exactly once")
        path.write_text(text.replace(edit["old"], edit["new"]), encoding="utf-8")
        if path not in changed:
            changed.append(path)
    return changed


def point(root, probe):
    """Return the byte offset, line and UTF-16 column of the probed declaration."""
    data = (root / probe["file"]).read_bytes()
    anchor = probe["anchor"].encode()
    if data.count(anchor) != 1:
        raise ValueError(f"the demo anchor of {probe['id']} is not unique")
    offset = data.index(anchor) + anchor.index(probe["token"].encode())
    line = data.count(b"\n", 0, offset)
    column = data[data.rfind(b"\n", 0, offset) + 1:offset].decode()
    return offset, line, len(column.encode("utf-16-le")) // 2


REFERENCE = re.compile(r"^Located in the file: (.+)\nThe reference is located on line (\d+), ", re.MULTILINE)
COUNT = re.compile(r"^The object has (\d+) references\.")


def native_references(text):
    """Read the locations from the text of gopls's go_symbol_references: paths and lines only."""
    count = COUNT.match(text)
    found = [(path, int(line) - 1) for path, line in REFERENCE.findall(text)]
    if not count or int(count[1]) != len(found):
        raise ValueError("the reference list is incomplete")
    return found


def relative(root, path):
    prefix = root.as_posix() + "/"
    return path[len(prefix):] if path.startswith(prefix) else None


def judge(answer, variant, probe, expected, manifest):
    """Classify an answer of [file or None, line, ...] rows against the frozen answers.

    A None file lies outside the queried worktree. Rows may carry only a prefix
    of the frozen position: file and line for the text answers of gopls.
    """
    if any(row[0] is None for row in answer):
        return "foreign"
    width = len(answer[0]) if answer else 2
    rows = sorted(map(tuple, answer))

    def matches(name):
        return rows == sorted(tuple(row[:width]) for row in expected[name][probe])

    if matches(variant):
        return "ok"
    if any(matches(name) for name in lineage(manifest, variant)[:-1]):
        return "stale"
    return "wrong"


def compare_scope(manifest, expected):
    """Refuse frozen answers that cannot show freshness or completeness."""
    names = {IDENTICAL, *manifest["variants"]}
    if set(expected) != names:
        raise ValueError("the frozen answers do not cover the demo variants")
    for name, answers in expected.items():
        if set(answers) != {probe["id"] for probe in manifest["probes"]} or not all(answers.values()):
            raise ValueError(f"the frozen answers of {name} are incomplete")
    if not any(expected[name] != expected[IDENTICAL] for name in manifest["variants"]):
        raise ValueError("no demo edit changes an answer")
