"""Replay the frozen body, exported signature, syntax failure and repair in one editor."""

import hashlib
from pathlib import Path
import re
import time

from acceptance_verdict import metric, require
import oracle_test_scope
import scale
import shared_index_oracle as oracle
from steady_mix import digest, package_of


MANIFEST = oracle.BASE_MANIFEST.parents[1] / "qualification/steady-mix/edits.json"
STATES = ("base", "body", "api", "syntax", "repair")
GOPLS = "golang.org/x/tools/gopls"
# The upstream release that the embedded engine is based on. The native arm
# still runs an older one, and a release can add its own diagnostics.
ENGINE_RELEASE = {"version": "v0.25.0", "moduleSum": "h1:BF5h3/yaq+++w+mMRlp1Iggdt7sgCRrCIXoWAcgises="}


def recipe(corpus):
    plan = scale.read_manifest(MANIFEST)
    require(plan["format"] == 1, "unknown edit plan")
    return dict(plan["corpora"][corpus], syntaxSuffix=plan["syntaxSuffix"])


def diagnostic_files(plan, state):
    # The body-only step probes its own package and checks the signature at one caller.
    return [plan["file"]] + ([] if state == "body" else plan["reverseDependents"])


def check_closure(plan, root, packages):
    """Match the pinned production probes to Go's actual transitive reverse imports."""
    module = plan["module"]
    workspace = {name: package for name, package in packages.items() if not package.get("DepOnly")}
    require(all((p.get("Module") or {}).get("Path") == module for p in workspace.values()),
            "unexpected module in the edit workspace")
    changed = module + "/" + package_of(plan["file"])
    closure = {changed}
    while True:
        importers = {name for name, p in workspace.items() if closure.intersection(p.get("Imports", ()))}
        if importers <= closure:
            break
        closure.update(importers)
    probes = diagnostic_files(plan, "api")
    names = [module + "/" + package_of(path) for path in probes]
    require(set(names) == closure and len(names) == len(closure) and closure <= workspace.keys(),
            "edit probes do not cover the exact reverse dependency closure")
    for name, path in zip(names, probes):
        pkg = workspace[name]
        require(Path(pkg["Dir"]).resolve() == (root / path).parent and Path(path).name in pkg.get("GoFiles", ()),
                f"edit probe is not selected by the build profile: {path}")
    require(plan["caller"]["file"] in plan["reverseDependents"] and
            changed in workspace[module + "/" + package_of(plan["caller"]["file"])].get("Imports", ()),
            "the API probe needs a direct importer")


def preflight(args, root, env, plan):
    packages = oracle_test_scope.graph(args.go, root, env, ["./..."], [], args.timeout)
    check_closure(plan, root, packages)


def variants(root, corpus, plan):
    """Both original patch recipes are relative to the same pristine file."""
    path = root / plan["file"]
    require(path.resolve() == path and path.is_relative_to(root) and path.is_file(), "invalid edit target")
    raw = path.read_bytes()
    sources = {"base": raw}
    fixture = oracle.query_fixture(corpus)
    for state in ("body", "api"):
        data = raw
        for change in fixture["variants"][state]:
            old = change["old"].encode()
            require(change["file"] == plan["file"] and old and data.count(old) == 1, "wrong frozen edit anchor")
            data = data.replace(old, change["new"].encode())
        sources[state] = data
    sources["syntax"] = sources["api"] + plan["syntaxSuffix"].encode()
    require({k: hashlib.sha256(v).hexdigest() for k, v in sources.items()} == plan["sha256"],
            "the edit inputs differ from the committed bytes")
    sources["repair"] = sources["api"]
    return sources


def probes(plan, state):
    names = ["diagnostic:" + file for file in diagnostic_files(plan, state)]
    if state in ("base", "body"):
        names.append("selectionRange")
    if state != "syntax":
        names.append("hover")
    return names


def check_answers(plan, answers):
    require(set(answers) == set(STATES), "missing edit state")
    for state, values in answers.items():
        require(set(values) == set(probes(plan, state)) and
                all(re.fullmatch("[0-9a-f]{64}", v) for v in values.values()), "missing or invalid edit answer")
    require(answers["base"]["selectionRange"] != answers["body"]["selectionRange"],
            "the selection does not distinguish the body edit")
    require(answers["base"]["hover"] == answers["body"]["hover"] != answers["api"]["hover"],
            "the caller does not distinguish the exported signature")
    key = "diagnostic:" + plan["file"]
    require(answers["syntax"][key] != answers["api"][key] and answers["repair"] == answers["api"],
            "the syntax failure or its repair is not observable")


def check_samples(plan, expected, samples, count):
    check_answers(plan, expected)
    require([row["state"] for row in samples] == list(STATES), "wrong edit sequence")
    for row in samples:
        state = row["state"]
        source = plan["sha256"]["api" if state == "repair" else state]
        require(row["sourceSHA256"] == source and row["answers"] == expected[state]
                and row["probes"] == probes(plan, state), "wrong edit answers, order or bytes")
        require(row["siblingHovers"] == [expected["base"]["hover"]] * (count - 1),
                "an edit reached another worktree or a control is missing")
        elapsed = row["receivedMs"]
        require(isinstance(elapsed, list) and len(elapsed) == len(probes(plan, state))
                and all(metric(t) and t > 0 for t in elapsed) and elapsed == sorted(elapsed)
                and metric(row["firstCorrectMs"]) and elapsed[-1] == row["firstCorrectMs"], "invalid edit timing")


def release_identity(build, go_version):
    """Accept only the unmodified release, as recorded in the executable by the go command."""
    lines = [line.split() for line in build.splitlines()]
    module = [GOPLS, ENGINE_RELEASE["version"], ENGINE_RELEASE["moduleSum"]]
    require(lines and lines[0][-1:] == [go_version], "the engine oracle was built with another Go release")
    require(["path", GOPLS] in lines and [line[1:] for line in lines if line[:1] == ["mod"]] == [module]
            and not any(line[:1] == ["=>"] for line in lines),
            f"the engine oracle is not an unmodified gopls {ENGINE_RELEASE['version']}")
    return dict(ENGINE_RELEASE)


def check_frozen(expected):
    """Check every set of saved-edit answers in a freeze."""
    plan = recipe(expected["corpus"])
    check_answers(plan, expected["editAnswers"])
    engine = expected.get("engineEdits")
    if engine is not None:
        require({k: engine[k] for k in ENGINE_RELEASE} == ENGINE_RELEASE
                and re.fullmatch("[0-9a-f]{64}", engine["executableSHA256"]), "unknown engine oracle")
        check_answers(plan, engine["answers"])


def for_arm(expected, row):
    """Compare the embedded engine with its own upstream release, if that was captured."""
    engine = expected.get("engineEdits")
    if engine is None or row["arm"] != "shared-engine":
        return expected
    fork = row["forkModules"]["github.com/go-extras/golang-tools/gopls"]
    if not fork.startswith(engine["version"] + "-"):
        return expected
    return dict(expected, editAnswers=engine["answers"])


def release_differences(expected):
    """Name the probes that the two upstream releases answer differently."""
    engine = expected["engineEdits"]
    return {k: engine[k] for k in (*ENGINE_RELEASE, "executableSHA256")} | {"differentAnswers": [
        f"{state}:{probe}" for state in STATES for probe, answer in sorted(expected["editAnswers"][state].items())
        if engine["answers"][state][probe] != answer]}


def request(root, file, **params):
    return dict(textDocument={"uri": (root / file).as_uri()}, **params)


def collect(session, requests, state, started):
    """Stop the clock at the last reply, before comparing against the frozen answers."""
    observed, elapsed = {}, []
    for key, (method, params) in requests.items():
        observed[key] = session.peer.call("textDocument/" + method, params)
        elapsed.append((time.monotonic_ns() - started) / 1e6)
    result = {}
    for key, reply in observed.items():
        if key == "hover":
            value = session.answer("hover", reply)
            require(value, "missing hover on an exported call")
        elif key == "selectionRange":
            require(isinstance(reply, list) and len(reply) == 1 and reply[0].get("range"),
                    "missing selection at the body edit")
            value = reply
        else:
            require(isinstance(reply, dict) and isinstance(reply.get("items"), list)
                    and reply.get("kind") in ("", "full"), "missing full edit diagnostics")
            if state == "syntax" and key == next(iter(requests)):
                require(any(item.get("severity") == 1 and item.get("source") == "syntax" for item in reply["items"]),
                        "missing syntax error")
            elif state != "syntax":
                require(not any(item.get("severity") == 1 for item in reply["items"]), "unexpected error after edit")
            value = session.answer("editor-diagnostics", reply)
        result[key] = digest(value)
    return result, elapsed


def edit_requests(session, plan, state, hover):
    requests = {}
    for file in diagnostic_files(plan, state):
        requests["diagnostic:" + file] = ("diagnostic", request(session.root, file))
    if state in ("base", "body"):
        requests["selectionRange"] = ("selectionRange", request(session.root, plan["file"],
                                                                 positions=[plan["bodyPosition"]]))
    if state != "syntax":
        requests["hover"] = ("hover", hover)
    return requests


def replay(sessions, corpus, expected=None):
    """Edit the first worktree. Probe each other editor after every timed step."""
    session = sessions[0]
    plan = recipe(corpus)
    sources = variants(session.root, corpus, plan)
    path = session.root / plan["file"]
    caller = plan["caller"]
    hovers = [request(s.root, caller["file"], position=oracle.query_point(s.root, caller)[1]) for s in sessions]
    if expected is not None:
        check_answers(plan, expected)
    samples = []
    previous = sources["base"]
    for version, state in enumerate(STATES, 1):
        require(path.resolve() == path and path.read_bytes() == previous, "unexpected file before edit")
        source = sources[state]
        text = source.decode("utf-8")
        doc = {"uri": path.as_uri(), "version": version}
        requests = edit_requests(session, plan, state, hovers[0])
        started = time.monotonic_ns()
        if state == "base":
            session.peer.send(method="textDocument/didOpen", params={
                "textDocument": dict(doc, languageId="go", text=text)})
        else:
            session.peer.send(method="textDocument/didChange", params={
                "textDocument": doc, "contentChanges": [{"text": text}]})
            path.write_bytes(source)
            session.peer.send(method="textDocument/didSave", params=request(session.root, plan["file"]))
        answers, elapsed = collect(session, requests, state, started)
        if expected is None:
            repeated, _ = collect(session, requests, state, time.monotonic_ns())
            require(repeated == answers, f"unstable oracle for {state}")
        else:
            require(answers == expected[state], f"wrong answer after {state}")
        siblings = [digest(s.answer("hover", s.peer.call("textDocument/hover", params)))
                    for s, params in zip(sessions[1:], hovers[1:])]
        require(path.read_bytes() == source, "edit did not reach disk")
        previous = source
        samples.append(dict(state=state, sourceSHA256=hashlib.sha256(source).hexdigest(), answers=answers,
                            probes=list(requests), siblingHovers=siblings, receivedMs=elapsed, firstCorrectMs=elapsed[-1]))
    session.peer.send(method="textDocument/didClose", params=request(session.root, plan["file"]))
    if expected is None:
        expected = {sample["state"]: sample["answers"] for sample in samples}
    check_samples(plan, expected, samples, len(sessions))
    return samples
