package semanticindex

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gocommandguard"
)

// recordingGo returns a go executable that logs each command line to a file
// before running the real go.
func recordingGo(t *testing.T) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the recording wrapper is a shell script")
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "commands.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\nexec '" + goExe + "' \"$@\"\n"
	wrapper := filepath.Join(dir, "go")
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { // #nosec G306 -- the test owns the wrapper.
		t.Fatal(err)
	}
	return wrapper, log
}

// writeListingModule writes files into a new module directory.
func writeListingModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files["go.mod"] = "module example.test/chain\n\ngo 1.26.11\n"
	for name, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func listingEngine(goExe string) *Engine {
	return listingEngineWith(goExe, false)
}

func listingEngineWith(goExe string, tests bool) *Engine {
	return New(Config{
		GoExecutable: goExe, BuildKey: "fixture",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GO111MODULE=on", "GOWORK=off",
			"GOFLAGS=-mod=readonly", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off"),
		Reuse: true, Layout: "postings", Tests: tests,
	})
}

// exportCommands returns the package arguments of each go command that the
// log records with -export.
func exportCommands(t *testing.T, log string) [][]string {
	t.Helper()
	data, err := os.ReadFile(log) // #nosec G304 -- the test owns the log.
	if err != nil {
		t.Fatal(err)
	}
	var commands [][]string
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if !slices.Contains(fields, "-export") {
			continue
		}
		var listed []string
		for _, field := range fields[1:] {
			if !strings.HasPrefix(field, "-") {
				listed = append(listed, field)
			}
		}
		commands = append(commands, listed)
	}
	return commands
}

// Go compiles a package to list its export data. The index loads only
// packages outside the workspace from export data, so only those may be
// listed with it: a workspace package at a new checkout path or with new
// source would otherwise be compiled on every such attach.
func TestDiscoveryListsExportDataOnlyOutsideTheWorkspace(t *testing.T) {
	wrapper, log := recordingGo(t)
	dir := writeListingModule(t, map[string]string{
		"a/a.go": "package a\n\nimport \"strings\"\n\nfunc Up(s string) string { return strings.ToUpper(s) }\n",
		"b/b.go": "package b\n\nimport (\n\t\"fmt\"\n\n\t\"example.test/chain/a\"\n)\n\nfunc Show() string { return fmt.Sprint(a.Up(\"b\")) }\n",
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	published, err := listingEngine(wrapper).Attach(ctx, "chain", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if published.Work.CompilerExportLoads == 0 || published.Work.TypeChecks != 2 {
		t.Fatalf("attach loaded %d compiler exports and checked %d packages", published.Work.CompilerExportLoads, published.Work.TypeChecks)
	}
	// The workspace imports fmt and strings directly; their dependencies come with -deps.
	if commands := exportCommands(t, log); !slices.EqualFunc(commands, [][]string{{"fmt", "strings"}}, slices.Equal) {
		t.Fatalf("export data listed for %q", commands)
	}
}

// Go lists the dependencies of a main package with a profile once more, as
// "fmt [example.test/chain/cmd]", unless profiles are off. Both listings
// turn them off, so the export listing describes the graph that discovery
// read, and fmt is listed once.
func TestProfiledMainPackageListsItsDependenciesOnce(t *testing.T) {
	wrapper, log := recordingGo(t)
	dir := writeListingModule(t, map[string]string{
		"cmd/main.go":     "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"a\") }\n",
		"cmd/default.pgo": "",
		"other/main.go":   "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"b\") }\n",
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	published, err := listingEngine(wrapper).Attach(ctx, "chain", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if published.Work.TypeChecks != 2 {
		t.Fatalf("attach checked %d packages, want the two programs", published.Work.TypeChecks)
	}
	if commands := exportCommands(t, log); !slices.EqualFunc(commands, [][]string{{"fmt"}}, slices.Equal) {
		t.Fatalf("export data listed for %q", commands)
	}
	data, err := os.ReadFile(log) // #nosec G304 -- the test owns the log.
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); slices.Contains(fields, "list") && !slices.Contains(fields, "-pgo=off") {
			t.Fatalf("go list without -pgo=off: %s", line)
		}
	}
}

// An outside package that imports a workspace package is built again for
// that package's tests when they add declarations to it. That variant, like
// the outside package itself, is checked from source after the workspace
// package, so no export listing compiles the workspace.
func TestOutsideTestVariantIsCheckedFromSource(t *testing.T) {
	wrapper, log := recordingGo(t)
	parent := t.TempDir()
	dir := writeListingModule(t, map[string]string{
		"a/a.go":           "package a\n\nfunc F() int { return 1 }\n",
		"a/export_test.go": "package a\n\nvar Hook = F\n",
		"a/a_test.go":      "package a_test\n\nimport (\n\t\"testing\"\n\n\t\"example.test/chain/a\"\n\t\"example.test/ext/b\"\n)\n\nfunc TestF(t *testing.T) { _ = b.G() + a.Hook() }\n",
	})
	gomod := "module example.test/chain\n\ngo 1.26.11\n\nrequire example.test/ext v0.0.0\n\nreplace example.test/ext => " + filepath.Join(parent, "ext") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(parent, "ext")
	if err := os.MkdirAll(filepath.Join(ext, "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod": "module example.test/ext\n\ngo 1.26.11\n\nrequire example.test/chain v0.0.0\n\nreplace example.test/chain => " + dir + "\n",
		"b/b.go": "package b\n\nimport \"example.test/chain/a\"\n\nfunc G() int { return a.F() }\n",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(ext, filepath.FromSlash(name)), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	published, err := listingEngineWith(wrapper, true).Attach(ctx, "chain", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	commands := exportCommands(t, log)
	if len(commands) != 1 || slices.ContainsFunc(commands[0], func(path string) bool {
		return path == "./..." || strings.HasPrefix(path, "example.test/")
	}) {
		t.Fatalf("export data listed for %q", commands)
	}
	// a, its test variant, the external test package, and b built for it.
	if published.Work.TypeChecks != 4 {
		t.Fatalf("attach checked %d packages", published.Work.TypeChecks)
	}
}

// A workspace package with a type error no longer fails the package listing,
// since Go does not compile it there. The index's own check refuses it with
// the same error code.
func TestWorkspaceWithATypeErrorIsRefused(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	dir := writeListingModule(t, map[string]string{
		"a/a.go": "package a\n\nfunc F() int { return 1 }\n",
		"b/b.go": "package b\n\nimport \"example.test/chain/a\"\n\nfunc G() string { return a.F() }\n",
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, err = listingEngine(goExe).Attach(ctx, "chain", dir, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot use a.F()") {
		t.Fatalf("attach of a workspace with a type error: %v", err)
	}
	if code := gocommandguard.PackageLoadCode(err); code != contract.CodeWorkspaceLoadFailed {
		t.Fatalf("error code %v", code)
	}
}

// Go refuses each of these workspace packages when it compiles them, but
// go/types accepts them, and native gopls answers references in them without
// a diagnostic. The index no longer compiles workspace packages, so it
// attaches them and answers as gopls does.
func TestCompilerOnlyErrorsInTheWorkspaceAttachAsInGopls(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	const declaration = "\n\nfunc G() int { return 1 }\n"
	const use = "func H() int { return a.G() }"
	const caller = "package b\n\nimport \"example.test/chain/a\"\n\n" + use + "\n"
	column := strings.Index(use, "a.G") + len("a.")
	assembly := "TEXT \u00b7F(SB),0,$0-8\n\tNOTANOP\n\tRET\n"
	for _, test := range []struct {
		name, source, compiler string
		assembly               bool
	}{
		{"function without a body", "package a\n\nfunc F() int", "missing function body", false},
		{"linkname without unsafe", "package a\n\n//go:linkname F runtime.nanotime\nfunc F() int64", "//go:linkname only allowed", false},
		{"assembler error", "package a\n\nfunc F() int", "unrecognized instruction", true},
		{"type larger than the address space", "package a\n\nvar X [1 << 62]byte", "larger than address space", false},
		{"noescape with a body", "package a\n\n//go:noescape\nfunc F() int { return 1 }", "can only use //go:noescape", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := test.source + declaration
			files := map[string]string{"a/a.go": source, "b/b.go": caller}
			if test.assembly {
				files["a/a_amd64.s"], files["a/a_arm64.s"] = assembly, assembly
			}
			dir := writeListingModule(t, files)
			engine := listingEngine(goExe)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()

			// The fixture must stay one the compiler refuses.
			build := exec.CommandContext(ctx, goExe, "build", "./...")
			build.Dir, build.Env = dir, engine.environment
			output, err := build.CombinedOutput()
			if err == nil {
				t.Fatal("go build accepted the fixture")
			}
			if (!test.assembly || runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") &&
				!strings.Contains(string(output), test.compiler) {
				t.Fatalf("go build refused the fixture for another reason:\n%s", output)
			}

			published, err := engine.Attach(ctx, "chain", dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			at := strings.Index(source, "func G") + len("func ")
			line := strings.Count(source[:at], "\n")
			want := []Span{
				{File: "a/a.go", StartLine: line, StartColumn: 5, EndLine: line, EndColumn: 6},
				{File: "b/b.go", StartLine: 4, StartColumn: column, EndLine: 4, EndColumn: column + 1},
			}
			for _, anchor := range []struct {
				file   string
				offset int
			}{{"a/a.go", at}, {"b/b.go", strings.Index(caller, use) + column}} {
				result, err := engine.Lookup(ctx, Query{Checkout: "chain", Generation: published.Generation,
					File: anchor.file, Offset: anchor.offset, IncludeDeclaration: true}, true)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(result.Locations, want) {
					t.Fatalf("references of a.G from %s:\n got %+v\nwant %+v", anchor.file, result.Locations, want)
				}
			}
		})
	}
}

func TestArgumentBatchesStayWithinTheLimit(t *testing.T) {
	long := strings.Repeat("x", 12)
	for _, test := range []struct {
		name      string
		arguments []string
		want      [][]string
	}{
		{"none", nil, nil},
		{"one batch", []string{"a", "b"}, [][]string{{"a", "b"}}},
		{"split at the limit", []string{"aaaa", "bbbb", "cccc"}, [][]string{{"aaaa", "bbbb"}, {"cccc"}}},
		{"argument over the limit", []string{"a", long, "b"}, [][]string{{"a"}, {long}, {"b"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := argumentBatches(test.arguments, 10); !slices.EqualFunc(got, test.want, slices.Equal) {
				t.Fatalf("batches %q, want %q", got, test.want)
			}
		})
	}
}

// Go would compile a workspace package to export an outside package that
// imports it, so the outside package is checked from source after it.
func TestOutsidePackageImportingTheWorkspace(t *testing.T) {
	wrapper, log := recordingGo(t)
	parent := t.TempDir()
	ext := filepath.Join(parent, "ext")
	dir := writeListingModule(t, map[string]string{
		"leaf/leaf.go": "package leaf\n\ntype T struct{ N int }\n",
		"app/app.go":   "package app\n\nimport \"example.test/ext/b\"\n\nvar V = b.Make().N\n",
	})
	gomod := "module example.test/chain\n\ngo 1.26.11\n\nrequire example.test/ext v0.0.0\n\nreplace example.test/ext => " + ext + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ext, "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod": "module example.test/ext\n\ngo 1.26.11\n\nrequire example.test/chain v0.0.0\n\nreplace example.test/chain => " + dir + "\n",
		"b/b.go": "package b\n\nimport \"example.test/chain/leaf\"\n\nfunc Make() leaf.T { return leaf.T{N: 1} }\n",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(ext, filepath.FromSlash(name)), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	published, err := listingEngine(wrapper).Attach(ctx, "chain", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if published.Work.TypeChecks != 3 || published.Work.CompilerExportLoads != 0 {
		t.Fatalf("attach checked %d packages and loaded %d compiler exports", published.Work.TypeChecks, published.Work.CompilerExportLoads)
	}
	if commands := exportCommands(t, log); len(commands) != 0 {
		t.Fatalf("export data listed for %q", commands)
	}
}

// fakeGo returns a go executable that prints output whatever it is asked.
func fakeGo(t *testing.T, output string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake go is a shell script")
	}
	dir := t.TempDir()
	data := filepath.Join(dir, "output.json")
	if err := os.WriteFile(data, []byte(output), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "go")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat '"+data+"'\n"), 0o700); err != nil { // #nosec G306 -- the test owns the script.
		t.Fatal(err)
	}
	return script
}

// The graph and the export files come from two commands. A package that the
// second lists elsewhere, or not at all, means the inputs changed between
// them; an error fails as it does in the graph listing.
func TestExportListingMatchesTheGraph(t *testing.T) {
	graph := packageInput{Name: "b", ImportPath: "example.test/ext/b", Dir: "/mod/ext@v1.0.0/b", DepOnly: true,
		GoFiles: []string{"b.go"}, Imports: []string{"example.test/ext/a"},
		Module: &module{Path: "example.test/ext", Version: "v1.0.0", Dir: "/mod/ext@v1.0.0"}}
	same := `"Name":"b","GoFiles":["b.go"],"Imports":["example.test/ext/a"],`
	for _, test := range []struct {
		name, output string
		want         error
	}{
		{"same package", `{` + same + `"ImportPath":"example.test/ext/b","Export":"/cache/b","Dir":"/mod/ext@v1.0.0/b","Module":{"Path":"example.test/ext","Version":"v1.0.0","Dir":"/mod/ext@v1.0.0"}}`, nil},
		{"other version", `{` + same + `"ImportPath":"example.test/ext/b","Export":"/cache/b","Dir":"/mod/ext@v1.1.0/b","Module":{"Path":"example.test/ext","Version":"v1.1.0","Dir":"/mod/ext@v1.1.0"}}`, ErrInputsChanged},
		{"other go version", `{` + same + `"ImportPath":"example.test/ext/b","Export":"/cache/b","Dir":"/mod/ext@v1.0.0/b","Module":{"Path":"example.test/ext","Version":"v1.0.0","GoVersion":"1.22","Dir":"/mod/ext@v1.0.0"}}`, ErrInputsChanged},
		{"replaced since", `{` + same + `"ImportPath":"example.test/ext/b","Export":"/cache/b","Dir":"/mod/ext@v1.0.0/b","Module":{"Path":"example.test/ext","Version":"v1.0.0","Dir":"/mod/ext@v1.0.0","Replace":{"Path":"/src/ext","Dir":"/src/ext"}}}`, ErrInputsChanged},
		{"not listed", `{"ImportPath":"fmt","Export":"/cache/fmt","Dir":"/goroot/src/fmt"}`, ErrInputsChanged},
		// The directory, module, and files stay; only an import changed.
		{"other import", `{"Name":"b","GoFiles":["b.go"],"Imports":["example.test/ext/c"],"ImportPath":"example.test/ext/b","Export":"/cache/b","Dir":"/mod/ext@v1.0.0/b","Module":{"Path":"example.test/ext","Version":"v1.0.0","Dir":"/mod/ext@v1.0.0"}}`, ErrInputsChanged},
		{"other files", `{"Name":"b","GoFiles":["b.go","c.go"],"Imports":["example.test/ext/a"],"ImportPath":"example.test/ext/b","Export":"/cache/b","Dir":"/mod/ext@v1.0.0/b","Module":{"Path":"example.test/ext","Version":"v1.0.0","Dir":"/mod/ext@v1.0.0"}}`, ErrInputsChanged},
	} {
		t.Run(test.name, func(t *testing.T) {
			order := []packageInput{graph}
			listing := exportFileListing{goPath: fakeGo(t, test.output), root: t.TempDir(), maxBytes: 1 << 20, stats: &Work{StageNanos: make(map[string]int64)},
				canonical: func(path string) string { return path }}
			err := listing.assign(t.Context(), [][]string{{"list"}}, order, map[string][]int{graph.ImportPath: {0}})
			if !errors.Is(err, test.want) {
				t.Fatalf("assign: %v, want %v", err, test.want)
			}
			if test.want == nil && order[0].Export != "/cache/b" {
				t.Fatalf("export %q", order[0].Export)
			}
		})
	}
	t.Run("error", func(t *testing.T) {
		output := `{` + same + `"ImportPath":"example.test/ext/b","Dir":"/mod/ext@v1.0.0/b","Module":{"Path":"example.test/ext","Version":"v1.0.0","Dir":"/mod/ext@v1.0.0"},"Incomplete":true,"Error":{"Err":"compile failed"}}`
		listing := exportFileListing{goPath: fakeGo(t, output), root: t.TempDir(), maxBytes: 1 << 20, stats: &Work{StageNanos: make(map[string]int64)},
			canonical: func(path string) string { return path }}
		err := listing.assign(t.Context(), [][]string{{"list"}}, []packageInput{graph}, map[string][]int{graph.ImportPath: {0}})
		if err == nil || !strings.Contains(err.Error(), "unsupported package graph") {
			t.Fatalf("assign of a package with an error: %v", err)
		}
	})
}

// coldGo returns a go executable that logs each command line and runs the
// real go with a new, empty build cache, as an agent in a new container or
// with a new cache directory would.
func coldGo(t *testing.T) (wrapper, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the cold wrapper is a shell script")
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log = filepath.Join(dir, "commands.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\nGOCACHE='" + filepath.Join(dir, "cache") + "' exec '" + goExe + "' \"$@\"\n"
	wrapper = filepath.Join(dir, "go")
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { // #nosec G306 -- the test owns the wrapper.
		t.Fatal(err)
	}
	return wrapper, log
}

// staleOutside reports whether Go would compile the fixture's replacement
// to build it, which it would not if the index had compiled it.
func staleOutside(t *testing.T, goExe, root string) bool {
	t.Helper()
	command := exec.CommandContext(t.Context(), goExe, "list", "-pgo=off", "-f", "{{.Stale}}", "example.test/provider")
	command.Dir = root
	command.Env = restartEnvironment()
	output, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(output)) == "true"
}

// Go compiles a package outside the workspace to list its export when the
// build cache lacks it, as it does with a new module or build cache. gopls
// checks such a package from source, and so does the index: it lists
// exports only of packages that Go reports fresh, both when it lists them
// with discovery and when it lists them beside an inventory.
func TestOutsidePackagesWithoutCachedExportsAreCheckedFromSource(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(map[bool]string{false: "with discovery", true: "beside the inventory"}[deferred], func(t *testing.T) {
			wrapper, log := coldGo(t)
			root, _ := restartFixture(t, "Value(n int)", "Value(1)")
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			var published Publication
			var engine *Engine
			var err error
			store := newMemoryStore()
			if deferred {
				published, engine, err = observedLifetime(t, wrapper, store, root)
			} else {
				engine = listingEngine(wrapper)
				engine.environment = append(engine.environment, "GOOS=linux", "GOARCH=amd64")
				published, err = engine.Attach(ctx, "restart", root, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			if published.Work.ExportsUncached == 0 || published.Work.CompilerExportLoads != 0 {
				t.Fatalf("attach checked %d outside packages from source and loaded %d compiler exports",
					published.Work.ExportsUncached, published.Work.CompilerExportLoads)
			}
			if commands := exportCommands(t, log); len(commands) != 0 {
				t.Fatalf("export data listed for %q", commands)
			}
			if !staleOutside(t, wrapper, root) {
				t.Fatal("the attach compiled the replacement")
			}
			if !deferred {
				return
			}
			// Discovery left the replacement pending. Its importer checked it
			// from source as an artifact with its own export data, which the
			// snapshot keeps and the store saves, so no later build reads its
			// source again.
			current, err := engine.find(Query{Checkout: published.Checkout, Generation: published.Generation})
			if err != nil {
				t.Fatal(err)
			}
			checked := current.base["example.test/provider"].artifact
			if checked == nil || checked.exportPending || checked.compilerExport != "" || len(checked.exports) == 0 {
				t.Fatalf("replacement artifact %+v", checked)
			}
			if !slices.ContainsFunc(store.keys(), func(key string) bool { return strings.Contains(key, checked.key) }) {
				t.Fatalf("the store did not save the replacement: %v", store.keys())
			}
			// Dependency navigation checks the replacement from its observed source.
			if spans := lookupFixtureValue(t, engine, published, root); len(spans) != 1 || !strings.HasSuffix(spans[0].File, "/provider.go") {
				t.Fatalf("definition of provider.Value: %+v", spans)
			}
		})
	}
}

// Once a build fills the cache, the same attach loads the outside packages
// from their exports.
// Go computes a package's build ID from its embedded files, which a go list
// query resolves only when it asks for them. A dependency that embeds a file
// still loads from its cached compiler export.
func TestOutsidePackagesThatEmbedFilesLoadFromCachedExports(t *testing.T) {
	wrapper, _ := coldGo(t)
	root, dependency := restartFixture(t, "Value(n int)", "Value(1)")
	writeDeclarationFixture(t, dependency, "data.txt", "embedded\n")
	writeDeclarationFixture(t, dependency, "embed.go", "package provider\n\nimport _ \"embed\"\n\n//go:embed data.txt\nvar data string\n\nfunc Data() string { return data }\n")
	engine := listingEngine(wrapper)
	engine.environment = append(engine.environment, "GOOS=linux", "GOARCH=amd64")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, wrapper, "build", "-pgo=off", "./...") // #nosec G204 -- the test runs its own wrapper.
	build.Dir, build.Env = root, engine.environment
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	published, err := engine.Attach(ctx, "restart", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if published.Work.ExportsUncached != 0 || published.Work.CompilerExportLoads == 0 {
		t.Fatalf("attach checked %d outside packages from source and loaded %d compiler exports",
			published.Work.ExportsUncached, published.Work.CompilerExportLoads)
	}
}

func TestOutsidePackagesWithCachedExportsLoadFromThem(t *testing.T) {
	wrapper, log := coldGo(t)
	root, _ := restartFixture(t, "Value(n int)", "Value(1)")
	engine := listingEngine(wrapper)
	engine.environment = append(engine.environment, "GOOS=linux", "GOARCH=amd64")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, wrapper, "build", "-pgo=off", "./...") // #nosec G204 -- the test runs its own wrapper.
	build.Dir, build.Env = root, engine.environment
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	published, err := engine.Attach(ctx, "restart", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if published.Work.ExportsUncached != 0 || published.Work.CompilerExportLoads == 0 {
		t.Fatalf("attach checked %d outside packages from source and loaded %d compiler exports",
			published.Work.ExportsUncached, published.Work.CompilerExportLoads)
	}
	if commands := exportCommands(t, log); !slices.EqualFunc(commands, [][]string{{"example.test/provider"}}, slices.Equal) {
		t.Fatalf("export data listed for %q", commands)
	}
}
