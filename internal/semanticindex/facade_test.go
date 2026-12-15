package semanticindex

import (
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCachedFacadePreservesInterfaceMethodOwner(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{GoExecutable: goExe, BuildKey: "fixture", Reuse: true, Layout: "postings",
		Environment: append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=readonly", "GOPROXY=off", "GOSUMDB=off", "CGO_ENABLED=0")}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put := func(name, text string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const library = "package library\nvar X interface { seal() }\ntype Seal interface { seal() }\nfunc local() int { return 1 }\n"
	const consumer = "package app\nimport ( \"example.test/seal/library\"; \"example.test/seal/next\" )\nvar _ library.Seal = next.X[0]\n"
	put("go.mod", "module example.test/seal\n\ngo 1.26.11\n")
	put("library/library.go", library)
	put("other/other.go", "package other\nvar X interface { seal() }\n")
	put("facade/api.go", "package facade\nimport (\"example.test/seal/library\"; \"example.test/seal/other\")\nvar X = library.X\nvar Other = other.X\n")
	put("next/next.go", "package next\nimport \"example.test/seal/facade\"\nfunc slice[T any](x T) []T {return []T{x}}\nvar X = slice(facade.X)\nvar Other = slice(facade.Other)\n")
	put("app/app.go", consumer)
	checkGo := func(valid bool) {
		t.Helper()
		command := exec.CommandContext(t.Context(), goExe, "build", "./...")
		command.Dir, command.Env = root, cfg.Environment
		output, err := command.CombinedOutput()
		if (err == nil) != valid {
			t.Fatalf("go build returned %v: %s", err, output)
		}
	}
	checkGo(true)
	engine := New(cfg)
	published, err := engine.Attach(t.Context(), "work", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	unchanged, err := engine.Update(t.Context(), "work", published.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Work.TypeChecks != 0 {
		t.Fatalf("unchanged cache hits forced %d source checks", unchanged.Work.TypeChecks)
	}
	put("library/library.go", strings.Replace(library, "return 1", "return 2", 1))
	put("app/app.go", consumer+"\nvar Use = next.X\n")
	checkGo(true)
	warm, err := engine.Update(t.Context(), "work", unchanged.Generation, nil)
	if err != nil {
		t.Fatalf("valid consumer after a cache hit: %v", err)
	}
	if _, sourceImport := warm.Work.StageNanos["source-import"]; !sourceImport || warm.Work.Hits == 0 {
		t.Fatalf("expected both ordinary hits and source checks for cached facades: %+v", warm.Work)
	}
	// Only the changed library, the importing app, and the two facade types
	// demanded by that app need checking. The other dependency stays cached.
	if warm.Work.TypeChecks != 4 {
		t.Fatalf("warm source checks = %d, want 4", warm.Work.TypeChecks)
	}
	// Distinct packages can declare identically spelled private methods.
	// Reexporting their types through the same two facades must keep them distinct.
	put("app/app.go", consumer+"\nfunc invalid() { x := next.X[0]; x = next.Other[0]; _ = x }\n")
	checkGo(false)
	if _, err := engine.Update(t.Context(), "work", warm.Generation, nil); err == nil {
		t.Fatal("foreign private methods unexpectedly matched")
	}
	if engine.checkouts["work"].current != warm.Generation {
		t.Fatal("failed build replaced the preceding generation")
	}
}

func TestSourceBackedDependencyDoesNotInvalidateUnchangedAPI(t *testing.T) {
	root, engine := declarationTestIndex(t)
	const module = "example.test/sourceapi"
	writeDeclarationFixture(t, root, "go.mod", "module "+module+"\n\ngo 1.26.11\n")
	write := func(name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		writeDeclarationFixture(t, root, name, text)
	}
	write("library/library.go", "package library\nvar Seal interface { seal() }\n")
	write("facade/facade.go", "package facade\nimport \""+module+"/library\"\nvar Seal = library.Seal\n")
	const api = "package api\nimport \"" + module + "/facade\"\nvar _ = facade.Seal\nfunc Value() int { return 1 }\n"
	write("api/api.go", api)
	write("client/client.go", "package client\nimport \""+module+"/api\"\nvar Value int = api.Value()\n")
	ctx := t.Context()
	first, err := engine.Attach(ctx, "work", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pkg := engine.base[module+"/api"].artifact; pkg == nil || !pkg.sourceExports {
		t.Fatal("fixture did not exercise source-only exports inherited from a dependency")
	}
	write("api/api.go", strings.Replace(api, "return 1", "return 2", 1))
	body, err := engine.Update(ctx, "work", first.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	if body.Work.Misses != 1 {
		t.Fatalf("the body edit changed the importer key: %+v", body.Work)
	}
	write("api/api.go", strings.Replace(api, "Value() int { return 1 }", "Value() string { return \"\" }", 1))
	if _, err := engine.Update(ctx, "work", body.Generation, nil); err == nil {
		t.Fatal("an incompatible exported signature was accepted by an existing importer")
	}
}

func TestDeepExportsRetainRepresentableForeignTypes(t *testing.T) {
	batch := &packageBatch{
		fset: token.NewFileSet(), packages: make(map[string]*types.Package),
		artifacts: make(map[string]*artifact), stats: &Work{StageNanos: make(map[string]int64)},
		layout: "plain",
	}
	check := func(path, sourceText string) *artifact {
		t.Helper()
		value, err := batch.check(packageVersion{input: packageInput{Name: path, ImportPath: path},
			sources: []source{{name: path + ".go", data: []byte(sourceText)}}})
		if err != nil {
			t.Fatal(err)
		}
		batch.artifacts[path] = value
		return value
	}
	check("origin", "package origin\nvar I interface{ seal() }; var S struct{ secret int }; type Named interface{ seal() }; type Box[T any] struct{ V T };func Pack[T any](v T) Box[T]{ return Box[T]{v} }; func Fn(x interface{ seal() }) {}")
	const fromOrigin = "\nimport \"origin\"\n"
	safe := check("safe", "package safe"+fromOrigin+"var S = origin.S; var F = origin.Fn; type N = origin.Named")
	if safe.sourceExports || len(safe.exports) == 0 {
		t.Fatal("representable foreign field, signature or named interface lost export reuse")
	}
	unsafe := check("facade", "package facade"+fromOrigin+"var B = origin.Pack(origin.I)")
	if !unsafe.sourceExports || len(unsafe.exports) != 0 {
		t.Fatal("foreign method in a generic argument was serialized")
	}
}

func TestSourceImportKeepsPreviouslyDecodedPackageIdentity(t *testing.T) {
	partial := types.NewPackage("facade", "facade")
	batch := packageBatch{packages: map[string]*types.Package{"facade": partial}, artifacts: map[string]*artifact{"facade": {sourceExports: true}}}
	if _, err := batch.load("facade"); err == nil || !strings.Contains(err.Error(), "partially decoded") {
		t.Fatalf("source import over a partial package: %v", err)
	}
	if batch.packages["facade"] != partial {
		t.Fatal("partial package was replaced")
	}
}
