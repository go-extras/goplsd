package semanticindex

import (
	"context"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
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
	namespace := strings.Repeat("checkout", 128)
	version := packageVersion{identity: packageKeyInputs{Namespace: namespace, Directory: "api"}, dependencies: []byte("{}"), observed: true}
	work := Work{StageNanos: make(map[string]int64)}
	if _, err := version.importerKey([sha256.Size]byte{1}, true, &work); err != nil {
		t.Fatal(err)
	}
	if work.BytesHashed <= int64(len(namespace)) {
		t.Fatalf("hash accounting excluded the encoded proof: %d bytes", work.BytesHashed)
	}
}

func TestCheckDigestsTheAPIOfObservedPackagesOnly(t *testing.T) {
	const text = "package api\n\n// Doc moves T down a line.\ntype T struct{ N int }\n\nfunc (T) M() {}\n"
	check := func(directory, text string, observed bool) (*packageBatch, *artifact) {
		t.Helper()
		batch := &packageBatch{fset: token.NewFileSet(), packages: make(map[string]*types.Package),
			artifacts: make(map[string]*artifact), stats: &Work{StageNanos: make(map[string]int64)}}
		payload, err := batch.check(packageVersion{
			input:    packageInput{Name: "api", ImportPath: "example.test/api"},
			identity: packageKeyInputs{Directory: directory},
			observed: observed,
			sources:  []source{{name: "api.go", data: []byte(text)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return batch, payload
	}
	local, payload := check("api", text, true)
	api, known := local.apiDigests["example.test/api"]
	_, staged := local.stats.StageNanos["api-digest"]
	if !known || !staged || local.stats.BytesHashed == 0 || len(payload.exports) == 0 {
		t.Fatalf("local package: digest %v, stage %v, %d bytes hashed, %d bytes of export data",
			known, staged, local.stats.BytesHashed, len(payload.exports))
	}
	moved, _ := check("api", strings.Replace(text, "// Doc moves T down a line.\n", "", 1), true)
	if moved.apiDigests["example.test/api"] != api {
		t.Fatal("moving a declaration changed the API digest")
	}
	changed, _ := check("api", strings.Replace(text, "N int", "N int64", 1), true)
	if changed.apiDigests["example.test/api"] == api {
		t.Fatal("changing a field type kept the API digest")
	}
	replaced, _ := check("external:/replaced/api", text, true)
	if replaced.apiDigests["example.test/api"] != api {
		t.Fatal("an observed package outside the root has another API digest")
	}
	external, _ := check("external:example.test/api", text, false)
	if _, known := external.apiDigests["example.test/api"]; known || external.stats.BytesHashed != 0 {
		t.Fatalf("external package: digest %v, %d bytes hashed", known, external.stats.BytesHashed)
	}
}

// chainFiles is a chain of packages whose exported APIs name types from the
// package before them, so each export embeds its import's declarations.
var chainFiles = map[string]string{
	"go.mod": "module example.test/chain\n\ngo 1.26.11\n",
	"a/a.go": "package a\n\nimport \"strings\"\n\ntype T struct {\n\tB strings.Builder\n\tN, M int\n}\n\nfunc New() *T { return &T{N: 1} }\n\nfunc (t *T) Len() int { return t.B.Len() }\n",
	"b/b.go": "package b\n\nimport \"example.test/chain/a\"\n\ntype W struct{ *a.T }\n\nfunc F() a.T { return *a.New() }\n\nfunc G(t *a.T) W { return W{t} }\n\nvar L = a.New().Len()\n",
	"c/c.go": "package c\n\nimport \"example.test/chain/b\"\n\nvar V = b.F()\n\nfunc H() b.W { return b.G(nil) }\n\nvar S = V.N + V.M + H().Len()\n",
	"d/d.go": "package d\n\nimport \"example.test/chain/c\"\n\nvar X = c.H()\n",
}

func writeChain(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		writeChainFile(t, dir, name, text)
	}
	return dir
}

func writeChainFile(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// chainLifetime attaches dir to a new engine, answers definitions and
// references for each package's use of the previous one, and closes the
// persister. A nil store runs without one.
func chainLifetime(t *testing.T, store ArtifactStore, dir string) (Work, map[string]string, [][]Span) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var persister *Persister
	if store != nil {
		persister = NewPersister(store, 4)
	}
	engine := persistEngine(t, persister)
	published, err := engine.Attach(ctx, "chain", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	var answers [][]Span
	// Each query names the text after which the identifier starts: package
	// members, fields, a method promoted through an embedded pointer, and the
	// method called directly.
	for _, query := range []struct{ file, after string }{{"b/b.go", "return *a."}, {"c/c.go", "return b."}, {"d/d.go", "= c."},
		{"c/c.go", "V."}, {"c/c.go", "V.N + V."}, {"c/c.go", "H()."}, {"b/b.go", "New()."}} {
		source, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(query.file))) // #nosec G304 -- the test owns the fixture directory.
		if err != nil {
			t.Fatal(err)
		}
		offset := strings.Index(string(source), query.after) + len(query.after)
		for _, references := range []bool{false, true} {
			result, err := engine.Lookup(ctx, Query{Checkout: "chain", Generation: published.Generation,
				File: query.file, Offset: offset, IncludeDeclaration: true}, references)
			if err != nil {
				t.Fatalf("%s after %q: %v", query.file, query.after, err)
			}
			answers = append(answers, result.Locations)
		}
	}
	keys := make(map[string]string)
	engine.mu.RLock()
	for path, pkg := range engine.base {
		if pkg.artifact != nil && pkg.artifact.compilerExport == "" {
			keys[path] = pkg.artifact.key
		}
	}
	engine.mu.RUnlock()
	if persister != nil {
		closePersister(t, persister)
	}
	return published.Work, keys, answers
}

func TestRestoreWithoutOnePayloadChecksOnlyItsPackage(t *testing.T) {
	dir := writeChain(t, chainFiles)
	store := newMemoryStore()
	_, keys, want := chainLifetime(t, store, dir)
	for path, key := range keys {
		if _, stored := store.payloads[key]; !stored || !strings.HasPrefix(path, "example.test/chain/") {
			continue
		}
		t.Run(path, func(t *testing.T) {
			partial := newMemoryStore()
			maps.Copy(partial.payloads, store.payloads)
			delete(partial.payloads, key)
			// The package is checked against restored imports, which keep only
			// line positions; its importers must still find their payloads.
			work, restored, got := chainLifetime(t, partial, dir)
			if work.TypeChecks != 1 || work.StoreHits != len(store.payloads)-1 || !maps.Equal(restored, keys) {
				t.Fatalf("restore without %s: %+v, keys changed %v", path, work, !maps.Equal(restored, keys))
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("answers without %s:\n got %+v\nwant %+v", path, got, want)
			}
		})
	}
}

// restoreFixtures are modules whose importers see a value that reaches
// them differently when their imports are restored from export data.
var restoreFixtures = map[string]map[string]string{
	// Export data shares an unnamed type by identity: join's A and B have
	// one []int when original and facade are checked with it, and two when
	// both are restored from separate exports.
	"type shared by two imports": {
		"original/original.go": "package original\n\nvar Value = []int{}\n",
		"facade/facade.go":     "package facade\n\nimport \"example.test/chain/original\"\n\nvar Copy = original.Value\n",
		"join/join.go": "package join\n\nimport (\n\t\"example.test/chain/facade\"\n\t\"example.test/chain/original\"\n)\n\n" +
			"var A = original.Value\n\nvar B = facade.Copy\n",
		"consumer/consumer.go": "package consumer\n\nimport \"example.test/chain/join\"\n\nvar N = len(join.A) + len(join.B)\n",
	},
	// The same typed value is a fraction checked from source and a binary
	// float read back from export data.
	"typed float constants": {
		"base/base.go":         "package base\n\nconst X float64 = 0.1\n\nconst S float32 = 0.1\n\nconst C complex128 = 0.1 + 0.2i\n",
		"facade/facade.go":     "package facade\n\nimport \"example.test/chain/base\"\n\nconst Y = base.X\n\nconst T = base.S\n\nconst D = base.C\n",
		"consumer/consumer.go": "package consumer\n\nimport \"example.test/chain/facade\"\n\nvar V = facade.Y + real(facade.D) + float64(facade.T)\n",
	},
}

func TestRestoreWithoutAnySetOfPayloadsChecksOnlyThose(t *testing.T) {
	for name, files := range restoreFixtures {
		t.Run(name, func(t *testing.T) {
			dir := writeChain(t, files)
			writeChainFile(t, dir, "go.mod", chainFiles["go.mod"])
			store := newMemoryStore()
			_, keys := storeLifetime(t, store, dir)
			var paths []string
			for path, key := range keys {
				if _, stored := store.payloads[key]; stored {
					paths = append(paths, path)
				}
			}
			slices.Sort(paths)
			if len(paths) != len(files) {
				t.Fatalf("stored %v", paths)
			}
			for mask := 1; mask < 1<<len(paths); mask++ {
				partial := newMemoryStore()
				maps.Copy(partial.payloads, store.payloads)
				var removed []string
				for i, path := range paths {
					if mask&(1<<i) != 0 {
						delete(partial.payloads, keys[path])
						removed = append(removed, path)
					}
				}
				work, restored := storeLifetime(t, partial, dir)
				if work.TypeChecks != len(removed) || work.StoreHits != len(paths)-len(removed) || !maps.Equal(restored, keys) {
					t.Errorf("restore without %v: %d type checks, %d store hits, keys changed %v",
						removed, work.TypeChecks, work.StoreHits, !maps.Equal(restored, keys))
				}
			}
		})
	}
}

// Export data records an untyped float's exact representation, so a package
// that derives its own constant from a restored one computes what it
// computes with its import checked. Its importers keep their keys and are
// restored.
func TestRestoredUntypedConstantKeepsItsImporters(t *testing.T) {
	for _, value := range []string{"1.0 / 3", "0.5", "real(1i)", "real(1<<90 + 1i)"} {
		t.Run(value, func(t *testing.T) {
			dir := writeChain(t, map[string]string{
				"go.mod": chainFiles["go.mod"],
				"q/q.go": "package q\n\nconst X = " + value + "\n",
				"p/p.go": "package p\n\nimport \"example.test/chain/q\"\n\nconst Y = q.X\n",
				"r/r.go": "package r\n\nimport \"example.test/chain/p\"\n\nvar V = p.Y\n",
			})
			store := newMemoryStore()
			_, keys := storeLifetime(t, store, dir)
			partial := newMemoryStore()
			maps.Copy(partial.payloads, store.payloads)
			delete(partial.payloads, keys["example.test/chain/p"])
			work, restored := storeLifetime(t, partial, dir)
			if work.TypeChecks != 1 || restored["example.test/chain/r"] != keys["example.test/chain/r"] {
				t.Fatalf("restore without p: %d type checks, r's key changed %v", work.TypeChecks,
					restored["example.test/chain/r"] != keys["example.test/chain/r"])
			}
		})
	}
}

// The legacy gcexportdata export rounds an untyped float to 512 bits, and
// the two values below round alike there; local exports keep the exact value.
// An importer computing 1/(Y-1.0/3) divides by zero with the first and
// accepts the second, so an edit between them must check every importer
// again.
func TestConstantEditBelowFloatPrecisionChecksItsImporters(t *testing.T) {
	files := map[string]string{
		"go.mod": chainFiles["go.mod"],
		"q/q.go": "package q\n\nconst X = 1.0 / 3\n",
		"p/p.go": "package p\n\nimport \"example.test/chain/q\"\n\nconst Y = q.X\n",
		"r/r.go": "package r\n\nimport \"example.test/chain/p\"\n\nvar V = p.Y\n",
	}
	dir := writeChain(t, files)
	store := newMemoryStore()
	_, keys := storeLifetime(t, store, dir)
	writeChainFile(t, dir, "q/q.go", "package q\n\nconst X = 1.0/3 + 0x1p-600\n")
	work, edited := storeLifetime(t, store, dir)
	if work.TypeChecks != 3 || edited["example.test/chain/r"] == keys["example.test/chain/r"] {
		t.Fatalf("restart after the edit: %d type checks, r's key changed %v", work.TypeChecks,
			edited["example.test/chain/r"] != keys["example.test/chain/r"])
	}
}

// storeLifetime attaches dir to a new engine with store and returns the keys
// of the packages it did not load from compiler export data.
func storeLifetime(t *testing.T, store ArtifactStore, dir string) (Work, map[string]string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	persister := NewPersister(store, 4)
	engine := persistEngine(t, persister)
	published, err := engine.Attach(ctx, "chain", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	keys := make(map[string]string)
	engine.mu.RLock()
	for path, pkg := range engine.base {
		if pkg.artifact != nil && pkg.artifact.compilerExport == "" {
			keys[path] = pkg.artifact.key
		}
	}
	engine.mu.RUnlock()
	closePersister(t, persister)
	return published.Work, keys
}

func TestLineShiftInAnImportKeepsItsImporters(t *testing.T) {
	dir := writeChain(t, chainFiles)
	store := newMemoryStore()
	_, _, before := chainLifetime(t, store, dir)
	// Every declaration in a moves down a line; its API does not change.
	writeChainFile(t, dir, "a/a.go", "package a\n\n// A comment moves every later declaration.\n"+strings.TrimPrefix(chainFiles["a/a.go"], "package a\n\n"))
	work, _, got := chainLifetime(t, store, dir)
	if work.TypeChecks != 1 || work.StoreHits != len(store.payloads)-2 {
		t.Fatalf("restart after a line shift in a: %+v; the store holds %d payloads", work, len(store.payloads))
	}
	if _, _, want := chainLifetime(t, nil, dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("answers after the shift:\n got %+v\nwant %+v", got, want)
	}
	// The declarations of a's field, method, and function moved with it.
	for _, i := range []int{0, 6, 8, 10, 12} {
		if len(got[i]) == 0 || !strings.HasSuffix(got[i][0].File, "a.go") {
			t.Fatalf("answer %d after the shift: %+v", i, got[i])
		}
		if moved := got[i][0]; moved.StartLine != before[i][0].StartLine+1 {
			t.Fatalf("answer %d: declaration at line %d, was %d", i, moved.StartLine, before[i][0].StartLine)
		}
	}

	// An API change still reaches every importer that sees it.
	writeChainFile(t, dir, "a/a.go", strings.Replace(chainFiles["a/a.go"], "N, M int\n", "N, M int\n\tExtra bool\n", 1))
	work, _, got = chainLifetime(t, store, dir)
	if work.TypeChecks < 3 {
		t.Fatalf("restart after an API change in a checked %d packages", work.TypeChecks)
	}
	if _, _, want := chainLifetime(t, nil, dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("answers after the API change:\n got %+v\nwant %+v", got, want)
	}
}

func TestImportedObjectWithoutAnObjectPathHasNoKey(t *testing.T) {
	const text = "package self\n\nvar _ = x\n"
	for _, test := range []struct {
		name    string
		foreign bool
	}{{"declaring package", false}, {"importer", true}} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "self.go", text, 0)
		if err != nil {
			t.Fatal(err)
		}
		self := types.NewPackage("example.test/self", "self")
		owner := self
		if test.foreign {
			owner = types.NewPackage("example.test/other", "other")
		}
		// No object path reaches an object outside its package's scope.
		other := fset.AddFile("other.go", -1, 64)
		other.SetLines([]int{0, 32})
		hidden := types.NewVar(other.Pos(40), owner, "x", types.Typ[types.Int])
		var use *ast.Ident
		ast.Inspect(file, func(node ast.Node) bool {
			if ident, ok := node.(*ast.Ident); ok && ident.Name == "x" {
				use = ident
			}
			return true
		})
		info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{use: hidden}}
		facts := &plainFacts{}
		facts.index(fset, []source{{name: "self.go", data: []byte(text)}}, info, self, nil)
		sites := facts.byFile["self.go"]
		if len(sites) != 1 || sites[0].supported == test.foreign {
			t.Fatalf("%s: occurrences %+v", test.name, sites)
		}
	}
}
