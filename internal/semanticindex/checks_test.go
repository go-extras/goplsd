package semanticindex

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"go/types"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

const checkGraphLeaves = 12

// writeCheckGraph writes a module whose packages form a wide fan-out of
// leaves, a diamond over two of them, and a deep chain, all joined by a
// root. Types of each package appear in the API of its importers, so their
// keys depend on the API of their imports. A leaf in broken has a type error.
func writeCheckGraph(t *testing.T, root string, broken ...int) {
	t.Helper()
	writeDeclarationFixture(t, root, "go.mod", "module example.test/graph\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, root, "base/base.go", `package base

import "strings"

type ID int

func (id ID) String() string { return strings.Repeat("x", int(id)) }

type Shape interface{ Area() float64 }

type Box[T any] struct{ V T }

func (b Box[T]) Get() T { return b.V }

type Builder struct{ strings.Builder }
`)
	for i := range checkGraphLeaves {
		text := fmt.Sprintf(`package leaf%02[1]d

import (
	"strings"

	"example.test/graph/base"
)

type Square struct {
	Side float64
	ID   base.ID
}

func (s Square) Area() float64 { return s.Side * s.Side }

var Shape base.Shape = Square{Side: %[1]d}

var Box = base.Box[Square]{V: Square{Side: %[1]d}}

var Text strings.Builder

func New() base.Shape { return Box.Get() }
`, i)
		if slices.Contains(broken, i) {
			text += fmt.Sprintf("\nvar Broken int = \"leaf%02d\"\n", i)
		}
		writeDeclarationFixture(t, root, fmt.Sprintf("leaf%02d/leaf.go", i), text)
	}
	for i, side := range []string{"left", "right"} {
		writeDeclarationFixture(t, root, side+"/"+side+".go", fmt.Sprintf(`package %[1]s

import (
	"example.test/graph/base"
	"example.test/graph/leaf%02[2]d"
)

type Pair struct {
	S base.Shape
	L leaf%02[2]d.Square
}

func Make() Pair { return Pair{S: leaf%02[2]d.New(), L: leaf%02[2]d.Square{Side: 2}} }
`, side, i))
	}
	writeDeclarationFixture(t, root, "join/join.go", `package join

import (
	"example.test/graph/left"
	"example.test/graph/right"
)

func Sum() float64 { return left.Make().S.Area() + right.Make().L.Area() }
`)
	const chain = 8
	for i := range chain {
		previous, link := "", "*Link"
		if i > 0 {
			previous, link = fmt.Sprintf("\t\"example.test/graph/chain%02d\"\n", i-1), fmt.Sprintf("*chain%02d.Link", i-1)
		}
		writeDeclarationFixture(t, root, fmt.Sprintf("chain%02d/chain.go", i), fmt.Sprintf(`package chain%02d

import (
	"example.test/graph/base"
%s)

type Link struct {
	Prev %s
	Box  base.Box[int]
}

func (l *Link) Depth() int {
	if l.Prev == nil {
		return 0
	}
	return l.Prev.Depth() + 1
}
`, i, previous, link))
	}
	var text strings.Builder
	text.WriteString("package root\n\nimport (\n")
	fmt.Fprintf(&text, "\t\"example.test/graph/chain%02d\"\n\t\"example.test/graph/join\"\n", chain-1)
	for i := range checkGraphLeaves {
		fmt.Fprintf(&text, "\t\"example.test/graph/leaf%02d\"\n", i)
	}
	text.WriteString(")\n\nfunc Total() float64 {\n\ttotal := join.Sum()\n")
	for i := range checkGraphLeaves {
		fmt.Fprintf(&text, "\ttotal += leaf%02d.New().Area()\n", i)
	}
	fmt.Fprintf(&text, "\tvar link chain%02d.Link\n\treturn total + float64(link.Depth())\n}\n", chain-1)
	writeDeclarationFixture(t, root, "root/root.go", text.String())
}

// checkGraphEnvironment returns the environment of a fixture build, with the
// compiler exports of its dependencies in the build cache when cached.
func checkGraphEnvironment(t *testing.T, root string, cached bool) []string {
	t.Helper()
	_, prepared := declarationTestIndex(t)
	environment := prepared.environment
	if cached {
		buildDependencies(t, environment, root)
		return environment
	}
	return append(slices.Clone(environment), "GOCACHE="+t.TempDir())
}

// newCheckGraphEngine returns a new engine for the graph at root and a
// function that attaches the graph to it.
func newCheckGraphEngine(t *testing.T, root string, environment []string, hooks *checkHooks,
) (*Engine, func(context.Context) (Publication, error)) {
	t.Helper()
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 200, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, engine := declarationTestIndex(t)
	engine.environment, engine.layout = environment, "postings"
	engine.maxBytes, engine.maxFiles = 128<<20, 20000
	engine.checkHooks = hooks
	return engine, func(ctx context.Context) (Publication, error) {
		return engine.AttachObserved(ctx, "graph", root, nil, inputs, true, Workspace{})
	}
}

// attachCheckGraph attaches root to a new engine whose builds use cpus CPUs.
func attachCheckGraph(ctx context.Context, t *testing.T, root string, environment []string, cpus int, hooks *checkHooks,
) (*Engine, Publication, error) {
	t.Helper()
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(cpus))
	engine, attach := newCheckGraphEngine(t, root, environment, hooks)
	publication, err := attach(ctx)
	return engine, publication, err
}

// checkGraphResult describes a published build: the key, importer key and
// encoded artifact of each package, and the answers to a few queries.
func checkGraphResult(t *testing.T, root string, engine *Engine, publication Publication) map[string]string {
	t.Helper()
	current, err := engine.find(Query{Checkout: publication.Checkout, Generation: publication.Generation})
	if err != nil {
		t.Fatal(err)
	}
	result := make(map[string]string)
	current.eachPackage(func(name string, pkg binding) bool {
		encoded := ""
		// A dependency with a compiler export has no artifact to compare.
		if pkg.workspace || pkg.artifact.exports != nil {
			data, err := encodeArtifact(pkg.artifact)
			if err != nil {
				t.Fatalf("encode %s: %v", name, err)
			}
			encoded = hex.EncodeToString(data)
		}
		result[name] = pkg.artifact.key + " " + pkg.artifact.importerKey + " " + encoded
		return true
	})
	source, err := os.ReadFile(filepath.Join(root, "root", "root.go")) // #nosec G304 -- the test owns the fixture.
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []struct {
		name       string
		references bool
	}{{"Area", true}, {"Area", false}, {"New", false}, {"Depth", true}, {"Sum", false}} {
		answer, err := engine.Lookup(t.Context(), Query{Checkout: publication.Checkout, Generation: publication.Generation,
			File: "root/root.go", Offset: strings.Index(string(source), query.name), IncludeDeclaration: true}, query.references)
		if err != nil {
			t.Fatalf("look up %s: %v", query.name, err)
		}
		result[fmt.Sprintf("query %s %t", query.name, query.references)] = fmt.Sprint(answer.Locations)
	}
	return result
}

// TestParallelChecksPublishTheSameResult builds a graph with diamonds, a deep
// chain and a wide fan-out with one CPU and with several, and requires the
// same keys, artifacts and answers from every build.
func TestParallelChecksPublishTheSameResult(t *testing.T) {
	for name, cached := range map[string]bool{"cached dependencies": true, "empty build cache": false} {
		t.Run(name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			writeCheckGraph(t, root)
			environment := checkGraphEnvironment(t, root, cached)
			engine, publication, err := attachCheckGraph(t.Context(), t, root, environment, 1, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := checkGraphResult(t, root, engine, publication)
			if len(want) < checkGraphLeaves+20 {
				t.Fatalf("serial build published %d entries", len(want))
			}
			for range 2 {
				engine, parallel, err := attachCheckGraph(t.Context(), t, root, environment, 4, nil)
				if err != nil {
					t.Fatal(err)
				}
				got := checkGraphResult(t, root, engine, parallel)
				if !maps.Equal(want, got) {
					for _, name := range slices.Sorted(maps.Keys(want)) {
						if want[name] != got[name] {
							t.Errorf("%s differs from the serial build:\n%.200s\n%.200s", name, want[name], got[name])
						}
					}
					t.Fatalf("serial build has %d entries, the parallel one %d", len(want), len(got))
				}
				if parallel.Work.TypeChecks != publication.Work.TypeChecks || parallel.Work.Parses != publication.Work.Parses ||
					parallel.Work.Misses != publication.Work.Misses || parallel.Work.FactBytes != publication.Work.FactBytes {
					t.Fatalf("serial work %+v\nparallel work %+v", publication.Work, parallel.Work)
				}
			}
		})
	}
}

// overlapHook makes each check of a leaf wait until another leaf is checked
// at the same time, or until a timeout, and records the most leaves checked
// at once. A build that checks one package at a time reaches only one.
type overlapHook struct {
	active, peak atomic.Int32
	reached      chan struct{}
	once         sync.Once
}

func newOverlapHook() *overlapHook {
	return &overlapHook{reached: make(chan struct{})}
}

func (h *overlapHook) started(path string) {
	if !strings.Contains(path, "/leaf") {
		return
	}
	n := h.active.Add(1)
	defer h.active.Add(-1)
	for {
		peak := h.peak.Load()
		if n <= peak || h.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	if n >= 2 {
		h.once.Do(func() { close(h.reached) })
	}
	select {
	case <-h.reached:
	case <-time.After(10 * time.Second):
		h.once.Do(func() { close(h.reached) })
	}
}

// TestIndependentMissesAreCheckedAtOnce requires two leaves of the graph to
// hold CPU slots for their checks at the same time.
func TestIndependentMissesAreCheckedAtOnce(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeCheckGraph(t, root)
	environment := checkGraphEnvironment(t, root, true)
	hook := newOverlapHook()
	_, publication, err := attachCheckGraph(t.Context(), t, root, environment, 4, &checkHooks{started: hook.started})
	if err != nil {
		t.Fatal(err)
	}
	if peak := hook.peak.Load(); peak < 2 {
		t.Fatalf("at most %d leaf checked at once, work %+v", peak, publication.Work)
	}
}

// TestConcurrentChecksShareImportedTypes checks leaves at the same time
// against one dependency, first checked in the same build and then decoded
// from its export data, and requires each leaf to get the same types.
func TestConcurrentChecksShareImportedTypes(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeCheckGraph(t, root)
	environment := checkGraphEnvironment(t, root, true)
	_, engine := declarationTestIndex(t)
	engine.environment, engine.layout = environment, "postings"
	engine.maxBytes, engine.maxFiles = 128<<20, 20000

	attach := func(checkout, dir string) map[string]*types.Package {
		t.Helper()
		hook := newOverlapHook()
		var mu sync.Mutex
		checked := make(map[string]*types.Package)
		engine.checkHooks = &checkHooks{started: hook.started, checked: func(path string, pkg *types.Package, err error) {
			if err != nil {
				t.Errorf("check %s: %v", path, err)
			}
			mu.Lock()
			defer mu.Unlock()
			checked[path] = pkg
		}}
		inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{dir}, MaxFiles: 200, MaxBytes: 1 << 20, MaxRegistrations: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.AttachObserved(t.Context(), checkout, dir, nil, inputs, true, Workspace{}); err != nil {
			t.Fatal(err)
		}
		if hook.peak.Load() < 2 {
			t.Fatalf("%s checked one leaf at a time", checkout)
		}
		return checked
	}
	requireShared := func(checked map[string]*types.Package, base string) {
		t.Helper()
		var shape, builder *types.TypeName
		leaves := 0
		for path, pkg := range checked {
			if !strings.Contains(path, "/leaf") {
				continue
			}
			leaves++
			// Shape has the type base.Shape, and Text the type strings.Builder
			// from a compiler export.
			for name, want := range map[string]**types.TypeName{"Shape": &shape, "Text": &builder} {
				named, ok := pkg.Scope().Lookup(name).Type().(*types.Named)
				if !ok {
					t.Fatalf("%s.%s has type %v", path, name, pkg.Scope().Lookup(name).Type())
				}
				if *want == nil {
					*want = named.Obj()
				} else if named.Obj() != *want || !types.Identical(named, (*want).Type()) {
					t.Fatalf("%s.%s has a type of its own: %v", path, name, named)
				}
			}
		}
		if leaves < 2 || shape.Pkg().Path() != base || builder.Pkg().Path() != "strings" {
			t.Fatalf("compared %d leaves, types %v and %v", leaves, shape, builder)
		}
	}
	requireShared(attach("graph", root), "example.test/graph/base")

	// A second checkout with other leaves misses them, and imports base from
	// the artifact of the first.
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeCheckGraph(t, other)
	for i := range checkGraphLeaves {
		name := fmt.Sprintf("leaf%02d/leaf.go", i)
		data, err := os.ReadFile(filepath.Join(other, name)) // #nosec G304 -- the test owns the fixture.
		if err != nil {
			t.Fatal(err)
		}
		writeDeclarationFixture(t, other, name, string(data)+"\nvar Edited = true\n")
	}
	checked := attach("other", other)
	if checked["example.test/graph/base"] != nil {
		t.Fatal("the second checkout checked base again")
	}
	requireShared(checked, "example.test/graph/base")
}

// TestParallelBuildReportsTheEarliestFailure breaks two leaves and lets one
// fail while the other waits in its check. The build must report the
// earlier leaf, as a build that checks one package at a time does. When the
// earlier leaf fails first, the dispatcher must refuse the imports of the
// later one.
func TestParallelBuildReportsTheEarliestFailure(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeCheckGraph(t, root, 3, 9)
	environment := checkGraphEnvironment(t, root, true)
	_, _, serial := attachCheckGraph(t.Context(), t, root, environment, 1, nil)
	if serial == nil || !strings.Contains(serial.Error(), "leaf03") {
		t.Fatalf("serial build returned %v", serial)
	}
	for _, tc := range []struct {
		name          string
		first, waiter string
		abandoned     bool
	}{
		{name: "later leaf fails first", first: "/leaf09", waiter: "/leaf03"},
		{name: "earlier leaf fails first", first: "/leaf03", waiter: "/leaf09", abandoned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 3 {
				waiterStarted, firstFailed := make(chan struct{}), make(chan struct{})
				var once sync.Once
				var waiterErr error
				hooks := &checkHooks{
					started: func(path string) {
						var wait <-chan struct{}
						switch {
						case strings.HasSuffix(path, tc.first):
							wait = waiterStarted
						case strings.HasSuffix(path, tc.waiter):
							close(waiterStarted)
							wait = firstFailed
						default:
							return
						}
						select {
						case <-wait:
						case <-time.After(10 * time.Second):
						}
					},
					checked: func(path string, _ *types.Package, err error) {
						if strings.HasSuffix(path, tc.first) && err != nil {
							once.Do(func() { close(firstFailed) })
						}
						if strings.HasSuffix(path, tc.waiter) {
							waiterErr = err
						}
					},
				}
				_, _, err := attachCheckGraph(t.Context(), t, root, environment, 4, hooks)
				select {
				case <-firstFailed:
				default:
					t.Fatalf("%s did not fail while %s waited", tc.first, tc.waiter)
				}
				if err == nil || err.Error() != serial.Error() {
					t.Fatalf("parallel build returned %v, serial %v", err, serial)
				}
				if tc.abandoned && (waiterErr == nil || !strings.Contains(waiterErr.Error(), errCheckAbandoned.Error())) {
					t.Fatalf("%s returned %v, want its imports refused", tc.waiter, waiterErr)
				}
			}
		})
	}
}

// TestDecodeIntoAPartialPackageWaitsForOtherChecks loads p's import a from
// its export data while no other check runs, which creates a part of s:
// the API of a holds a type of s. Then hold and use are checked at the same
// time, and use imports s itself. Decoding s adds to that part, which hold
// can reach through p, so use must not get s while hold runs.
func TestDecodeIntoAPartialPackageWaitsForOtherChecks(t *testing.T) {
	previous := runtime.GOMAXPROCS(4)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	const module = "example.test/partial"
	write := func(root, edit string) {
		writeDeclarationFixture(t, root, "go.mod", "module "+module+"\n\ngo 1.26.11\n")
		writeDeclarationFixture(t, root, "s/s.go", "package s\n\ntype T struct{ N int }\n\nfunc (T) M() int { return 1 }\n\ntype U int\n")
		writeDeclarationFixture(t, root, "a/a.go", "package a\n\nimport \""+module+"/s\"\n\ntype W struct{ T s.T }\n\nfunc New() W { return W{} }\n")
		writeDeclarationFixture(t, root, "p/p.go", "package p\n\nimport \""+module+"/a\"\n\nvar V = a.New()\n"+edit)
		writeDeclarationFixture(t, root, "hold/hold.go", "package hold\n\nimport \""+module+"/p\"\n\nvar H = p.V\n"+edit)
		writeDeclarationFixture(t, root, "use/use.go", "package use\n\nimport (\n\t\""+module+"/p\"\n\t\""+module+"/s\"\n)\n\n"+
			"var Y = p.V\n\nvar U s.U\n"+edit)
	}
	_, engine := declarationTestIndex(t)
	engine.layout, engine.maxBytes, engine.maxFiles = "postings", 128<<20, 20000
	attach := func(ctx context.Context, checkout, root string) error {
		inputs, err := watch.Scan(ctx, watch.Options{Roots: []string{root}, MaxFiles: 200, MaxBytes: 1 << 20, MaxRegistrations: 1})
		if err != nil {
			return err
		}
		_, err = engine.AttachObserved(ctx, checkout, root, nil, inputs, true, Workspace{})
		return err
	}
	first, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(first, "")
	if err := attach(t.Context(), "first", first); err != nil {
		t.Fatal(err)
	}
	// A second checkout takes s and a from the artifacts of the first and
	// checks the others, p alone before hold and use.
	second, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(second, "\nvar Edited = true\n")
	holdStarted, useStarted, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	waiting := make(chan struct{})
	var releaseOnce, waitingOnce sync.Once
	ctx, cancel := context.WithCancel(t.Context())
	checked := make(map[string]*types.Package)
	engine.checkHooks = &checkHooks{
		started: func(path string) {
			switch path {
			case module + "/hold":
				close(holdStarted)
				<-release
			case module + "/use":
				select {
				case <-holdStarted:
					close(useStarted)
				case <-ctx.Done():
				}
			}
		},
		checked: func(path string, pkg *types.Package, err error) {
			if err != nil {
				t.Errorf("check %s: %v", path, err)
			}
			checked[path] = pkg
			if path == module+"/use" {
				select {
				case <-release:
				default:
					t.Error("use was checked while hold ran, so s was extended under a running check")
				}
			}
		},
		quiescing: func(path string) {
			if path == module+"/s" {
				waitingOnce.Do(func() { close(waiting) })
			}
		},
	}
	done, exited := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(exited)
		done <- attach(ctx, "second", second)
	}()
	// Join even if a timeout fires before either checker starts. The
	// result may already have been consumed by a failing assertion.
	t.Cleanup(func() {
		cancel()
		releaseOnce.Do(func() { close(release) })
		<-exited
	})
	select {
	case <-useStarted:
	case err := <-done:
		t.Fatalf("build returned %v before use started", err)
	case <-time.After(time.Minute):
		t.Fatal("use did not start")
	}
	// The decode of s for use must wait while hold runs. The hook runs inside
	// that wait, so hold is released only once the dispatcher waits for it.
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("build returned %v while hold ran", err)
	case <-time.After(time.Minute):
		t.Fatal("the decode of s did not wait for the other checks")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("build did not finish")
	}
	if checked[module+"/s"] != nil || checked[module+"/a"] != nil || checked[module+"/p"] == nil {
		t.Fatalf("the second checkout checked %v", slices.Sorted(maps.Keys(checked)))
	}
	use := checked[module+"/use"]
	value, ok := use.Scope().Lookup("Y").Type().Underlying().(*types.Struct)
	if !ok {
		t.Fatalf("use.Y has type %v", use.Scope().Lookup("Y").Type())
	}
	field, ok := value.Field(0).Type().(*types.Named)
	if !ok {
		t.Fatalf("p.V.T has type %v", value.Field(0).Type())
	}
	var imported *types.Package
	for _, pkg := range use.Imports() {
		if pkg.Path() == module+"/s" {
			imported = pkg
		}
	}
	if imported == nil || imported.Scope().Lookup("T") != field.Obj() || imported.Scope().Lookup("U") == nil {
		t.Fatalf("use imports s %v, and p.V.T has type %v", imported, field)
	}
}

// TestParallelBudgetFailsAtTheSamePackage ends the input budget inside a
// package of a chain. The leaves follow the chain in the order of the graph,
// but a parallel build can key them first, since only base precedes them.
// The build must still fail at that package and check the same packages as
// a build with one CPU. The fixture imports nothing outside the module, so
// the budget counts only its own files.
func TestParallelBudgetFailsAtTheSamePackage(t *testing.T) {
	const module, target = "example.test/budget", "example.test/budget/chain05"
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "go.mod", "module "+module+"\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, root, "base/base.go", "package base\n\ntype ID int\n")
	var imports strings.Builder
	for i := range 8 {
		previous := "base"
		if i > 0 {
			previous = fmt.Sprintf("chain%02d", i-1)
		}
		text := fmt.Sprintf("package chain%02d\n\nimport %q\n\ntype ID = %s.ID\n", i, module+"/"+previous, previous)
		if module+fmt.Sprintf("/chain%02d", i) == target {
			// Half of the padding leaves room for go.mod, which the budget
			// also counts, and for the go list output, which it bounds.
			text += "\n// " + strings.Repeat("padding ", 50000) + "\n"
		}
		writeDeclarationFixture(t, root, fmt.Sprintf("chain%02d/chain.go", i), text)
	}
	fmt.Fprintf(&imports, "\t_ %q\n", module+"/chain07")
	for i := range checkGraphLeaves {
		writeDeclarationFixture(t, root, fmt.Sprintf("leaf%02d/leaf.go", i),
			fmt.Sprintf("package leaf%02d\n\nimport %q\n\nvar ID base.ID = %d\n", i, module+"/base", i))
		fmt.Fprintf(&imports, "\t_ %q\n", fmt.Sprintf("%s/leaf%02d", module, i))
	}
	writeDeclarationFixture(t, root, "root/root.go", "package root\n\nimport (\n"+imports.String()+")\n")
	environment := checkGraphEnvironment(t, root, false)
	build := func(cpus int, maxBytes int64) (Publication, []string, error) {
		t.Helper()
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(cpus))
		var order []string
		engine, attach := newCheckGraphEngine(t, root, environment, &checkHooks{checked: func(path string, _ *types.Package, _ error) {
			order = append(order, path)
		}})
		engine.maxBytes = maxBytes
		publication, err := attach(t.Context())
		return publication, order, err
	}
	publication, order, err := build(1, 128<<20)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.Index(order, target)
	if index < 1 || len(order) != checkGraphLeaves+10 {
		t.Fatalf("checked %v", order)
	}
	// The serial build checks in the order of the graph, and every package
	// is a miss.
	budget := publication.Work.ObservedKeyBytes
	for _, path := range order[index:] {
		budget -= packageBytes(t, root, strings.TrimPrefix(path, module+"/"))
	}
	budget += packageBytes(t, root, strings.TrimPrefix(target, module+"/")) / 2
	_, want, serial := build(1, budget)
	if !errors.Is(serial, ErrInputBudget) || !slices.Equal(want, order[:index]) {
		t.Fatalf("budget %d: serial build returned %v after checking %v, want %v", budget, serial, want, order[:index])
	}
	slices.Sort(want)
	for range 3 {
		_, got, err := build(4, budget)
		slices.Sort(got)
		if err == nil || err.Error() != serial.Error() || !slices.Equal(got, want) {
			t.Fatalf("parallel build returned %v after checking %v\nserial build returned %v after checking %v", err, got, serial, want)
		}
	}
}

// packageBytes returns the size of the Go files in dir under root.
func packageBytes(t *testing.T, root, dir string) int64 {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(root, dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("files of %s: %v %v", dir, files, err)
	}
	var total int64
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
	}
	return total
}

// TestParallelCheckReportsAChangedExportList lists exports that disagree with
// the graph. The checker of the fixture imports provider, which waits for
// that list, so the check fails on the import. The build must return the
// failure of the list, which the checker only reports as text.
func TestParallelCheckReportsAChangedExportList(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the go wrapper is a shell script")
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	root, _ := restartFixture(t, "Value(n int)", "Value(1)")
	buildDependencies(t, restartEnvironment(), root)
	wrapper := filepath.Join(t.TempDir(), "go")
	script := fmt.Sprintf("#!/bin/sh\nfor argument in \"$@\"; do\n  if [ \"$argument\" = -export ]; then\n    %q \"$@\" | sed 's/\"Name\": \"provider\"/\"Name\": \"renamed\"/'\n    exit 0\n  fi\ndone\nexec %q \"$@\"\n", goExe, goExe)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { // #nosec G306 -- the test runs its own wrapper.
		t.Fatal(err)
	}
	engine := New(Config{GoExecutable: wrapper, BuildKey: "restart-fixture", Reuse: true, Layout: "postings",
		Environment: testProfileEnvironment(t)})
	engine.maxBytes, engine.maxFiles = 128<<20, 20000
	var importErr error
	engine.checkHooks = &checkHooks{checked: func(path string, _ *types.Package, err error) {
		if path == "example.test/fixture" {
			importErr = err
		}
	}}
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = engine.AttachObserved(t.Context(), "restart", root, nil, inputs, true, Workspace{})
	if importErr == nil || !strings.Contains(importErr.Error(), "could not import example.test/provider") {
		t.Fatalf("the check of the fixture returned %v, want a failed import of provider", importErr)
	}
	if !errors.Is(err, ErrInputsChanged) {
		t.Fatalf("a different export list returned %v", err)
	}
}

// A dependency of a decode can fail to load because the build was canceled.
// When every other check then waits for an import, there is nothing to wait
// for, and the decode must still not start.
func TestCanceledBuildStartsNoDecode(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	d := &dispatcher{ctx: ctx, inflight: 2, blocked: 2}
	if err := d.quiesceFor("example.test/p"); !errors.Is(err, context.Canceled) {
		t.Fatalf("quiesceFor returned %v, want %v", err, context.Canceled)
	}
}

// The final event and cancellation can both be ready when the dispatcher
// enters select. Either outcome must stop the decode.
func TestCancelAtLastDecodeEvent(t *testing.T) {
	for range 64 {
		ctx, cancel := context.WithCancel(t.Context())
		d := &dispatcher{ctx: ctx, inflight: 1, events: make(chan checkEvent, 1),
			hooks: &checkHooks{quiescing: func(string) { cancel() }},
		}
		d.events <- checkEvent{}
		err := d.quiesceFor("example.test/p")
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("quiesceFor returned %v after cancellation with %d checks in flight", err, d.inflight)
		}
	}
}

// TestCanceledParallelBuildWaitsForItsChecks cancels a build while its
// workers are inside checks. The build must return the cancellation once
// those checks end, start no other check, and leave no check running.
func TestCanceledParallelBuildWaitsForItsChecks(t *testing.T) {
	const cpus = 4
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeCheckGraph(t, root)
	environment := checkGraphEnvironment(t, root, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var started, active atomic.Int32
	var returned, released atomic.Bool
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { released.Store(true); close(release) }) }
	full := make(chan struct{})
	hooks := &checkHooks{started: func(path string) {
		if returned.Load() {
			t.Errorf("checked %s after the build returned", path)
		}
		if !strings.Contains(path, "/leaf") {
			return
		}
		active.Add(1)
		defer active.Add(-1)
		if started.Add(1) == cpus {
			close(full)
		}
		<-release
	}}
	previous := runtime.GOMAXPROCS(cpus)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	_, attach := newCheckGraphEngine(t, root, environment, hooks)
	done, exited := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(exited)
		_, err := attach(ctx)
		returned.Store(true)
		if !released.Load() {
			t.Error("the build returned while its checks ran")
		}
		done <- err
	}()
	// A failed test still releases its checks and waits for the build.
	t.Cleanup(func() {
		cancel()
		open()
		select {
		case <-exited:
		case <-time.After(30 * time.Second):
			t.Error("the build did not return after the test")
		}
	})
	select {
	case <-full:
	case err := <-done:
		t.Fatalf("build returned %v before %d leaves were checked at once", err, cpus)
	case <-time.After(time.Minute):
		t.Fatal("leaves were not checked at once")
	}
	cancel()
	select {
	case err := <-done:
		t.Fatalf("build returned %v while its checks ran", err)
	case <-time.After(200 * time.Millisecond):
	}
	open()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled build returned %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("canceled build did not return")
	}
	if n := started.Load(); n != cpus || active.Load() != 0 {
		t.Fatalf("started %d leaf checks, %d still running", n, active.Load())
	}
}

// TestPositionHeapPopsInOrder covers the heap that keys and dispatches the
// lowest ready position first, which the earliest failure relies on.
func TestPositionHeapPopsInOrder(t *testing.T) {
	var h positionHeap
	for _, position := range []int{7, 3, 9, 0, 3, 12, 5, 1, 8} {
		h.push(position)
	}
	h.push(h.pop() + 20)
	var got []int
	for len(h) > 0 {
		got = append(got, h.pop())
	}
	if want := []int{1, 3, 3, 5, 7, 8, 9, 12, 20}; !slices.Equal(got, want) {
		t.Fatalf("popped %v, want %v", got, want)
	}
}
