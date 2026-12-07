package semanticindex

import (
	"bytes"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLocalExportPreservesUntypedNumbers(t *testing.T) {
	const source = `package fixture

const Rational = 0.1
const Dyadic = 0.5
const Binary = 0x1p-6000
const Mixed = complex(0.5, 0x1p-6000)
const Imaginary = 1i
const Zero = 0.0i
const Real = real(1i)
const Imag = imag(1i)
const LargeReal = real(1<<90 + 1i)
type Named struct{}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := new(types.Config).Check("example.test/fixture", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var encoded bytes.Buffer
	if err := writeLocalExport(&encoded, fset, pkg); err != nil {
		t.Fatal(err)
	}
	bridge := types.NewPackage("example.test/bridge", "bridge")
	alias := types.NewTypeName(token.NoPos, bridge, "Alias", nil)
	types.NewAlias(alias, pkg.Scope().Lookup("Named").Type())
	bridge.Scope().Insert(alias)
	bridge.SetImports([]*types.Package{pkg})
	bridge.MarkComplete()
	var nested bytes.Buffer
	if err := writeLocalExport(&nested, fset, bridge); err != nil {
		t.Fatal(err)
	}
	decodedPositions := token.NewFileSet()
	imports := make(map[string]*types.Package)
	if _, err := readLocalExport(nested.Bytes(), decodedPositions, imports, bridge.Path()); err != nil {
		t.Fatal(err)
	}
	partial := imports[pkg.Path()]
	if partial == nil || partial.Complete() || partial.Scope().Lookup("Named") == nil {
		t.Fatalf("embedded named type did not create an incomplete package: %v", partial)
	}
	named := partial.Scope().Lookup("Named")
	restored, err := readLocalExport(encoded.Bytes(), decodedPositions, imports, pkg.Path())
	if err != nil {
		t.Fatal(err)
	}
	if restored != partial || restored.Scope().Lookup("Named") != named {
		t.Fatal("restoring constants split a partially decoded package")
	}
	for _, name := range pkg.Scope().Names() {
		before, ok := pkg.Scope().Lookup(name).(*types.Const)
		if !ok {
			continue
		}
		after, ok := restored.Scope().Lookup(name).(*types.Const)
		if !ok {
			t.Fatalf("restored package is missing constant %s", name)
		}
		if before.Type() != after.Type() {
			t.Fatalf("%s changed type from %s to %s", name, before.Type(), after.Type())
		}
		for _, part := range []func(constant.Value) constant.Value{constant.Real, constant.Imag} {
			want, got := part(before.Val()), part(after.Val())
			if reflect.TypeOf(constant.Val(want)) != reflect.TypeOf(constant.Val(got)) || want.ExactString() != got.ExactString() {
				t.Fatalf("%s changed from %T %s to %T %s", name, constant.Val(want), want.ExactString(), constant.Val(got), got.ExactString())
			}
		}
		want, got := fset.Position(before.Pos()), decodedPositions.Position(after.Pos())
		if want.Filename != got.Filename || want.Line != got.Line || want.Column != got.Column {
			t.Fatalf("%s moved from %s to %s", name, want, got)
		}
	}
}

func TestRestoredUntypedConstantPreservesMethodReferences(t *testing.T) {
	const consumer = `package consumer

import "example.test/exact/facade"

const Size = int((facade.Y/10*18 - 0.9) * 0x1p512)
type Interface interface { Touch([0]int) }
type Concrete struct{}
func (Concrete) Touch([Size]int) {}
func Use(i Interface, c Concrete) {
	i.Touch([0]int{})
	c.Touch([Size]int{})
}
`
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for path, source := range map[string]string{
		"go.mod":               "module example.test/exact\n\ngo 1.26.11\n",
		"base/base.go":         "package base\nconst X = 0.5\n",
		"facade/facade.go":     "package facade\nimport \"example.test/exact/base\"\nconst Y = base.X\n",
		"consumer/consumer.go": consumer,
	} {
		writeDeclarationFixture(t, root, path, source)
	}
	run := func(store *memoryStore) (Work, map[string]string, []Span) {
		t.Helper()
		p := NewPersister(store, 4)
		e := persistEngine(t, p)
		pub, err := e.Attach(t.Context(), "exact", root, nil)
		if err != nil {
			t.Fatal(err)
		}
		query := Query{Checkout: "exact", Generation: pub.Generation,
			File: "consumer/consumer.go", Offset: strings.Index(consumer, "i.Touch") + len("i."),
			IncludeDeclaration: true}
		result, err := e.Lookup(t.Context(), query, true)
		if err != nil {
			t.Fatal(err)
		}
		keys := make(map[string]string, len(e.base))
		for path, entry := range e.base {
			keys[path] = entry.artifact.key
		}
		closePersister(t, p)
		return pub.Work, keys, result.Locations
	}

	seed := newMemoryStore()
	_, keys, want := run(seed)
	if len(want) != 3 {
		t.Fatalf("fresh references: %+v", want)
	}
	partial := newMemoryStore()
	baseKey := keys["example.test/exact/base"]
	partial.payloads[baseKey] = seed.payloads[baseKey]
	work, restored, got := run(partial)
	if work.TypeChecks != 2 || work.StoreHits != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("partially restored references: checks=%d, hits=%d, got %+v, want %+v",
			work.TypeChecks, work.StoreHits, got, want)
	}
	restart := newMemoryStore()
	consumerKey := restored["example.test/exact/consumer"]
	restart.payloads[consumerKey] = partial.payloads[consumerKey]
	work, _, got = run(restart)
	if work.StoreHits != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("references after rebuilding dependencies: hits=%d, got %+v, want %+v",
			work.StoreHits, got, want)
	}
}

func TestRestoredUntypedDecimalPreservesNewImporter(t *testing.T) {
	const old = "package use\nimport \"example.test/exact/base\"\nconst N = base.X\n"
	const edited = "package use\nimport \"example.test/exact/base\"\nconst N = int(base.X*9 - 0.9 + base.RealPart)\n"
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "go.mod", "module example.test/exact\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, root, "base/base.go", "package base\nconst X = 0.1\nconst RealPart = real(1i)\n")
	writeDeclarationFixture(t, root, "use/use.go", old)
	store := newMemoryStore()
	seed := NewPersister(store, 4)
	live := persistEngine(t, nil)
	first, err := live.Attach(t.Context(), "exact", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := persistEngine(t, seed).Attach(t.Context(), "exact", root, nil); err != nil {
		t.Fatal(err)
	}
	closePersister(t, seed)
	writeDeclarationFixture(t, root, "use/use.go", edited)
	livePub, liveErr := live.Update(t.Context(), "exact", first.Generation, nil)

	p := NewPersister(store, 4)
	defer closePersister(t, p)
	restored := persistEngine(t, p)
	restoredPub, restoredErr := restored.Attach(t.Context(), "exact", root, nil)
	if liveErr != nil || restoredErr != nil {
		t.Fatalf("in-memory update: %v\nrestore after edit: %v", liveErr, restoredErr)
	}
	if restoredPub.Work.StoreHits != 1 || restoredPub.Work.TypeChecks != 1 {
		t.Fatalf("restore did not reuse the unchanged dependency: %+v", restoredPub.Work)
	}
	for _, subject := range []struct {
		index *Engine
		pub   Publication
	}{{live, livePub}, {restored, restoredPub}} {
		def, err := subject.index.Lookup(t.Context(), Query{Checkout: "exact", Generation: subject.pub.Generation,
			File: "use/use.go", Offset: strings.Index(edited, "base.X") + len("base.")}, false)
		if err != nil || len(def.Locations) != 1 || def.Locations[0].File != "base/base.go" {
			t.Fatalf("definition = %+v, %v", def, err)
		}
	}
}
