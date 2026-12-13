package semanticindex

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"go/types"
	"maps"
	"os"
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

// TestParallelBuildReportsTheEarliestFailure breaks two leaves and lets the
// later one fail first. The build must report the earlier one, as a build
// that checks one package at a time does.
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
	for range 3 {
		laterFailed := make(chan struct{})
		var once sync.Once
		hooks := &checkHooks{
			started: func(path string) {
				if strings.HasSuffix(path, "/leaf03") {
					select {
					case <-laterFailed:
					case <-time.After(10 * time.Second):
					}
				}
			},
			checked: func(path string, _ *types.Package, err error) {
				if strings.HasSuffix(path, "/leaf09") && err != nil {
					once.Do(func() { close(laterFailed) })
				}
			},
		}
		_, _, err := attachCheckGraph(t.Context(), t, root, environment, 4, hooks)
		select {
		case <-laterFailed:
		default:
			t.Fatal("leaf09 did not fail before leaf03")
		}
		if err == nil || err.Error() != serial.Error() {
			t.Fatalf("parallel build returned %v, serial %v", err, serial)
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
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(cpus))
	_, attach := newCheckGraphEngine(t, root, environment, hooks)
	done := make(chan error, 1)
	go func() {
		_, err := attach(ctx)
		returned.Store(true)
		if !released.Load() {
			t.Error("the build returned while its checks ran")
		}
		done <- err
	}()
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
	released.Store(true)
	close(release)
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
