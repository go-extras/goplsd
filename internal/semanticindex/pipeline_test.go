package semanticindex

import (
	"bytes"
	"fmt"
	"go/token"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

const pipelinePackages = 24

// writePipelineFixture writes a chain of packages in which every third one
// also imports an earlier package, so checks, fact jobs, and packages parsed
// ahead share types.
func writePipelineFixture(t *testing.T, root string) {
	t.Helper()
	writeDeclarationFixture(t, root, "go.mod", "module example.test/pipeline\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, root, "p00/p.go", "package p00\n\nimport \"strings\"\n\ntype T struct{ B strings.Builder }\n\nfunc (t *T) Len() int { return t.B.Len() }\n")
	for i := 1; i < pipelinePackages; i++ {
		var text strings.Builder
		fmt.Fprintf(&text, "package p%02d\n\nimport (\n\t\"strings\"\n\n\t\"example.test/pipeline/p%02d\"\n", i, i-1)
		if i%3 == 0 {
			fmt.Fprintf(&text, "\t\"example.test/pipeline/p%02d\"\n", i/3-1)
		}
		fmt.Fprintf(&text, ")\n\ntype T struct{ *p%02d.T }\n\nfunc (t *T) Trim(s string) string { return strings.TrimSpace(s) }\n\nfunc Use(t *T) int { return t.Len() }\n", i-1)
		if i%3 == 0 {
			fmt.Fprintf(&text, "\nfunc Early(t *p%02d.T) int { return t.Len() }\n", i/3-1)
		}
		writeDeclarationFixture(t, root, fmt.Sprintf("p%02d/p.go", i), text.String())
		writeDeclarationFixture(t, root, fmt.Sprintf("p%02d/q.go", i), fmt.Sprintf("package p%02d\n\nvar V = Use(&T{})\n", i))
	}
}

func TestPipelineBuildsTheSameArtifacts(t *testing.T) {
	for name, cached := range map[string]bool{"cached dependencies": true, "empty build cache": false} {
		t.Run(name, func(t *testing.T) { testPipelineArtifacts(t, cached) })
	}
}

func testPipelineArtifacts(t *testing.T, cached bool) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writePipelineFixture(t, root)
	_, prepared := declarationTestIndex(t)
	environment := prepared.environment
	if cached {
		buildDependencies(t, environment, root)
	} else {
		environment = append(slices.Clone(environment), "GOCACHE="+t.TempDir())
	}
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 200, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	build := func(cpus int) (Work, map[string][]byte) {
		t.Helper()
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(cpus))
		_, engine := declarationTestIndex(t)
		engine.environment, engine.layout = environment, "postings"
		engine.maxBytes, engine.maxFiles = 128<<20, 20000
		publication, err := engine.AttachObserved(t.Context(), "pipeline", root, nil, inputs, true, Workspace{})
		if err != nil {
			t.Fatal(err)
		}
		current, err := engine.find(Query{Checkout: publication.Checkout, Generation: publication.Generation})
		if err != nil {
			t.Fatal(err)
		}
		encoded := make(map[string][]byte)
		current.eachPackage(func(name string, pkg binding) bool {
			// A dependency with a compiler export has no artifact to compare.
			if pkg.workspace || pkg.artifact != nil && pkg.artifact.exports != nil {
				if encoded[name], err = encodeArtifact(pkg.artifact); err != nil {
					t.Fatalf("encode %s: %v", name, err)
				}
			}
			return true
		})
		return publication.Work, encoded
	}
	serial, want := build(1)
	beside, got := build(4)
	if checked := serial.StageNanos["uncached-export-check"] > 0; checked == cached {
		t.Fatalf("dependencies checked from source: %v", checked)
	}
	if len(want) < pipelinePackages || cached != (len(want) == pipelinePackages) || !maps.EqualFunc(want, got, bytes.Equal) {
		for _, name := range slices.Sorted(maps.Keys(want)) {
			if !bytes.Equal(want[name], got[name]) {
				t.Errorf("%s differs from the serial build", name)
			}
		}
		t.Fatalf("serial build has %d artifacts, the other %d", len(want), len(got))
	}
	if cached && serial.Parses != 2*pipelinePackages-1 || beside.Parses != serial.Parses || beside.TypeChecks != serial.TypeChecks ||
		beside.LogicalBytesRead != serial.LogicalBytesRead || beside.FactBytes != serial.FactBytes {
		t.Fatalf("serial work %+v\nother work %+v", serial, beside)
	}
}

func TestParseAheadFollowsMisses(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var order []packageInput
	for i := range 8 {
		name := fmt.Sprintf("p%d", i)
		text := "package " + name + "\n"
		if i == 6 {
			text = "package broken(\n"
		}
		writeDeclarationFixture(t, root, name+"/p.go", text)
		order = append(order, packageInput{Name: name, ImportPath: name, Dir: filepath.Join(root, name), GoFiles: []string{"p.go"}})
	}
	order[5].ExportPending = true
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	stats := Work{StageNanos: make(map[string]int64)}
	builder := &keyBuilder{ctx: t.Context(), root: root, workspace: inputs.Entries, stats: &stats}
	fset := token.NewFileSet()

	ahead := newParseAhead(builder, order, fset, newCPUSlots())
	defer ahead.stop()
	for i := range parseAheadAfter - 1 {
		ahead.miss(i)
	}
	ahead.hit(parseAheadAfter - 1)
	if len(ahead.parsed) != 0 {
		t.Fatalf("parsed %d packages before %d misses in a row", len(ahead.parsed), parseAheadAfter)
	}
	for range parseAheadAfter {
		ahead.miss(3)
	}
	if got := slices.Sorted(maps.Keys(ahead.parsed)); !slices.Equal(got, []int{4, 6, 7}) {
		t.Fatalf("parsed packages %v", got)
	}
	// A hit frees its room, a failure is left to the build, and a taken
	// package brings its counters.
	ahead.hit(4)
	if pkg := ahead.take(6, &stats); pkg != nil {
		t.Fatalf("took a package that does not parse: %+v", pkg)
	}
	pkg := ahead.take(7, &stats)
	if pkg == nil || len(pkg.files) != 1 || pkg.sources[0].name != "p7/p.go" || string(pkg.sources[0].data) != "package p7\n" {
		t.Fatalf("parsed package: %+v", pkg)
	}
	if ahead.bytes != 0 || len(ahead.parsed) != 0 || stats.Parses != 1 || stats.LogicalBytesRead != pkg.size {
		t.Fatalf("left %d bytes in %d packages, stats %+v", ahead.bytes, len(ahead.parsed), stats)
	}
}
