package semanticindex

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/types/objectpath"
)

func TestCompilerExportReaderExtractsPackageDefinition(t *testing.T) {
	payload := []byte("go object fixture\nbuild id fixture\n$$B\nuDATA\n$$\n")
	header := fmt.Sprintf("%-16s%-12d%-6d%-6d%-8o%-10d`\n", "__.PKGDEF", 0, 0, 0, 0, len(payload))
	archive := append([]byte("!<arch>\n"+header), payload...)
	reader, err := compilerExportReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	if err != nil || string(got) != "uDATA" {
		t.Fatalf("export = %q, %v", got, err)
	}
}

func TestCompleteImportedPackagePreservesIdentity(t *testing.T) {
	newBatch := func() *packageBatch {
		return &packageBatch{fset: token.NewFileSet(), packages: make(map[string]*types.Package),
			artifacts: make(map[string]*artifact), stats: &Work{StageNanos: make(map[string]int64)}}
	}
	cold := newBatch()
	build := func(name, text string) *artifact {
		t.Helper()
		a, err := cold.check(packageVersion{
			input:   packageInput{Name: name, ImportPath: name},
			sources: []source{{name: name + ".go", data: []byte(text)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	dependency := build("dependency", "package dependency; type T struct{}; const Other = 42")
	primary := build("primary", "package primary; import \"dependency\"; func First() dependency.T { return dependency.T{} }")

	warm := newBatch()
	warm.artifacts["dependency"] = dependency
	warm.artifacts["primary"] = primary
	pkg, err := warm.load("primary")
	if err != nil {
		t.Fatal(err)
	}
	partial := warm.packages["dependency"]
	if partial == nil || partial.Complete() {
		t.Fatal("loading the export did not create the expected incomplete dependency")
	}
	completed, err := warm.load("dependency")
	if err != nil {
		t.Fatal(err)
	}
	if completed != partial || !completed.Complete() || completed.Scope().Lookup("Other") == nil {
		t.Fatal("dependency was returned without completing the same package identity")
	}
	signature, ok := pkg.Scope().Lookup("First").Type().(*types.Signature)
	if !ok {
		t.Fatal("fixture declaration has no function signature")
	}
	result := signature.Results().At(0).Type()
	if !types.Identical(result, completed.Scope().Lookup("T").Type()) {
		t.Fatal("rehydration changed named type identity")
	}
}

func TestCompilerExportFailureFallsBackToObservedSource(t *testing.T) {
	export := filepath.Join(t.TempDir(), "invalid.a")
	if err := os.WriteFile(export, []byte("not compiler export data"), 0o600); err != nil {
		t.Fatal(err)
	}
	version := packageVersion{
		input:   packageInput{Name: "dependency", ImportPath: "dependency"},
		sources: []source{{name: "dependency.go", data: []byte("package dependency\nconst Value = 42\n")}},
	}
	batch := &packageBatch{
		fset: token.NewFileSet(), packages: make(map[string]*types.Package),
		artifacts:     map[string]*artifact{"dependency": {compilerExport: export}},
		sourceImports: map[string]packageVersion{"dependency": version},
		readSources:   func([]source) error { return nil },
		stats:         &Work{StageNanos: make(map[string]int64)},
	}
	pkg, err := batch.load("dependency")
	if err != nil {
		t.Fatal(err)
	}
	if !pkg.Complete() || pkg.Scope().Lookup("Value") == nil || batch.stats.TypeChecks != 1 {
		t.Fatalf("source fallback returned incomplete package: pkg=%v work=%+v", pkg, batch.stats)
	}
	if _, ok := batch.stats.StageNanos["compiler-export-fallback"]; !ok {
		t.Fatal("source fallback was not recorded")
	}
}

func TestObjectPathSymbolsStableAcrossTypeChecks(t *testing.T) {
	check := func(padFileSet bool) map[string]string {
		t.Helper()
		fset := token.NewFileSet()
		if padFileSet {
			if _, err := parser.ParseFile(fset, "padding.go", "package padding\nvar _ = 1\n", 0); err != nil {
				t.Fatal(err)
			}
		}
		batch := &packageBatch{fset: fset, packages: make(map[string]*types.Package),
			artifacts: make(map[string]*artifact), stats: &Work{StageNanos: make(map[string]int64)}}
		_, info, err := batch.checkTypes(packageVersion{
			input: packageInput{Name: "fixture", ImportPath: "example.test/fixture"},
			sources: []source{{name: "fixture.go", data: []byte(`package fixture
type T struct{ Field int }
func (T) Method() {}
`)}},
		}, &artifact{})
		if err != nil {
			t.Fatal(err)
		}
		got := make(map[string]string)
		var encoder objectpath.Encoder
		for identifier, object := range info.Defs {
			if identifier.Name == "Field" || identifier.Name == "Method" {
				got[identifier.Name] = symbol(fset, &encoder, object)
			}
		}
		return got
	}

	want := check(false)
	got := check(true)
	if len(want) != 2 || len(got) != 2 {
		t.Fatalf("symbols: want=%v got=%v", want, got)
	}
	for name, key := range want {
		if got[name] != key || !strings.Contains(key, "\x00object\x00") {
			t.Fatalf("%s key: want %q got %q", name, key, got[name])
		}
	}
}

func TestExportedMethodAndFieldKeysSurviveRehydration(t *testing.T) {
	const dependencySource = `package dependency

type Item struct {
	X, Y int
}

func (Item) Method() {}
`
	const consumerSource = `package consumer

import "example.test/dependency"

func Use(item dependency.Item) (int, int) {
	item.Method()
	return item.X, item.Y
}
`
	newBatch := func() *packageBatch {
		return &packageBatch{
			fset: token.NewFileSet(), packages: make(map[string]*types.Package),
			artifacts: make(map[string]*artifact), stats: &Work{StageNanos: make(map[string]int64)},
		}
	}
	dependency := packageVersion{
		input:   packageInput{Name: "dependency", ImportPath: "example.test/dependency"},
		sources: []source{{name: "dependency/dependency.go", data: []byte(dependencySource)}},
	}

	sourceBatch := newBatch()
	_, info, err := sourceBatch.checkTypes(dependency, &artifact{})
	if err != nil {
		t.Fatal(err)
	}
	definitions := make(map[string]string)
	var sourceEncoder objectpath.Encoder
	for identifier, object := range info.Defs {
		if identifier.Name == "X" || identifier.Name == "Y" || identifier.Name == "Method" {
			definitions[identifier.Name] = symbol(sourceBatch.fset, &sourceEncoder, object)
		}
	}

	producer := newBatch()
	payload, err := producer.check(dependency)
	if err != nil {
		t.Fatal(err)
	}
	if payload.sourceExports || len(payload.exports) == 0 {
		t.Fatal("dependency did not produce reusable export data")
	}
	compilerExport := filepath.Join(t.TempDir(), "dependency.export")
	if err := os.WriteFile(compilerExport, payload.exports, 0o600); err != nil {
		t.Fatal(err)
	}

	for name, imported := range map[string]*artifact{
		"deep-export":     payload,
		"compiler-export": {compilerExport: compilerExport},
	} {
		t.Run(name, func(t *testing.T) {
			consumer := newBatch()
			consumer.artifacts["example.test/dependency"] = imported
			_, info, err := consumer.checkTypes(packageVersion{
				input:   packageInput{Name: "consumer", ImportPath: "example.test/consumer"},
				sources: []source{{name: "consumer/consumer.go", data: []byte(consumerSource)}},
			}, &artifact{})
			if err != nil {
				t.Fatal(err)
			}
			uses := make(map[string]string)
			var consumerEncoder objectpath.Encoder
			for identifier, object := range info.Uses {
				if identifier.Name == "X" || identifier.Name == "Y" || identifier.Name == "Method" {
					uses[identifier.Name] = symbol(consumer.fset, &consumerEncoder, object)
				}
			}
			for _, field := range []string{"X", "Y", "Method"} {
				if uses[field] != definitions[field] {
					t.Errorf("%s key after import = %q, want declaration key %q", field, uses[field], definitions[field])
				}
			}
			if uses["X"] == uses["Y"] {
				t.Errorf("same-line fields X and Y share key %q", uses["X"])
			}
			wantCompilerLoads := 0
			if name == "compiler-export" {
				wantCompilerLoads = 1
			}
			if consumer.stats.CompilerExportLoads != wantCompilerLoads {
				t.Errorf("compiler export loads = %d, want %d", consumer.stats.CompilerExportLoads, wantCompilerLoads)
			}
		})
	}
}

func queryFixture(t *testing.T, layout, text string) *Engine {
	t.Helper()
	batch := &packageBatch{
		fset: token.NewFileSet(), packages: make(map[string]*types.Package),
		artifacts: make(map[string]*artifact), stats: &Work{StageNanos: make(map[string]int64)},
		layout: layout,
	}
	payload, err := batch.check(packageVersion{
		input:   packageInput{Name: "fixture", ImportPath: "fixture"},
		sources: []source{{name: "fixture.go", data: []byte(text)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := packageSet{"fixture": {artifact: payload, workspace: true}}
	current := &snapshot{packageSnapshot: packageSnapshot{base: base}, checkout: "fixture", number: 1}
	return &Engine{checkouts: map[string]*checkout{
		"fixture": {current: 1, versions: map[uint64]*snapshot{1: current}},
	}}
}

func TestReferencesWithoutExternalDefinition(t *testing.T) {
	const symbol = "example.test/dependency\x00object\x00Item.X"
	facts := &plainFacts{
		byFile: map[string][]occurrence{
			"consumer.go": {{symbol: symbol, start: 10, end: 11, supported: true}},
		},
		defs: make(map[string]Span),
		refs: map[string][]Span{symbol: {{File: "consumer.go", StartLine: 1, StartColumn: 1, EndLine: 1, EndColumn: 2}}},
	}
	current := &snapshot{packageSnapshot: packageSnapshot{base: packageSet{
		"consumer": {artifact: &artifact{facts: facts}, workspace: true},
	}}, checkout: "fixture", number: 1}
	index := &Engine{checkouts: map[string]*checkout{
		"fixture": {current: 1, versions: map[uint64]*snapshot{1: current}},
	}}
	query := Query{Checkout: "fixture", Generation: 1, File: "consumer.go", Offset: 10}
	result, err := index.Lookup(t.Context(), query, true)
	if err != nil || len(result.Locations) != 1 || result.Locations[0].File != "consumer.go" {
		t.Fatalf("external references = %+v, %v", result, err)
	}
	query.IncludeDeclaration = true
	if _, err := index.Lookup(t.Context(), query, true); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("external references with declaration returned %v, want unsupported", err)
	}
	if _, err := index.Lookup(t.Context(), query, false); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("external definition returned %v, want unsupported", err)
	}
}

func fixtureQuery(text, anchor string, shift int) Query {
	return Query{Checkout: "fixture", Generation: 1, File: "fixture.go",
		Offset: strings.Index(text, anchor) + shift, IncludeDeclaration: true}
}

func TestExactLexicalAndEmbeddedReferences(t *testing.T) {
	const text = `package fixture

type Embedded struct{}
type Holder struct{ Embedded }

func switchCase(input any) int {
	var _ int
	switch v := input.(type) {
	case int:
		return v
	case string:
		return len(v)
	}
	return 0
}
`
	for _, name := range []string{"plain", "dense", "postings"} {
		t.Run(name, func(t *testing.T) {
			index := queryFixture(t, name, text)
			for _, item := range []struct {
				anchor string
				shift  int
				count  int
			}{{"v :=", 0, 3}, {"return v", len("return "), 3}, {"struct{ Embedded", len("struct{ "), 1}} {
				request := fixtureQuery(text, item.anchor, item.shift)
				definition, err := index.Lookup(t.Context(), request, false)
				if err != nil {
					t.Fatal(err)
				}
				references, err := index.Lookup(t.Context(), request, true)
				if err != nil {
					t.Fatal(err)
				}
				if got := len(definition.Locations); got != 1 {
					t.Fatalf("%s has %d definitions", item.anchor, got)
				}
				if got := len(references.Locations); got != item.count {
					t.Fatalf("%s has %d references, want %d", item.anchor, got, item.count)
				}
			}
			if _, err := index.Lookup(t.Context(), fixtureQuery(text, "_ int", 0), false); err == nil {
				t.Fatal("blank identifier has no binding")
			}
		})
	}
}

func TestMethodAndFieldReferences(t *testing.T) {
	const text = `package fixture

type Reader interface {
	Read() int
}

type Item struct {
	Value int
}

func (item Item) Read() int { return item.Value }

type Other struct {
	Value int
}

func (other Other) Read() int { return other.Value }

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

func use(reader Reader, item Item, other Other, wrapper Wrapper, storage LoadStore, combined Combined) {
	_ = reader.Read()
	_ = item.Read()
	_ = other.Read()
	_ = wrapper.Read()
	_ = item.Value
	_ = wrapper.Value
	_ = wrapper.Item
	_ = Item{Value: 1}
	_ = storage.Load()
	_ = combined.Load()
	storage.Store(1)
	combined.Store(1)
}
`
	line := func(anchor string) int {
		at := strings.Index(text, anchor)
		if at < 0 {
			t.Fatalf("missing anchor %q", anchor)
		}
		return strings.Count(text[:at], "\n")
	}
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			index := queryFixture(t, layout, text)
			check := func(anchor, token string, definitionLine, references int) {
				t.Helper()
				query := fixtureQuery(text, anchor, strings.Index(anchor, token))
				gotDefinition, err := index.Lookup(t.Context(), query, false)
				if err != nil || len(gotDefinition.Locations) != 1 || gotDefinition.Locations[0].StartLine != definitionLine {
					t.Fatalf("%s definition = %+v, %v; want line %d", anchor, gotDefinition, err, definitionLine)
				}
				gotReferences, err := index.Lookup(t.Context(), query, true)
				if err != nil || len(gotReferences.Locations) != references {
					t.Fatalf("%s references = %+v, %v; want %d locations", anchor, gotReferences, err, references)
				}
				query.IncludeDeclaration = false
				withoutDeclaration, err := index.Lookup(t.Context(), query, true)
				if err != nil || len(withoutDeclaration.Locations) != references-1 {
					t.Fatalf("%s references without declaration = %+v, %v; want %d locations",
						anchor, withoutDeclaration, err, references-1)
				}
			}

			check("Read() int", "Read", line("Read() int"), 5)
			check("item.Read()", "Read", line("func (item Item) Read"), 4)
			check("other.Read()", "Read", line("func (other Other) Read"), 3)
			check("item.Value", "Value", line("type Item struct")+1, 5)
			check("other.Value", "Value", line("type Other struct")+1, 2)
			check("wrapper.Value", "Value", line("type Item struct")+1, 5)
			check("Item{Value", "Value", line("type Item struct")+1, 5)
			check("storage.Load()", "Load", line("Load() int"), 3)

			embedded := fixtureQuery(text, "struct{ Item }", len("struct{ "))
			definition, err := index.Lookup(t.Context(), embedded, false)
			if err != nil || len(definition.Locations) != 1 || definition.Locations[0].StartLine != line("type Item struct") {
				t.Fatalf("embedded field definition = %+v, %v", definition, err)
			}
			references, err := index.Lookup(t.Context(), embedded, true)
			if err != nil || len(references.Locations) != 2 {
				t.Fatalf("embedded field references = %+v, %v", references, err)
			}
			selector := fixtureQuery(text, "wrapper.Item", len("wrapper."))
			definition, err = index.Lookup(t.Context(), selector, false)
			if err != nil || len(definition.Locations) != 1 || definition.Locations[0].StartLine != line("type Wrapper struct") {
				t.Fatalf("embedded selector definition = %+v, %v", definition, err)
			}
		})
	}
}

func TestMethodSignatureCorrespondenceAndUncertainty(t *testing.T) {
	const text = `package fixture

type NamedMethods interface {
	Write(int)
	Transform(func(int) string)
}

type NamedItem struct{}

func (NamedItem) Write(value int) {}
func (NamedItem) Transform(callback func(input int) (output string)) {}

type PackageArg int
type Writer struct{}

func (Writer) Put(PackageArg) {}

type AliasPinger = interface { Ping() }
type Pinger struct{}

func (Pinger) Ping() {}

type FirstArg int
type SecondArg int
type Typed interface { Take(FirstArg) }
type OtherTyped struct{}

func (OtherTyped) Take(SecondArg) {}

type SliceSender interface { Send([]int) }
type VariadicSender struct{}

func (VariadicSender) Send(...int) {}

func use(named NamedMethods, item NamedItem, alias AliasPinger, pinger Pinger, writer Writer,
	typed Typed, other OtherTyped, slice SliceSender, variadic VariadicSender) {
	named.Write(1)
	item.Write(1)
	named.Transform(nil)
	item.Transform(nil)
	alias.Ping()
	pinger.Ping()
	typed.Take(0)
	other.Take(0)
	slice.Send(nil)
	variadic.Send(1)

	type PackageArg int
	type Local interface { Put(PackageArg) }
	var local Local
	local.Put(0)
	writer.Put(0)
}
`
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			index := queryFixture(t, layout, text)
			for _, anchor := range []string{"named.Write(1)", "item.Write(1)", "named.Transform(nil)", "item.Transform(nil)"} {
				query := fixtureQuery(text, anchor, strings.Index(anchor, ".")+1)
				result, err := index.Lookup(t.Context(), query, true)
				if err != nil || len(result.Locations) != 3 {
					t.Fatalf("%s references = %+v, %v; want declaration and both calls", anchor, result, err)
				}
			}
			alias := fixtureQuery(text, "alias.Ping()", len("alias."))
			aliasReferences, err := index.Lookup(t.Context(), alias, true)
			if err != nil || len(aliasReferences.Locations) != 3 {
				t.Fatalf("alias interface references = %+v, %v; want declaration and both calls", aliasReferences, err)
			}
			for _, anchor := range []string{"typed.Take(0)", "other.Take(0)", "slice.Send(nil)", "variadic.Send(1)"} {
				query := fixtureQuery(text, anchor, strings.Index(anchor, ".")+1)
				result, err := index.Lookup(t.Context(), query, true)
				if err != nil || len(result.Locations) != 2 {
					t.Fatalf("%s references = %+v, %v; want only its own declaration and call", anchor, result, err)
				}
			}

			// Native gopls also finds alias.Ping() from the concrete method in
			// its declaring package, which the index cannot.
			pinger := fixtureQuery(text, "pinger.Ping()", len("pinger."))
			pingerReferences, err := index.Lookup(t.Context(), pinger, true)
			if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), methodAnonymousInterfaceUse.String()) {
				t.Fatalf("concrete alias references = %+v, %v; want an anonymous interface refusal", pingerReferences, err)
			}
			for _, anchor := range []string{"local.Put(0)", "writer.Put(0)"} {
				query := fixtureQuery(text, anchor, strings.Index(anchor, ".")+1)
				if _, err := index.Lookup(t.Context(), query, true); !errors.Is(err, ErrUnsupported) {
					t.Fatalf("%s references returned %v, want unsupported", anchor, err)
				}
			}
		})
	}
}

func TestMethodSetDefiniteMismatchOverridesEarlierUncertainty(t *testing.T) {
	apply := &methodDescriptor{id: "Apply", refusal: methodLocalNamedType}
	read := &methodDescriptor{id: "Read", fingerprint: "func()"}
	stop := &methodDescriptor{id: "Stop", fingerprint: "func()"}
	concrete := &receiverMethodSet{methods: []*methodDescriptor{apply, read}}
	contract := &receiverMethodSet{isInterface: true, methods: []*methodDescriptor{apply, read, stop}}
	if match, refusal := methodSetImplements(concrete, contract); match || refusal != methodSupported {
		t.Fatalf("missing method after a tricky pair = (%v, %v), want definite mismatch", match, refusal)
	}
	contract.methods = contract.methods[:2]
	if match, refusal := methodSetImplements(concrete, contract); match || refusal != methodLocalNamedType {
		t.Fatalf("otherwise complete tricky method set = (%v, %v), want local-type refusal", match, refusal)
	}
}

func TestOrdinaryMethodReferencesWithAnUnrelatedConstraint(t *testing.T) {
	const text = `package fixture

type Status struct{}
type Reader interface{ Get(string) *Status }
type Item struct{}
func (*Item) Get(string) *Status { return nil }

type Unrelated[T ~int] interface { Get() T }

func use(item *Item, reader Reader) {
	item.Get("direct")
	reader.Get("interface")
}
`
	want := []Span{
		{File: "fixture.go", StartLine: 5, StartColumn: 13, EndLine: 5, EndColumn: 16},
		{File: "fixture.go", StartLine: 10, StartColumn: 6, EndLine: 10, EndColumn: 9},
		{File: "fixture.go", StartLine: 11, StartColumn: 8, EndLine: 11, EndColumn: 11},
	}
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			index := queryFixture(t, layout, text)
			query := fixtureQuery(text, "item.Get", len("item."))
			result, err := index.Lookup(t.Context(), query, true)
			if err != nil || !slices.Equal(result.Locations, want) {
				t.Fatalf("ordinary method references = %+v, %v; want %+v", result.Locations, err, want)
			}

			possible := strings.Replace(text, "Get() T", "Get(string) *Status", 1)
			index = queryFixture(t, layout, possible)
			query = fixtureQuery(possible, "item.Get", len("item."))
			if _, err := index.Lookup(t.Context(), query, true); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("potential correspondence with an unsupported receiver = %v; want unsupported", err)
			}
		})
	}
}

func TestOrdinaryMethodReferencesWithAnUnrelatedLocalSignature(t *testing.T) {
	const text = `package fixture

type Item struct{}
func (*Item) Get(string) {}

func use(item *Item) {
	type LocalArg struct{}
	type Local interface{ Get(LocalArg); Other() }
	var local Local
	local.Get(LocalArg{})
	item.Get("direct")
}
`
	want := []Span{
		{File: "fixture.go", StartLine: 3, StartColumn: 13, EndLine: 3, EndColumn: 16},
		{File: "fixture.go", StartLine: 10, StartColumn: 6, EndLine: 10, EndColumn: 9},
	}
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			index := queryFixture(t, layout, text)
			query := fixtureQuery(text, "item.Get", len("item."))
			result, err := index.Lookup(t.Context(), query, true)
			if err != nil || !slices.Equal(result.Locations, want) {
				t.Fatalf("references with an unrelated local signature = %+v, %v; want %+v", result.Locations, err, want)
			}

			possible := strings.Replace(text, "; Other()", "", 1)
			index = queryFixture(t, layout, possible)
			query = fixtureQuery(possible, "item.Get", len("item."))
			if _, err := index.Lookup(t.Context(), query, true); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("potential correspondence with a local signature = %v; want unsupported", err)
			}
		})
	}
}

func TestGenericAndStructuralMethodReferences(t *testing.T) {
	const text = `package fixture

type Box[T any] struct{ Value T }

func (box Box[T]) Get() T { return box.Value }

type IntegerReader interface {
	~int
	Read() int
}

type StructuralReader interface {
	Apply(interface{ Read() int })
}

type StructuralItem struct{}

func (StructuralItem) Apply(interface{ Read() int }) {}

type Mixed struct{}

func (Mixed) Simple() int { return 0 }
func (Mixed) Apply(interface{ Read() int }) {}

func use() {
	box := Box[int]{Value: 1}
	_ = box.Get()
	_ = box.Value
	item := StructuralItem{}
	item.Apply(nil)
	mixed := Mixed{}
	_ = mixed.Simple()
}
`
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			index := queryFixture(t, layout, text)
			method := fixtureQuery(text, "box.Get()", len("box."))
			definition, err := index.Lookup(t.Context(), method, false)
			if err != nil || len(definition.Locations) != 1 || definition.Locations[0].StartLine != 4 {
				t.Fatalf("generic method definition = %+v, %v", definition, err)
			}
			references, err := index.Lookup(t.Context(), method, true)
			if err != nil || len(references.Locations) != 2 {
				t.Fatalf("generic method references = %+v, %v", references, err)
			}
			constraint := fixtureQuery(text, "Read() int", 0)
			if _, err := index.Lookup(t.Context(), constraint, true); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("constraint method references returned %v", err)
			}
			structural := fixtureQuery(text, "item.Apply(nil)", len("item."))
			definition, err = index.Lookup(t.Context(), structural, false)
			if err != nil || len(definition.Locations) != 1 {
				t.Fatalf("structural method definition = %+v, %v", definition, err)
			}
			references, err = index.Lookup(t.Context(), structural, true)
			if err != nil || len(references.Locations) != 2 {
				t.Fatalf("structural method references = %+v, %v", references, err)
			}
			simple := fixtureQuery(text, "mixed.Simple()", len("mixed."))
			references, err = index.Lookup(t.Context(), simple, true)
			if err != nil || len(references.Locations) != 2 {
				t.Fatalf("simple method on mixed receiver = %+v, %v", references, err)
			}
			field := fixtureQuery(text, "box.Value", len("box."))
			references, err = index.Lookup(t.Context(), field, true)
			if err != nil || len(references.Locations) != 4 {
				t.Fatalf("generic field references = %+v, %v", references, err)
			}
		})
	}
}

func TestMethodFingerprintCoverage(t *testing.T) {
	const text = `package fixture

type Box[T any] struct{}
func (Box[T]) Get() T { var zero T; return zero }
type IntGetter interface{ Get() int }
type StringGetter interface{ Get() string }

type ApplyReader interface{ Apply(interface{ Read() int }) }
type ApplyWriter interface{ Apply(interface{ Write() int }) }
type ReaderItem struct{}
type WriterItem struct{}
func (ReaderItem) Apply(interface{ Read() int }) {}
func (WriterItem) Apply(interface{ Write() int }) {}

type AliasPinger = interface{ Ping() }
type Pinger struct{}
func (Pinger) Ping() {}

func use(box Box[int], strings Box[string], ints IntGetter, texts StringGetter,
	read ApplyReader, write ApplyWriter, reader ReaderItem, writer WriterItem,
	alias AliasPinger, pinger Pinger) {
	_ = box.Get()
	_ = strings.Get()
	_ = ints.Get()
	_ = texts.Get()
	read.Apply(nil)
	write.Apply(nil)
	reader.Apply(nil)
	writer.Apply(nil)
	alias.Ping()
	pinger.Ping()
}

`
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			index := queryFixture(t, layout, text)
			check := func(anchor string, want int) {
				t.Helper()
				query := fixtureQuery(text, anchor, strings.Index(anchor, ".")+1)
				result, err := index.Lookup(t.Context(), query, true)
				if err != nil || len(result.Locations) != want {
					t.Fatalf("%s references = %+v, %v; want %d locations", anchor, result, err, want)
				}
			}
			check("box.Get()", 5)
			check("strings.Get()", 5)
			check("ints.Get()", 4)
			check("texts.Get()", 4)
			check("read.Apply(nil)", 3)
			check("write.Apply(nil)", 3)
			check("reader.Apply(nil)", 3)
			check("writer.Apply(nil)", 3)
			check("alias.Ping()", 3)
			// Native gopls also finds alias.Ping() from the concrete method
			// in this package; see the anonymous interface test below.
			query := fixtureQuery(text, "pinger.Ping()", len("pinger."))
			if _, err := index.Lookup(t.Context(), query, true); !errors.Is(err, ErrUnsupported) ||
				!strings.Contains(err.Error(), methodAnonymousInterfaceUse.String()) {
				t.Fatalf("pinger.Ping() references returned %v, want an anonymous interface refusal", err)
			}
		})
	}
}

// Native gopls searches the declaring package of a queried method for uses of
// every method whose receiver implements, or is implemented by, the queried
// receiver. A method of an anonymous interface is such a use, but no package
// offers that interface as a candidate. A query is refused when such a use
// corresponds and no candidate already made its method a target; otherwise it
// stays complete. The expected counts are those of the pinned gopls.
func TestMethodReferencesRefuseCorrespondingAnonymousInterfaceUses(t *testing.T) {
	refused := []struct{ name, text, anchor string }{
		{"alias", `package fixture

type AliasPinger = interface{ Ping() }
type Pinger struct{}
func (Pinger) Ping() {}

func use(alias AliasPinger, pinger Pinger) {
	alias.Ping()
	pinger.Ping()
}
`, "pinger.Ping()"},
		{"literal", `package fixture

type Pinger struct{}
func (Pinger) Ping() {}

func use(direct interface{ Ping() }, pinger Pinger) {
	direct.Ping()
	pinger.Ping()
}
`, "pinger.Ping()"},
		{"named interface", `package fixture

type Named interface{ Ping() }

func use(named Named, wider interface{ Ping(); Stop() }) {
	named.Ping()
	wider.Ping()
}
`, "named.Ping()"},
	}
	complete := []struct {
		name, text, anchor string
		want               int
	}{
		{"anonymous interface query", `package fixture

type AliasPinger = interface{ Ping() }
type Pinger struct{}
func (Pinger) Ping() {}

func use(alias AliasPinger, pinger Pinger) {
	alias.Ping()
	pinger.Ping()
}
`, "alias.Ping()", 3},
		{"no correspondence", `package fixture

type Pinger struct{}
func (Pinger) Ping() {}

func use(wider interface{ Ping(); Stop() }, other interface{ Ping(int) }, pinger Pinger) {
	wider.Ping()
	other.Ping(0)
	pinger.Ping()
}
`, "pinger.Ping()", 2},
		// The type parameter declared here is a candidate of its own.
		{"type parameter constraint", `package fixture

type Pinger struct{}
func (Pinger) Ping() {}

func call[T interface{ Ping() }](value T) { value.Ping() }

func use(pinger Pinger) { pinger.Ping() }
`, "pinger.Ping()", 3},
		{"embedded in a named interface", `package fixture

type Wrapped interface{ interface{ Ping() } }
type Pinger struct{}
func (Pinger) Ping() {}

func use(wrapped Wrapped, pinger Pinger) {
	wrapped.Ping()
	pinger.Ping()
}
`, "pinger.Ping()", 3},
	}
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			for _, item := range refused {
				index := queryFixture(t, layout, item.text)
				query := fixtureQuery(item.text, item.anchor, strings.Index(item.anchor, ".")+1)
				result, err := index.Lookup(t.Context(), query, true)
				if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), methodAnonymousInterfaceUse.String()) {
					t.Fatalf("%s: references = %+v, %v; want an anonymous interface refusal", item.name, result, err)
				}
			}
			for _, item := range complete {
				index := queryFixture(t, layout, item.text)
				query := fixtureQuery(item.text, item.anchor, strings.Index(item.anchor, ".")+1)
				result, err := index.Lookup(t.Context(), query, true)
				if err != nil || len(result.Locations) != item.want {
					t.Fatalf("%s: references = %+v, %v; want %d locations", item.name, result, err, item.want)
				}
			}
		})
	}
}

// fixturePackage is a package of queryPackagesFixture. A test variant is
// named "path [path.test]" and holds all the files of its package.
type fixturePackage struct {
	name      string
	files     map[string]string
	workspace bool
}

// queryPackagesFixture checks the packages in order, each importing only
// packages before it, and indexes them in one snapshot. The engine searches
// only workspace packages for candidates and references.
func queryPackagesFixture(t *testing.T, layout string, packages ...fixturePackage) *Engine {
	t.Helper()
	imports := make(map[string]*artifact)
	base := make(packageSet, len(packages))
	var order []packageInput
	for _, pkg := range packages {
		path := binding{}.canonicalPath(pkg.name)
		batch := &packageBatch{
			fset: token.NewFileSet(), packages: make(map[string]*types.Package),
			artifacts: maps.Clone(imports), stats: &Work{StageNanos: make(map[string]int64)},
			layout: layout,
		}
		var sources []source
		for _, name := range slices.Sorted(maps.Keys(pkg.files)) {
			sources = append(sources, source{name: name, data: []byte(pkg.files[name])})
		}
		payload, err := batch.check(packageVersion{
			input: packageInput{Name: filepath.Base(path), ImportPath: path}, sources: sources,
		})
		if err != nil {
			t.Fatalf("%s: %v", pkg.name, err)
		}
		if path == pkg.name {
			imports[path] = payload
		}
		base[pkg.name] = binding{artifact: payload, workspace: pkg.workspace}
		order = append(order, packageInput{ImportPath: pkg.name, DepOnly: !pkg.workspace, Imports: fixtureImports(t, sources)})
	}
	current := &snapshot{packageSnapshot: packageSnapshot{base: base}, checkout: "fixture", number: 1, imports: newImportGraph(order)}
	return &Engine{checkouts: map[string]*checkout{
		"fixture": {current: 1, versions: map[uint64]*snapshot{1: current}},
	}}
}

func fixtureImports(t *testing.T, sources []source) []string {
	t.Helper()
	var imports []string
	for _, src := range sources {
		file, err := parser.ParseFile(token.NewFileSet(), src.name, src.data, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			imports = append(imports, path)
		}
	}
	slices.Sort(imports)
	return slices.Compact(imports)
}

// Native gopls searches the declaring package of a queried method, and its
// test variant, for uses of every method whose receiver implements, or is
// implemented by, the queried receiver. A named interface that only another
// package offers is such a receiver: error, or one declared outside the
// indexed workspace packages. A query is refused when such a use corresponds
// and no candidate already made its method a target; otherwise it stays
// complete. Native gopls does not find these uses in other packages, and
// neither does the index. The expected counts are those of the pinned gopls.
func TestMethodReferencesRefuseCorrespondingExternalInterfaceUses(t *testing.T) {
	const dependency = `package dep

type Stringer interface{ String() string }
`
	// name declares the queried method and calls it.
	const name = `package fixture

type Name struct{}

func (Name) String() string { return "" }

func use(name Name) string { return name.String() }
`
	external := fixturePackage{name: "example.test/dep", files: map[string]string{"dep/dep.go": dependency}}
	workspaceDependency := external
	workspaceDependency.workspace = true
	fixture := func(text string) fixturePackage {
		return fixturePackage{name: "fixture", files: map[string]string{"fixture.go": text}, workspace: true}
	}
	const importsName = `package fixture

import "example.test/dep"

type Name struct{}

func (Name) String() string { return "" }

func use(stringer dep.Stringer, name Name) {
	_ = stringer.String()
	_ = name.String()
}
`
	type fixtureCase struct {
		name         string
		packages     []fixturePackage
		file, anchor string
		// want is the number of locations; 0 expects a refusal.
		want int
	}
	cases := []fixtureCase{
		{"predeclared interface", []fixturePackage{fixture(`package fixture

type MyErr struct{}

func (MyErr) Error() string { return "" }

func use(err error, mine MyErr) {
	_ = err.Error()
	_ = mine.Error()
}
`)}, "fixture.go", "mine.Error()", 0},
		{"interface query", []fixturePackage{fixture(`package fixture

type Messenger interface{ Error() string }

func use(err error, messenger Messenger) {
	_ = err.Error()
	_ = messenger.Error()
}
`)}, "fixture.go", "messenger.Error()", 0},
		// The type parameter offers error.Error, which the index cannot name.
		{"predeclared type parameter constraint", []fixturePackage{fixture(`package fixture

type MyErr struct{}

func (MyErr) Error() string { return "" }

func call[T error](value T) string { return value.Error() }

func use(mine MyErr) string { return mine.Error() }
`)}, "fixture.go", "mine.Error()", 0},
		{"imported interface", []fixturePackage{external, fixture(importsName)}, "fixture.go", "name.String()", 0},
		{"embedded in a struct", []fixturePackage{external, fixture(`package fixture

import "example.test/dep"

type Holder struct{ dep.Stringer }

type Name struct{}

func (Name) String() string { return "" }

func use(holder Holder, name Name) {
	_ = holder.String()
	_ = name.String()
}
`)}, "fixture.go", "name.String()", 0},
		{"test variant", []fixturePackage{external, fixture(name), {
			name: "fixture [fixture.test]", workspace: true, files: map[string]string{
				"fixture.go": name,
				"fixture_test.go": `package fixture

import "example.test/dep"

func useInTest(stringer dep.Stringer) string { return stringer.String() }
`,
			},
		}}, "fixture.go", "name.String()", 0},
		{"query in another package", []fixturePackage{external, fixture(importsName), {
			name: "other", workspace: true, files: map[string]string{"other/other.go": `package other

import "fixture"

func call(name fixture.Name) string { return name.String() }
`},
		}}, "other/other.go", "name.String()", 0},
		{"no correspondence", []fixturePackage{fixture(`package fixture

type Code struct{}

func (Code) Error() int { return 0 }

func use(err error, code Code) {
	_ = err.Error()
	_ = code.Error()
}
`)}, "fixture.go", "code.Error()", 2},
		// Uses in another package or in the external test package are
		// found only through the concrete type.
		{"other packages", []fixturePackage{external, fixture(name), {
			name: "other", workspace: true, files: map[string]string{"other/other.go": `package other

import (
	"example.test/dep"
	"fixture"
)

func call(stringer dep.Stringer, name fixture.Name) {
	_ = stringer.String()
	_ = name.String()
}
`},
		}, {
			name: "fixture_test [fixture.test]", workspace: true, files: map[string]string{"fixture_external_test.go": `package fixture_test

import (
	"example.test/dep"
	"fixture"
)

func call(stringer dep.Stringer, name fixture.Name) {
	_ = stringer.String()
	_ = name.String()
}
`},
		}}, "fixture.go", "name.String()", 4},
		// A workspace package offers its interface as a candidate.
		{"workspace interface", []fixturePackage{workspaceDependency, fixture(importsName)}, "fixture.go", "name.String()", 3},
		// The declared interface and the type parameter offer the method of
		// the interface they embed or are constrained by.
		{"embedded in a declared interface", []fixturePackage{external, fixture(`package fixture

import "example.test/dep"

type Wide interface{ dep.Stringer }

type Name struct{}

func (Name) String() string { return "" }

func use(wide Wide, name Name) {
	_ = wide.String()
	_ = name.String()
}
`)}, "fixture.go", "name.String()", 3},
		{"imported type parameter constraint", []fixturePackage{external, fixture(`package fixture

import "example.test/dep"

type Name struct{}

func (Name) String() string { return "" }

func call[T dep.Stringer](value T) string { return value.String() }

func use(name Name) string { return name.String() }
`)}, "fixture.go", "name.String()", 3},
	}
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			for _, item := range cases {
				index := queryPackagesFixture(t, layout, item.packages...)
				var text string
				for _, pkg := range item.packages {
					text = cmp.Or(text, pkg.files[item.file])
				}
				query := Query{Checkout: "fixture", Generation: 1, File: item.file,
					Offset: strings.Index(text, item.anchor) + strings.Index(item.anchor, ".") + 1, IncludeDeclaration: true}
				result, err := index.Lookup(t.Context(), query, true)
				if item.want == 0 {
					if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), methodExternalInterfaceUse.String()) {
						t.Fatalf("%s: references = %+v, %v; want an external interface refusal", item.name, result, err)
					}
					continue
				}
				if err != nil || len(result.Locations) != item.want {
					t.Fatalf("%s: references = %+v, %v; want %d locations", item.name, result, err, item.want)
				}
			}
		})
	}
}

func TestMethodCorrespondenceUsesOneGenericInstantiation(t *testing.T) {
	const text = `package fixture

type Container[T any] struct{}
func (Container[T]) A(T) {}
func (Container[T]) B(T) {}

type Mixed interface { A(int); B(string) }
type Consistent interface { A(int); B(int) }

func use(container Container[int], mixed Mixed, consistent Consistent) {
	container.A(0)
	mixed.A(0)
	consistent.A(0)
}
`
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			index := queryFixture(t, layout, text)
			for _, anchor := range []string{"container.A(0)", "consistent.A(0)"} {
				query := fixtureQuery(text, anchor, strings.Index(anchor, ".")+1)
				result, err := index.Lookup(t.Context(), query, true)
				if err != nil || len(result.Locations) != 3 {
					t.Fatalf("%s references = %+v, %v; want matching concrete and consistent interface", anchor, result, err)
				}
			}
			query := fixtureQuery(text, "mixed.A(0)", len("mixed."))
			result, err := index.Lookup(t.Context(), query, true)
			if err != nil || len(result.Locations) != 2 {
				t.Fatalf("mixed interface references = %+v, %v; want only its declaration and call", result, err)
			}
		})
	}
}

func TestMethodCorrespondenceRefusesUnsupportedNestedIdentities(t *testing.T) {
	const text = `package fixture

type Closer interface { Close() error }
type File struct{}
func (File) Close() error { return nil }

type Constrained[T ~string] struct{}
func (Constrained[T]) Get() T { var zero T; return zero }
type IntGetter interface { Get() int }

func use(closer Closer, file File, constrained Constrained[string], getter IntGetter) {
	_ = closer.Close()
	_ = file.Close()
	_ = constrained.Get()
	_ = getter.Get()
	type Local int
	type LocalApplier interface { Apply(interface{ Use(Local) }) }
	var local LocalApplier
	local.Apply(nil)
}
`
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			index := queryFixture(t, layout, text)
			closer := fixtureQuery(text, "closer.Close()", len("closer."))
			result, err := index.Lookup(t.Context(), closer, true)
			if err != nil || len(result.Locations) != 3 {
				t.Fatalf("predeclared error method references = %+v, %v", result, err)
			}
			for _, anchor := range []string{"constrained.Get()", "getter.Get()", "local.Apply(nil)"} {
				query := fixtureQuery(text, anchor, strings.Index(anchor, ".")+1)
				if _, err := index.Lookup(t.Context(), query, true); !errors.Is(err, ErrUnsupported) {
					t.Fatalf("%s references returned %v, want unsupported", anchor, err)
				}
			}
		})
	}
}

// A malformed directive is a syntax error. The package is refused instead of
// being indexed with guessed positions.
func TestMalformedLineDirectiveRefusesPackage(t *testing.T) {
	for _, directive := range []string{"//line broken.go:0", "//line broken.go:x"} {
		batch := &packageBatch{
			fset: token.NewFileSet(), packages: make(map[string]*types.Package),
			artifacts: make(map[string]*artifact), stats: &Work{StageNanos: make(map[string]int64)}, layout: "plain",
		}
		_, err := batch.check(packageVersion{
			input:   packageInput{Name: "fixture", ImportPath: "fixture"},
			sources: []source{{name: "fixture.go", data: []byte("package fixture\n" + directive + "\nfunc F() {}\n")}},
		})
		if err == nil || !strings.Contains(err.Error(), "invalid line number") {
			t.Fatalf("%s: check error = %v, want invalid line number", directive, err)
		}
	}
}

// Native gopls ignores //line directives and reports the physical file and its
// UTF-16 columns. The index must give the same spans, so a directive can neither
// move a result nor name another file.
func TestLineDirectivesKeepPhysicalLocations(t *testing.T) {
	const text = `package fixture
func Plain() {}
func Before() { Plain() }
//line original.go:40:1
func Mapped() { Plain() }
/*line other.go:7:9*/func Inline() { Mapped() }
//line /absolute/missing.go:100
var Wide = "😀é"; var Target = Wide + Wide
//line is not a directive without a line number
func Invalid() { Inline() }
`
	// The fixture is meaningful only if the directives move adjusted positions.
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", text, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	for identifier, want := range map[string]string{"Mapped": "original.go:40:6", "Inline": "other.go:7:14", "Wide": "missing.go:100"} {
		// A directive without a column leaves adjusted columns unknown.
		offset := strings.Index(text, " "+identifier) + 1
		adjusted := fset.PositionFor(file.FileStart+token.Pos(offset), true)
		if !strings.HasSuffix(filepath.ToSlash(adjusted.String()), want) {
			t.Fatalf("%s adjusted position = %s, want suffix %s", identifier, adjusted, want)
		}
	}
	span := func(line, start, end int) Span {
		return Span{File: "fixture.go", StartLine: line, StartColumn: start, EndLine: line, EndColumn: end}
	}
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			index := queryFixture(t, layout, text)
			for _, test := range []struct {
				anchor     string
				shift      int
				references bool
				want       []Span
			}{
				{"Plain()", 0, true, []Span{span(1, 5, 10), span(2, 16, 21), span(4, 16, 21)}},
				{"Mapped()", 0, false, []Span{span(4, 5, 11)}},
				{"Mapped()", 0, true, []Span{span(4, 5, 11), span(5, 37, 43)}},
				{"Inline()", 0, false, []Span{span(5, 26, 32)}},
				{"Inline()", 0, true, []Span{span(5, 26, 32), span(9, 17, 23)}},
				// A surrogate pair and a two-byte rune precede the uses of Wide.
				{"Wide + Wide", 0, true, []Span{span(7, 4, 8), span(7, 31, 35), span(7, 38, 42)}},
				{"Target", 0, false, []Span{span(7, 22, 28)}},
				{"Invalid()", 0, false, []Span{span(9, 5, 12)}},
			} {
				result, err := index.Lookup(t.Context(), fixtureQuery(text, test.anchor, test.shift), test.references)
				if err != nil {
					t.Fatalf("%s references=%t: %v", test.anchor, test.references, err)
				}
				if !slices.Equal(result.Locations, test.want) {
					t.Fatalf("%s references=%t = %+v, want %+v", test.anchor, test.references, result.Locations, test.want)
				}
			}
		})
	}
}
