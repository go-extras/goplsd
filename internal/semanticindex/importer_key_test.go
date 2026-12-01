package semanticindex

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A body change in the common package must reach its own facts. Its callers
// can keep their artifacts only while their complete importer inputs match.
func TestImporterKeyAcrossDivergentWorktrees(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	engine := New(Config{GoExecutable: goExe, BuildKey: "fixture", Reuse: true, Layout: "postings", Environment: append(os.Environ(), "GOFLAGS=-mod=readonly", "GOWORK=off", "GOPROXY=off", "GOSUMDB=off", "CGO_ENABLED=0")})
	const packages = 16
	const text = "package base\nconst Factor = 1\nfunc Value() int { return Factor }\nfunc local() int { return 1 }\n"
	write := func(root, name, source string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fixture := func() string {
		t.Helper()
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		write(root, "go.mod", "module example.test/fan\n\ngo 1.24\n")
		write(root, "base/base.go", text)
		write(root, "api/api.go", "package api\nimport \"example.test/fan/base\"\nconst Public = base.Factor\nvar Read = base.Value\n")
		for i := range packages {
			write(root, fmt.Sprintf("client%d/use.go", i), "package client\nimport \"example.test/fan/api\"\nvar Used = api.Read() + api.Public\n")
		}
		return root
	}
	left, right := fixture(), fixture()
	ctx := t.Context()
	first, err := engine.Attach(ctx, "first", left, nil)
	if err != nil {
		t.Fatal(err)
	}
	write(right, "base/base.go", strings.Replace(text, "return 1 }", "return 2 }", 1))
	body, err := engine.Attach(ctx, "body", right, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cold=%d; body checks=%d hits=%d", first.Work.TypeChecks, body.Work.TypeChecks, body.Work.Hits)
	if body.Work.TypeChecks != 1 || body.Work.Hits != packages+1 {
		t.Fatalf("body edit reached callers: %+v", body.Work)
	}
	// A changed reachable constant must invalidate both levels of importers.
	write(right, "base/base.go", strings.Replace(text, "Factor = 1", "Factor = 2", 1))
	api, err := engine.Update(ctx, "body", body.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	if api.Work.TypeChecks != packages+2 {
		t.Fatalf("constant change missed callers: %+v", api.Work)
	}
	// Keep the declaration locatable in both generations.
	for _, pub := range []Publication{first, api} {
		result, err := engine.Lookup(ctx, Query{Checkout: pub.Checkout, Generation: pub.Generation, File: "api/api.go", Offset: strings.Index("package api\nimport \"example.test/fan/base\"\nconst Public = base.", "base.") + len("base.")}, false)
		if err != nil || len(result.Locations) != 1 || result.Locations[0] != (Span{File: "base/base.go", StartLine: 1, StartColumn: 6, EndLine: 1, EndColumn: 12}) {
			t.Fatalf("definition across generations = %+v, %v", result, err)
		}
	}
	// Moving a declaration updates its own artifact even if consumers can
	// keep references to the same package-level symbol.
	write(right, "base/base.go", "\n"+text)
	moved, err := engine.Update(ctx, "body", api.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		pub  Publication
		line int
	}{{first, 1}, {moved, 2}} {
		got, err := engine.Lookup(ctx, Query{Checkout: test.pub.Checkout, Generation: test.pub.Generation, File: "api/api.go", Offset: strings.Index("package api\nimport \"example.test/fan/base\"\nconst Public = base.", "base.") + len("base.")}, false)
		if err != nil || len(got.Locations) != 1 || got.Locations[0].StartLine != test.line {
			t.Fatalf("moved declaration in %s = %+v, %v", test.pub.Checkout, got, err)
		}
	}
	// The package still compiles on its own. Only its consumers become
	// ill-typed after this API change.
	write(right, "base/base.go", strings.Replace(text, "Value() int { return Factor }", "Value() string { return \"x\" }", 1))
	if _, err := engine.Update(ctx, "body", moved.Generation, nil); err == nil || !strings.Contains(err.Error(), "invalid operation") {
		t.Fatalf("ill-typed dependent produced an unexpected outcome: %v", err)
	}
	if engine.checkouts["body"].current != moved.Generation {
		t.Fatal("failed build replaced the last verified publication")
	}
}

func TestImporterKeyAcrossColdAndRehydratedGenericImports(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	config := Config{GoExecutable: goExe, BuildKey: "fixture", Reuse: true, Layout: "postings", Environment: append(os.Environ(), "GOFLAGS=-mod=readonly", "GOWORK=off", "GOPROXY=off", "GOSUMDB=off", "CGO_ENABLED=0")}
	ctx := t.Context()
	const library = `package library
type Seal interface { seal() }
type Concrete struct{}
func (Concrete) seal() {}
type Box[T ~int] struct{ V T }
type Alias[T ~int] = Box[T]
func New[T ~int](x T) Alias[T] { return Alias[T]{V:x} }
func inside() {
	left, rght := 1, 2
	_, _ = left, rght
	_ = left
}
`
	const facade = `package api
import "example.test/probe/library"
type Alias[T ~int] = library.Alias[T]
var _ library.Seal = library.Concrete{}
func Make[T ~int](x T) Alias[T] { return library.New(x) }
`
	const consumer = `package app
import "example.test/probe/api"
var V api.Alias[int] = api.Make(1)
`
	write := func(root, path, body string) {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fixture := func(lib, app string) string {
		t.Helper()
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		write(root, "go.mod", "module example.test/probe\n\ngo 1.26.11\n")
		write(root, "library/library.go", lib)
		write(root, "api/api.go", facade)
		write(root, "app/app.go", app)
		return root
	}
	lookup := func(engine *Engine, pub Publication, path string, offset int, refs bool) []Span {
		t.Helper()
		result, err := engine.Lookup(ctx, Query{Checkout: pub.Checkout, Generation: pub.Generation, File: path, Offset: offset, IncludeDeclaration: true}, refs)
		if err != nil {
			t.Fatal(err)
		}
		return result.Locations
	}
	changedLib := strings.Replace(library, "left, rght := 1, 2", "rght, left := 1, 2", 1)
	changedApp := consumer + "\nvar Another = api.Make(2)\n"
	left, right := fixture(library, consumer), fixture(changedLib, changedApp)
	warm, cold := New(config), New(config)
	source, err := warm.Attach(ctx, "left", left, nil)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := warm.Attach(ctx, "right", right, nil)
	if err != nil {
		t.Fatal(err)
	}
	full, err := cold.Attach(ctx, "right", right, nil)
	if err != nil {
		t.Fatal(err)
	}
	// elapsed records the stage even when a platform's monotonic clock cannot
	// resolve this small export decode and reports a zero duration.
	_, rehydrated := cached.Work.StageNanos["rehydration"]
	if cached.Work.Hits != 1 || cached.Work.TypeChecks != 2 || !rehydrated || full.Work.TypeChecks != 3 {
		t.Fatalf("required cold and rehydrated paths were not exercised: warm=%+v cold=%+v", cached.Work, full.Work)
	}
	for _, op := range []struct {
		file  string
		point int
	}{
		{"app/app.go", strings.LastIndex(changedApp, "Make")},
		{"app/app.go", strings.Index(changedApp, "Alias")},
		{"api/api.go", strings.Index(facade, "library.Seal") + len("library.")},
		{"library/library.go", strings.LastIndex(changedLib, "left")},
	} {
		for _, refs := range []bool{false, true} {
			a, b := lookup(warm, cached, op.file, op.point, refs), lookup(cold, full, op.file, op.point, refs)
			if len(a) == 0 || !slices.Equal(a, b) {
				t.Fatalf("cold and retained results disagree: %v vs %v", a, b)
			}
		}
	}
	disk := lookup(warm, source, "library/library.go", strings.LastIndex(library, "left"), true)
	changed := lookup(warm, cached, "library/library.go", strings.LastIndex(changedLib, "left"), true)
	if slices.Equal(disk, changed) {
		t.Fatal("the change of local binding did not change reference locations")
	}
	// Only the interface method name changes. The concrete value no longer
	// satisfies the interface in the otherwise unchanged intermediate package.
	write(right, "library/library.go", strings.Replace(changedLib, "interface { seal() }", "interface { seam() }", 1))
	for _, run := range []struct {
		e *Engine
		p Publication
	}{{warm, cached}, {cold, full}} {
		if _, err := run.e.Update(ctx, "right", run.p.Generation, nil); err == nil || !strings.Contains(err.Error(), "does not implement") {
			t.Fatalf("expected the intermediate interface assignment to fail: %v", err)
		}
	}
}

func TestImporterKeyCountsItsHashInputs(t *testing.T) {
	exports := []byte(strings.Repeat("export-data", 1024))
	namespace := strings.Repeat("checkout", 128)
	version := packageVersion{identity: packageKeyInputs{Namespace: namespace, Directory: "api"}, dependencies: []byte("{}")}
	work := Work{StageNanos: make(map[string]int64)}
	if _, err := version.importerKey(exports, &work); err != nil {
		t.Fatal(err)
	}
	if work.BytesHashed <= int64(len(exports)+len(namespace)) {
		t.Fatalf("hash accounting excluded export data or the encoded proof: %d bytes", work.BytesHashed)
	}
}
