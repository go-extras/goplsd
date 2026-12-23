"""Verify package reuse, saved edits, and historical answers on the small fixture."""

import argparse
from pathlib import Path
import tempfile

import scale
import scale_shared_index as measure
import shared_index_oracle as oracle


LOOKUP = {"file": "api/lookup.go", "anchor": "func Lookup(", "token": "Lookup", "includeDeclaration": True}
DEPENDENCY = {"file": "api/lookup.go", "anchor": "dependency.Value()", "token": "Value", "includeDeclaration": True}


def compare(args, env, client, query, extra_files=()):
    selected, (expected,) = oracle.oracle_answers(args, env, client.root, [query], client.tags, extra_files)
    offset, _ = oracle.query_point(client.root, query)
    result = client.query(query, offset)
    return oracle.verify(client.root, selected, result, expected)


def release(client, version):
    client.peer.call("release", {"checkout": client.context, "generation": version})


def changed_refs(result, old_file, new_file):
    files = {span[0] for span in result["references"]}
    if old_file in files or new_file and new_file not in files:
        raise ValueError("references did not follow saved file configuration")


def verify_controls(args, prepared, temporary):
    env = oracle.environment(temporary, args.go, temporary)
    measure.seed_caches(prepared, temporary)
    independent = temporary / "oracle"
    independent_env = oracle.environment(independent, args.go, temporary)
    fixture = oracle.manifest()["corpora"]["small"]
    controls = {item["name"]: item for item in fixture["controls"]}
    rows = {}
    with measure.product(args, env, temporary, "prototype-reuse-on"):
        for name, control in controls.items():
            root = temporary / name
            oracle.write_small_files(root, fixture)
            with measure.connect(args, env, temporary, "prototype-reuse-on", root, name) as client:
                client.initialize()
                row = {"attach": client.work, "updates": []}
                query = control.get("query", LOOKUP)
                previous_answers = compare(args, independent_env, client, query)
                generation = client.generation
                historical_versions = set()
                offset = oracle.query_point(root, query)[0]
                raw_previous = client.query(query, offset)

                def update(tags=None):
                    previous = client.generation
                    historical_versions.add(previous)
                    client.update(tags)
                    row["updates"].append(client.work)
                    client.reject_stale(query, offset, previous)
                    return previous

                if name == "replacement-at-same-module-path":
                    prior = compare(args, independent_env, client, DEPENDENCY, ["dependency-a/value.go"])
                    oracle.replace(root, control)
                    update()
                    result = compare(args, independent_env, client, DEPENDENCY, ["dependency-b/value.go"])
                    if result["definition"][0][0] == prior["definition"][0][0] or not client.work["typeCheckActions"]:
                        raise ValueError("new module replacement reused the old resolution")
                elif name == "build-tag-change":
                    update(control["tags"])
                    result = compare(args, independent_env, client, query)
                    changed_refs(result, None, "tagged/extra.go")
                elif name == "add-delete-rename":
                    for change in control["operations"]:
                        if "rename" in change:
                            (root / change["rename"]).rename(root / change["to"])
                            unavailable, available = change["rename"], change["to"]
                        elif "add" in change:
                            (root / change["add"]).write_text(change["content"], encoding="utf-8")
                            unavailable, available = None, change["add"]
                        else:
                            (root / change["delete"]).unlink()
                            unavailable, available = change["delete"], "client/extra.go"
                        previous = update()
                        result = compare(args, independent_env, client, query)
                        changed_refs(result, unavailable, available)
                        release(client, previous)
                        historical_versions.discard(previous)
                elif name == "position-shift":
                    target = root / control["file"]
                    target.write_bytes(control["prepend"].encode() + target.read_bytes())
                    update()
                    result = compare(args, independent_env, client, query)
                    historical = client.query(query, offset, generation=generation, history_tags=[])
                    if historical != raw_previous or result["definition"] == previous_answers["definition"]:
                        raise ValueError("new and historical definition positions were not separated")
                    release(client, generation)
                    historical_versions.discard(generation)
                    client.reject_stale(query, offset, generation, historical=True)
                elif name == "same-size-mtime-write":
                    original = (root / control["file"]).stat()
                    oracle.replace(root, control)
                    current = (root / control["file"]).stat()
                    if (original.st_size, original.st_mtime_ns) != (current.st_size, current.st_mtime_ns):
                        raise ValueError("control did not preserve the source stat")
                    update()
                    compare(args, independent_env, client, query)
                    if client.work["typeCheckActions"] == 0:
                        raise ValueError("equal size and mtime reused changed source")
                elif name == "stale-generation-or-wrong-worktree":
                    selected = oracle.source_files(args.go, root, independent_env, (), args.timeout)
                    oracle.negative_verifier_controls(root, selected, previous_answers, prepared / "w01")
                    update()
                    client.reject_stale(query, offset, generation)
                else:
                    raise ValueError("unrecognized frozen control")
                for prior in historical_versions:
                    release(client, prior)
                rows[name] = row
        lifecycle = verify_reopen(args, env, independent_env, temporary, prepared, fixture)
        bindings = verify_scoped_bindings(args, env, independent_env, temporary, fixture)
    return rows, lifecycle, bindings


def verify_reopen(args, env, independent_env, temporary, prepared, fixture):
    arm = "prototype-reuse-on"
    root = temporary / "lifecycle"
    oracle.write_small_files(root, fixture)
    sibling = prepared / "w01"
    with measure.connect(args, env, temporary, arm, sibling, "immutable-sibling") as pinned:
        pinned.initialize()
        frozen = compare(args, independent_env, pinned, LOOKUP)
        initial = measure.candidate_stats(temporary, args.timeout)
        with measure.connect(args, env, temporary, arm, root, "reopen") as client:
            client.initialize()
            previous = client.generation
            target = root / "api/lookup.go"
            target.write_bytes(b"// New generation.\n\n" + target.read_bytes())
            client.update()
            edited = compare(args, independent_env, client, LOOKUP)
            if edited == frozen or compare(args, independent_env, pinned, LOOKUP) != frozen:
                raise ValueError("updating one checkout changed the pinned sibling")
            release(client, previous)
        released = measure.candidate_stats(temporary, args.timeout)
        if released["uniquePayloads"] != initial["uniquePayloads"] or released["generations"] != 1:
            raise ValueError("closing the edited checkout retained unleased artifacts")
        with measure.connect(args, env, temporary, arm, root, "reopen") as client:
            client.initialize()
            if client.generation == previous or compare(args, independent_env, client, LOOKUP) != edited:
                raise ValueError("reopen did not publish a new checkout incarnation")
    final = measure.candidate_stats(temporary, args.timeout)
    if final["uniquePayloads"] or final["generations"] or final["liveCheckouts"]:
        raise ValueError("closing all checkouts retained package payloads")
    return {"basePayloads": initial["uniquePayloads"], "releasedPayloads": released["uniquePayloads"],
            "finalPayloads": final["uniquePayloads"], "pinnedSiblingVerified": True}



def verify_scoped_bindings(args, env, independent_env, temporary, fixture):
    root = temporary / "scoped-bindings"
    oracle.write_small_files(root, fixture)
    compiler_dependency = temporary / "compiler-dependency"
    compiler_dependency.mkdir()
    (compiler_dependency / "go.mod").write_text("""module example.test/compiler

go 1.26.11
""", encoding="utf-8")
    (compiler_dependency / "value.go").write_text("""package compiler

type Exported struct { X, Y int }

func (Exported) Method() {}
""", encoding="utf-8")
    with (root / "go.mod").open("a", encoding="utf-8") as go_mod:
        go_mod.write("\nrequire example.test/compiler v0.0.0\nreplace example.test/compiler => ../compiler-dependency\n")
    source = "api/bindings.go"
    (root / source).write_text("""package api

type Embedded struct{}
type Holder struct{ Embedded }

type Reader interface {
	Read() int
}

type Item struct {
	X, Y int
	Value int
}

func (item Item) Read() int { return item.Value }

type Other struct{}

func (Other) Read() int { return 0 }

type Wrapper struct{ Item }

type LoadStore interface {
	Load() int
	Store(int)
}

type Loader struct{}

func (Loader) Load() int { return 0 }

type Storer struct{}

func (Storer) Store(int) {}

type Combined struct {
	Loader
	Storer
}

type PointerReader interface {
	PointerRead() int
}

type PointerItem struct{}

func (*PointerItem) PointerRead() int { return 0 }

type localReader interface {
	hidden() int
}

type localItem struct{}

func (localItem) hidden() int { return 0 }

func localBindings(reader localReader, item localItem) {
	_ = reader.hidden()
	_ = item.hidden()
}

type Mixed struct{}

func (Mixed) Simple() int { return 0 }

func (Mixed) Apply(interface{ Read() int }) {}

type NamedMethods interface {
	Write(int)
	Transform(func(int) string)
}

type NamedItem struct{}

func (NamedItem) Write(value int) {}
func (NamedItem) Transform(callback func(input int) (output string)) {}

type AliasPinger = interface{ Ping() }
type Pinger struct{}

func (Pinger) Ping() {}

type FirstArg int
type SecondArg int
type Typed interface{ Take(FirstArg) }
type OtherTyped struct{}

func (OtherTyped) Take(SecondArg) {}

type SliceSender interface{ Send([]int) }
type VariadicSender struct{}

func (VariadicSender) Send(...int) {}

func Switch(input any) int {
	switch v := input.(type) {
	case int:
		return v
	case string:
		return len(v)
	}
	return 0
}
""", encoding="utf-8")
    (root / "client/bindings.go").write_text("""package client

import (
	"example.test/compiler"
	"example.test/indexfixture/api"
)

type localReader interface {
	hidden() int
}

type localItem struct{}

func (localItem) hidden() int { return 0 }

func localBindings(reader localReader, item localItem) {
	_ = reader.hidden()
	_ = item.hidden()
}

func Bindings(reader api.Reader, item api.Item, other api.Other, wrapper api.Wrapper,
	storage api.LoadStore, combined api.Combined, pointerReader api.PointerReader, pointerItem *api.PointerItem,
	mixed api.Mixed, named api.NamedMethods, namedItem api.NamedItem, alias api.AliasPinger,
	typed api.Typed, otherTyped api.OtherTyped, slice api.SliceSender, variadic api.VariadicSender,
	external compiler.Exported) {
	_ = reader.Read()
	_ = item.Read()
	_ = other.Read()
	_ = wrapper.Read()
	_ = item.Value
	_ = item.X
	_ = item.Y
	_ = wrapper.Value
	_ = wrapper.Item
	_ = api.Item{Value: 1}
	_ = storage.Load()
	_ = combined.Load()
	storage.Store(1)
	combined.Store(1)
	_ = pointerReader.PointerRead()
	_ = pointerItem.PointerRead()
	methodValue := item.Read
	_ = methodValue
	methodExpression := api.Item.Read
	_ = methodExpression
	_ = mixed.Simple()
	named.Write(1)
	namedItem.Write(1)
	named.Transform(nil)
	namedItem.Transform(nil)
	alias.Ping()
	typed.Take(0)
	otherTyped.Take(0)
	slice.Send(nil)
	variadic.Send(1)
	external.Method()
	_ = external.X
	_ = external.Y
}
""", encoding="utf-8")
    cases = {
        "switch-header": (source, "switch v :=", "v", oracle.OPERATIONS),
        "switch-case": (source, "return v", "v", oracle.OPERATIONS),
        "embedded-field-use": (source, "{ Embedded }", "Embedded", oracle.OPERATIONS),
        "embedded-type-declaration": (source, "type Embedded", "Embedded", oracle.OPERATIONS),
        "interface-method-use": ("client/bindings.go", "reader.Read()", "Read", oracle.OPERATIONS),
        "deep-export-method-use": ("client/bindings.go", "item.Read()", "Read", oracle.OPERATIONS),
        "deep-export-field-x-use": ("client/bindings.go", "item.X", "X", oracle.OPERATIONS),
        "deep-export-field-y-use": ("client/bindings.go", "item.Y", "Y", oracle.OPERATIONS),
        "unrelated-method-use": ("client/bindings.go", "other.Read()", "Read", oracle.OPERATIONS),
        "promoted-method-use": ("client/bindings.go", "wrapper.Read()", "Read", oracle.OPERATIONS),
        "composite-interface-method-use": ("client/bindings.go", "storage.Load()", "Load", oracle.OPERATIONS),
        "composite-promoted-method-use": ("client/bindings.go", "combined.Load()", "Load", oracle.OPERATIONS),
        "pointer-interface-method-use": ("client/bindings.go", "pointerReader.PointerRead()", "PointerRead", oracle.OPERATIONS),
        "pointer-method-use": ("client/bindings.go", "pointerItem.PointerRead()", "PointerRead", oracle.OPERATIONS),
        "method-value-use": ("client/bindings.go", "methodValue := item.Read", "Read", oracle.OPERATIONS),
        "method-expression-use": ("client/bindings.go", "methodExpression := api.Item.Read", "Read", oracle.OPERATIONS),
        "api-private-method-use": (source, "reader.hidden()", "hidden", oracle.OPERATIONS),
        "client-private-method-use": ("client/bindings.go", "reader.hidden()", "hidden", oracle.OPERATIONS),
        "mixed-simple-method-use": ("client/bindings.go", "mixed.Simple()", "Simple", oracle.OPERATIONS),
        "promoted-field-use": ("client/bindings.go", "wrapper.Value", "Value", oracle.OPERATIONS),
        "embedded-field-selector": ("client/bindings.go", "wrapper.Item", "Item", oracle.OPERATIONS),
        "struct-literal-field": ("client/bindings.go", "Item{Value", "Value", oracle.OPERATIONS),
        "named-interface-method-use": ("client/bindings.go", "named.Write(1)", "Write", oracle.OPERATIONS),
        "named-concrete-method-use": ("client/bindings.go", "namedItem.Write(1)", "Write", oracle.OPERATIONS),
        "nested-signature-interface-use": ("client/bindings.go", "named.Transform(nil)", "Transform", oracle.OPERATIONS),
        "nested-signature-concrete-use": ("client/bindings.go", "namedItem.Transform(nil)", "Transform", oracle.OPERATIONS),
        "alias-interface-method-use": ("client/bindings.go", "alias.Ping()", "Ping", oracle.OPERATIONS),
        "named-argument-interface-use": ("client/bindings.go", "typed.Take(0)", "Take", oracle.OPERATIONS),
        "different-named-argument-use": ("client/bindings.go", "otherTyped.Take(0)", "Take", oracle.OPERATIONS),
        "slice-argument-method-use": ("client/bindings.go", "slice.Send(nil)", "Send", oracle.OPERATIONS),
        "variadic-method-use": ("client/bindings.go", "variadic.Send(1)", "Send", oracle.OPERATIONS),
        "compiler-export-method-use": ("client/bindings.go", "external.Method()", "Method", ("references",)),
        "compiler-export-field-x-use": ("client/bindings.go", "external.X", "X", ("references",)),
        "compiler-export-field-y-use": ("client/bindings.go", "external.Y", "Y", ("references",)),
    }
    selected = oracle.source_files(args.go, root, independent_env, (), args.timeout)
    without_declaration = {
        "compiler-export-method-use", "compiler-export-field-x-use", "compiler-export-field-y-use",
    }
    with measure.connect(args, env, temporary, "prototype-reuse-on", root, "scoped-bindings") as client:
        client.initialize()
        compiler_export_loads = client.work.get("compilerExportLoads", 0)
        if compiler_export_loads == 0:
            raise ValueError("compiler-export controls did not load a compiler export")
        with oracle.oracle(args, independent_env, root, ()) as native:
            for name, (file, anchor, token, operations) in cases.items():
                query = {"file": file, "anchor": anchor, "token": token,
                         "includeDeclaration": name not in without_declaration}
                offset, position = oracle.query_point(root, query)
                expected = oracle.project_answer(root, native.query(query, position))
                try:
                    actual = client.query(query, offset, operations=operations)
                except Exception as error:
                    raise ValueError(f"{name} candidate query failed") from error
                for operation in operations:
                    got = oracle.normalize(root, selected, actual[operation])
                    want = oracle.normalize(root, selected, expected[operation])
                    if got != want:
                        raise ValueError(f"{name} {operation} differs from the independent oracle")
    return {
        "cases": {name: list(operations) for name, (_, _, _, operations) in cases.items()},
        "compilerExportLoads": compiler_export_loads,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prepared", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--go", default="go")
    parser.add_argument("--backend", type=scale.absolute_program, required=True)
    parser.add_argument("--candidate", type=scale.absolute_program, required=True)
    parser.add_argument("--timeout", type=int, default=120)
    parser.add_argument("--smoke", action="store_true")
    args = parser.parse_args()
    args.go = scale.resolve_go(scale.absolute_program(args.go))
    args.prepared = args.prepared.resolve()
    args.layout = "plain"
    tools = oracle.validate_tools(args, exact=not args.smoke)
    oracle.verify_prepared(args.prepared, "small")
    with tempfile.TemporaryDirectory(prefix="si-control-", ignore_cleanup_errors=True) as scratch:
        results, lifecycle, bindings = verify_controls(args, args.prepared, Path(scratch).resolve())
    scale.dump(args.output, {"smoke": args.smoke, "tools": tools, "controls": results, "lifecycle": lifecycle,
                             "scopedBindings": bindings,
                             "candidateSHA256": scale.digest(args.candidate),
                             "manifestSHA256": scale.digest(oracle.MANIFEST)})


if __name__ == "__main__":
    main()
