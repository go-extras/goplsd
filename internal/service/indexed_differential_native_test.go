package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testmodule"
	"github.com/go-extras/goplsd/internal/watch"
)

const differentialDependency = `package dependency

import "example.test/differential/foreign"

const ExportedConst = 7
var ExportedVar = 8

type Item struct {
	X, Y int
}

func ExportedFunc() int { return ExportedConst }
func (item Item) Method() int { return item.X + ExportedVar }

func DependencyLabel() int {
DependencyLoop:
	for {
		break DependencyLoop
	}
	return 0
}

type Box[T any] struct{ Value T }
func (box Box[T]) Get() T { return box.Value }
func UseGeneric() int { return Box[int]{Value: 1}.Get() }

type IntGetter interface{ Get() int }
type StringGetter interface{ Get() string }

func LocalGetterCalls(integer IntGetter, text StringGetter, imported foreign.Getter) {
	_ = integer.Get()
	_ = text.Get()
	_ = imported.Get()
}

var _ IntGetter = Box[int]{}
var _ StringGetter = Box[string]{}

type ApplyReader interface{ Apply(interface{ Read() int }) }
type ReaderApplier struct{}

func (ReaderApplier) Apply(interface{ Read() int }) {}

type AliasPinger = interface{ Ping() }
type Pinger struct{}

func (Pinger) Ping() {}

type Embedded struct{ Item }

type Toucher interface{ Touch() }
type PointerItem struct{}

func (*PointerItem) Touch() {}

type privateContract interface{ seal() }
type privateItem struct{}

func (privateItem) seal() {}

func UsePrivate(contract privateContract, item privateItem) {
	contract.seal()
	item.seal()
}
`

const differentialApplication = `package application

import "example.test/differential/dependency"

func WorktreeValue() int { return 1 }

func Use() int {
	item := dependency.Item{X: dependency.ExportedConst, Y: dependency.ExportedVar}
	value := dependency.ExportedFunc() + WorktreeValue()
	value += item.Method()
ApplicationLoop:
	for value < 10 {
		value++
		if value == 9 {
			break ApplicationLoop
		}
	}
	return value + item.X + item.Y
}

func MethodCoverage(box dependency.Box[int], text dependency.Box[string],
	ints dependency.IntGetter, strings dependency.StringGetter,
	read dependency.ApplyReader, reader dependency.ReaderApplier,
	alias dependency.AliasPinger, pinger dependency.Pinger,
	embedded dependency.Embedded, pointer *dependency.PointerItem, toucher dependency.Toucher) {
	_ = box.Get()
	_ = text.Get()
	_ = ints.Get()
	_ = strings.Get()
	read.Apply(nil)
	reader.Apply(nil)
	alias.Ping()
	pinger.Ping()
	_ = embedded.Method()
	pointer.Touch()
	toucher.Touch()
}
`

const differentialForeign = `package foreign

type Getter interface{ Get() int }

type contract interface{ seal() }
type item struct{}

func (item) seal() {}

func Use(contract contract, item item) {
	contract.seal()
	item.seal()
}
`

type differentialProbe struct {
	name, file, anchor, identifier string
}

var differentialProbes = []differentialProbe{
	{name: "function", file: "application/application.go", anchor: "dependency.ExportedFunc()", identifier: "ExportedFunc"},
	{name: "variable", file: "application/application.go", anchor: "dependency.ExportedVar", identifier: "ExportedVar"},
	{name: "constant", file: "application/application.go", anchor: "dependency.ExportedConst", identifier: "ExportedConst"},
	{name: "type", file: "application/application.go", anchor: "dependency.Item{", identifier: "Item"},
	{name: "label", file: "application/application.go", anchor: "break ApplicationLoop", identifier: "ApplicationLoop"},
	{name: "dependency label", file: "dependency/dependency.go", anchor: "break DependencyLoop", identifier: "DependencyLoop"},
	{name: "field", file: "application/application.go", anchor: "item.X + item.Y", identifier: "X"},
	{name: "same-line field", file: "application/application.go", anchor: "item.X + item.Y", identifier: "Y"},
	{name: "method", file: "application/application.go", anchor: "item.Method()", identifier: "Method"},
	{name: "generic method", file: "application/application.go", anchor: "box.Get()", identifier: "Get"},
	{name: "generic interface method", file: "application/application.go", anchor: "ints.Get()", identifier: "Get"},
	{name: "structural interface method", file: "application/application.go", anchor: "read.Apply(nil)", identifier: "Apply"},
	{name: "structural concrete method", file: "application/application.go", anchor: "reader.Apply(nil)", identifier: "Apply"},
	{name: "alias interface method", file: "application/application.go", anchor: "alias.Ping()", identifier: "Ping"},
	{name: "alias concrete method", file: "application/application.go", anchor: "pinger.Ping()", identifier: "Ping"},
	{name: "promoted method", file: "application/application.go", anchor: "embedded.Method()", identifier: "Method"},
	{name: "pointer receiver method", file: "application/application.go", anchor: "pointer.Touch()", identifier: "Touch"},
	{name: "pointer interface method", file: "application/application.go", anchor: "toucher.Touch()", identifier: "Touch"},
	{name: "private dependency method", file: "dependency/dependency.go", anchor: "contract.seal()", identifier: "seal"},
	{name: "private foreign method", file: "foreign/foreign.go", anchor: "contract.seal()", identifier: "seal"},
	{name: "worktree function", file: "application/application.go", anchor: "WorktreeValue()\n", identifier: "WorktreeValue"},
}

// TestIndexedMCPDifferentialEdits is a native correctness gate. It compares
// the saved-file index with the pinned gopls over the production LSP path,
// including incremental reuse and two linked worktrees with the same module.
var differentialProfiles = map[string]project.Profile{
	"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"},
}

func differentialLimits() manager.Options {
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour
	limits.RequestTimeout = time.Minute
	limits.InitializationTimeout = time.Minute
	return limits
}

func TestIndexedMCPDifferentialEdits(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, differentialLimits(), editorFixtureSetup{profiles: differentialProfiles})
	child := prepareDifferentialFixture(t, ctx, f)
	mainIndex, closeMain := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
	defer closeMain()
	childIndex, closeChild := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: child, Indexed: true})
	defer closeChild()
	checkDifferentialInitial(t, ctx, f, mainIndex, childIndex, child)
	checkDifferentialEdits(t, ctx, f, mainIndex, childIndex, child)
}

// Artifacts restored after a restart must match gopls as freshly checked
// ones do, before and after edits in either package.
func TestIndexedMCPDifferentialEditsAfterStoreRestore(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	dirs := newEditorFixtureDirs(t)
	store := artifactStoreDir(t)
	// lifetime starts one daemon over the shared directories and store. Its
	// stop function closes the service before the store, as Run does.
	lifetime := func(restart bool) (*editorFixture, func()) {
		t.Helper()
		persister, closeStore := openTestPersister(t, ctx, store)
		f := newEditorFixtureWith(t, ctx, differentialLimits(), editorFixtureSetup{
			profiles: differentialProfiles, persister: persister, dirs: dirs, restart: restart,
		})
		return f, func() {
			f.close(t)
			c.Check(closeStore(), qt.IsNil)
		}
	}

	first, stopFirst := lifetime(false)
	child := prepareDifferentialFixture(t, ctx, first)
	mainIndex, closeMain := selectedNativeClient(t, ctx, first.runtimeDir, bridge.Selection{Root: first.root, Indexed: true})
	childIndex, closeChild := selectedNativeClient(t, ctx, first.runtimeDir, bridge.Selection{Root: child, Indexed: true})
	checkDifferentialInitial(t, ctx, first, mainIndex, childIndex, child)
	checked := first.s.index.status()
	c.Assert(checked.TypeChecks > 0 && checked.StoreHits == 0, qt.IsTrue, qt.Commentf("%+v", checked))
	closeChild()
	closeMain()
	stopFirst()

	second, stopSecond := lifetime(true)
	defer stopSecond()
	mainIndex, closeMain = selectedNativeClient(t, ctx, second.runtimeDir, bridge.Selection{Root: second.root, Indexed: true})
	defer closeMain()
	childIndex, closeChild = selectedNativeClient(t, ctx, second.runtimeDir, bridge.Selection{Root: child, Indexed: true})
	defer closeChild()
	checkDifferentialInitial(t, ctx, second, mainIndex, childIndex, child)
	restored := second.s.index.status()
	c.Assert(restored.TypeChecks, qt.Equals, 0, qt.Commentf("%+v", restored))
	c.Assert(restored.StoreHits > 0 && restored.StoreErrors == 0, qt.IsTrue, qt.Commentf("%+v", restored))
	checkDifferentialEdits(t, ctx, second, mainIndex, childIndex, child)
}

// typeParameterPinger declares a concrete method and calls it directly and
// through a type parameter of its own package.
const typeParameterPinger = `package pinger

type Pinger struct{}

func (Pinger) Ping() {}

func CallLocal[T interface{ Ping() }](value T) { value.Ping() }

func Use() { Pinger{}.Ping() }
`

// typeParameterCaller calls the same method through a type parameter, through
// a function-local interface, and directly.
const typeParameterCaller = `package caller

import "example.test/typeparameter/pinger"

func Call[T interface{ Ping() }](value T) { value.Ping() }

func Local(concrete pinger.Pinger) {
	type Local interface{ Ping() }
	var local Local = concrete
	local.Ping()
}

func Use() {
	Call(pinger.Pinger{})
	pinger.Pinger{}.Ping()
}
`

// Native gopls matches a call through a type parameter or a function-local
// interface only in the declaring package of the queried method. Its
// cross-package search uses an index of package-level types, so the calls in
// Call and Local are not references to Pinger.Ping, while the call in
// CallLocal is. A query on a constraint method searches other packages for
// the concrete method, and a query on the function-local method searches only
// its own package. The index must return the same locations.
func TestIndexedMCPDifferentialTypeParameterAcrossPackages(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, differentialLimits(), editorFixtureSetup{profiles: differentialProfiles})
	for _, name := range []string{"api.go", "external.go"} {
		c.Assert(os.Remove(filepath.Join(f.root, name)), qt.IsNil)
	}
	c.Assert(os.WriteFile(filepath.Join(f.root, "go.mod"), []byte("module example.test/typeparameter\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	sources := map[string]string{"pinger/pinger.go": typeParameterPinger, "caller/caller.go": typeParameterCaller}
	for name, source := range sources {
		path := filepath.Join(f.root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(source), 0o600), qt.IsNil)
	}
	indexed, closeIndexed := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
	defer closeIndexed()

	concrete := differentialProbe{name: "concrete method", file: "pinger/pinger.go", anchor: "{}.Ping()", identifier: "Ping"}
	results := compareIndexedWithNative(t, ctx, f, indexed, f.root, []differentialProbe{
		concrete,
		{name: "constraint method", file: "caller/caller.go", anchor: "{ value.Ping() }", identifier: "Ping"},
		{name: "function-local interface method", file: "caller/caller.go", anchor: "local.Ping()", identifier: "Ping"},
	})
	c.Assert(results["constraint method"][1], qt.HasLen, 5)
	c.Assert(results["function-local interface method"][1], qt.HasLen, 4)

	// The concrete method has its declaration, the call through CallLocal,
	// and the two direct calls, but no call in Call or Local.
	var expected []indexLocation
	for _, use := range []struct{ file, anchor string }{
		{"pinger/pinger.go", "func (Pinger) Ping()"},
		{"pinger/pinger.go", "{ value.Ping() }"},
		{"pinger/pinger.go", "Pinger{}.Ping()"},
		{"caller/caller.go", "pinger.Pinger{}.Ping()"},
	} {
		source := sources[use.file]
		canonical, err := project.CanonicalPath(filepath.Join(f.root, filepath.FromSlash(use.file)))
		c.Assert(err, qt.IsNil)
		line, character := lspPoint(source, strings.Index(source, use.anchor)+strings.LastIndex(use.anchor, "Ping"))
		expected = append(expected, indexLocation{URI: watch.PathURI(canonical), Range: indexRange{
			Start: indexPoint{Line: line, Character: character}, End: indexPoint{Line: line, Character: character + len("Ping")},
		}})
	}
	sortIndexLocations(expected)
	c.Assert(results[concrete.name][1], qt.DeepEquals, expected)
}

// samePackageAlias declares a concrete method and, in the same package, calls
// it and the method of an anonymous interface that its receiver implements.
const samePackageAlias = `package samepackage

type AliasPinger = interface{ Ping() }
type Pinger struct{}

func (Pinger) Ping() {}

func Use(alias AliasPinger, pinger Pinger) {
	alias.Ping()
	pinger.Ping()
}
`

// Native gopls searches the declaring package of a concrete method for every
// corresponding use, so it also finds alias.Ping(). The index has no
// candidate for an anonymous interface: it refuses the query, and the hybrid
// tool answers it from gopls. The differential probes keep the cross-package
// layout of the same types indexed.
func TestIndexedMCPDifferentialSamePackageAnonymousInterface(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, differentialLimits(), editorFixtureSetup{profiles: differentialProfiles})
	for _, name := range []string{"api.go", "external.go"} {
		c.Assert(os.Remove(filepath.Join(f.root, name)), qt.IsNil)
	}
	c.Assert(os.WriteFile(filepath.Join(f.root, "go.mod"), []byte("module example.test/samepackage\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	path := filepath.Join(f.root, "pinger.go")
	c.Assert(os.WriteFile(path, []byte(samePackageAlias), 0o600), qt.IsNil)
	indexed, closeIndexed := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
	defer closeIndexed()
	hybrid, closeHybrid := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Hybrid: true})
	defer closeHybrid()

	// The query on the interface method stays indexed and exact.
	compareIndexedWithNative(t, ctx, f, indexed, f.root, []differentialProbe{
		{name: "same-package alias interface method", file: "pinger.go", anchor: "alias.Ping()", identifier: "Ping"},
	})

	concrete := differentialProbe{name: "same-package alias concrete method", file: "pinger.go", anchor: "pinger.Ping()", identifier: "Ping"}
	arguments := indexedProbeArguments(t, f.root, concrete)
	refused, err := indexed.CallTool(ctx, &mcp.CallToolParams{Name: indexReferences, Arguments: arguments})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, refused, contract.CodeIndexQuery)

	fallback, err := hybrid.CallTool(ctx, &mcp.CallToolParams{Name: hybridReferences, Arguments: arguments})
	c.Assert(err, qt.IsNil)
	c.Assert(fallback.IsError, qt.IsFalse, qt.Commentf("%v", fallback.Content))
	navigation := navigationPayload(t, fallback)
	c.Assert(navigation.Engine, qt.Equals, "native-gopls")
	oracle, closeOracle := openDifferentialOracle(t, ctx, f, f.root)
	defer closeOracle()
	want := nativeProbeLocations(t, ctx, oracle, f.root, concrete, true)
	sortIndexLocations(navigation.Locations)
	sortIndexLocations(want)
	c.Assert(navigation.Locations, qt.DeepEquals, want)

	// The answer is the declaration and both calls, alias.Ping() included.
	canonical, err := project.CanonicalPath(path)
	c.Assert(err, qt.IsNil)
	var expected []indexLocation
	for _, anchor := range []string{"func (Pinger) Ping()", "alias.Ping()", "pinger.Ping()"} {
		line, character := lspPoint(samePackageAlias, strings.Index(samePackageAlias, anchor)+strings.Index(anchor, "Ping("))
		expected = append(expected, indexLocation{URI: watch.PathURI(canonical), Range: indexRange{
			Start: indexPoint{Line: line, Character: character}, End: indexPoint{Line: line, Character: character + len("Ping")},
		}})
	}
	c.Assert(want, qt.DeepEquals, expected)
}

// samePackageError declares two Error methods and, in the same package,
// calls both and the method of the predeclared error interface. Only the
// first method implements error.
const samePackageError = `package samepackage

type MyErr struct{}

func (MyErr) Error() string { return "same package" }

type Code struct{}

func (Code) Error() int { return 1 }

func Use(err error, mine MyErr, code Code) {
	_ = err.Error()
	_ = mine.Error()
	_ = code.Error()
}
`

// Native gopls searches the declaring package of a concrete method for every
// corresponding use, so it also finds err.Error() for MyErr.Error. No indexed
// package offers error as a candidate: the index refuses the query, and the
// hybrid tool answers it from gopls. Code.Error does not implement error, so
// its query stays indexed and exact.
func TestIndexedMCPDifferentialSamePackageExternalInterface(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, differentialLimits(), editorFixtureSetup{profiles: differentialProfiles})
	for _, name := range []string{"api.go", "external.go"} {
		c.Assert(os.Remove(filepath.Join(f.root, name)), qt.IsNil)
	}
	c.Assert(os.WriteFile(filepath.Join(f.root, "go.mod"), []byte("module example.test/samepackage\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	path := filepath.Join(f.root, "errors.go")
	c.Assert(os.WriteFile(path, []byte(samePackageError), 0o600), qt.IsNil)
	indexed, closeIndexed := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
	defer closeIndexed()
	hybrid, closeHybrid := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Hybrid: true})
	defer closeHybrid()

	compareIndexedWithNative(t, ctx, f, indexed, f.root, []differentialProbe{
		{name: "same-package method that does not implement error", file: "errors.go", anchor: "code.Error()", identifier: "Error"},
	})

	concrete := differentialProbe{name: "same-package error implementation", file: "errors.go", anchor: "mine.Error()", identifier: "Error"}
	arguments := indexedProbeArguments(t, f.root, concrete)
	refused, err := indexed.CallTool(ctx, &mcp.CallToolParams{Name: indexReferences, Arguments: arguments})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, refused, contract.CodeIndexQuery)

	fallback, err := hybrid.CallTool(ctx, &mcp.CallToolParams{Name: hybridReferences, Arguments: arguments})
	c.Assert(err, qt.IsNil)
	c.Assert(fallback.IsError, qt.IsFalse, qt.Commentf("%v", fallback.Content))
	navigation := navigationPayload(t, fallback)
	c.Assert(navigation.Engine, qt.Equals, "native-gopls")
	oracle, closeOracle := openDifferentialOracle(t, ctx, f, f.root)
	defer closeOracle()
	want := nativeProbeLocations(t, ctx, oracle, f.root, concrete, true)
	sortIndexLocations(navigation.Locations)
	sortIndexLocations(want)
	c.Assert(navigation.Locations, qt.DeepEquals, want)

	// The answer is the declaration and both calls, err.Error() included.
	canonical, err := project.CanonicalPath(path)
	c.Assert(err, qt.IsNil)
	var expected []indexLocation
	for _, anchor := range []string{"func (MyErr) Error()", "err.Error()", "mine.Error()"} {
		line, character := lspPoint(samePackageError, strings.Index(samePackageError, anchor)+strings.Index(anchor, "Error("))
		expected = append(expected, indexLocation{URI: watch.PathURI(canonical), Range: indexRange{
			Start: indexPoint{Line: line, Character: character}, End: indexPoint{Line: line, Character: character + len("Error")},
		}})
	}
	c.Assert(want, qt.DeepEquals, expected)
}

// externalConcreteReading declares an interface method and, in the same
// package, calls it and the methods of concrete types that no workspace
// package declares: from the standard library, from the module cache, and
// from a local replacement. Text.Read has another signature.
const externalConcreteReading = `package reading

import (
	"bytes"

	"example.test/provider"
	"example.test/replacement"
)

type Reader interface{ Read([]byte) (int, error) }

func Use(reader Reader, buffer *bytes.Buffer, cached provider.Outer, replaced replacement.Source, text provider.Text) {
	_, _ = reader.Read(nil)
	_, _ = buffer.Read(nil)
	_, _ = cached.Read(nil)
	_, _ = replaced.Read(nil)
	_ = text.Read()
}
`

// externalConcreteCaller calls the interface method and the method of a
// corresponding concrete type in another package.
const externalConcreteCaller = `package caller

import (
	"bytes"

	"example.test/externalconcrete/reading"
)

func Use(reader reading.Reader, buffer *bytes.Buffer) {
	_, _ = reader.Read(nil)
	_, _ = buffer.Read(nil)
}
`

// Native gopls searches the declaring package of an interface method for
// every corresponding use, so it also finds the calls on concrete types from
// outside the workspace, whatever provides them. It does not find the same
// call in another package. The index must return the same locations.
func TestIndexedMCPDifferentialSamePackageExternalConcreteType(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cache, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	f := newEditorFixtureWith(t, ctx, differentialLimits(), editorFixtureSetup{profiles: map[string]project.Profile{
		"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", Env: map[string]string{"GOMODCACHE": cache}},
	}})
	replacement, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	writeSourceFiles(t, replacement, map[string]string{
		"go.mod": "module example.test/replacement\n\ngo 1.26.11\n",
		"replacement.go": `package replacement

type Source struct{}

func (Source) Read([]byte) (int, error) { return 0, nil }
`,
	})
	sources := map[string]string{"reading/reading.go": externalConcreteReading, "caller/caller.go": externalConcreteCaller}
	replaceFixtureSources(t, f.root, fmt.Sprintf("module example.test/externalconcrete\n\ngo 1.26.11\n\n"+
		"require (\n\texample.test/provider %s\n\texample.test/replacement v0.0.0\n)\n\nreplace example.test/replacement => %q\n",
		testmodule.Version, filepath.ToSlash(replacement)), sources)
	proxy := testmodule.Proxy(t, "example.test/provider", map[string]string{"provider.go": `package provider

type Source struct{}

func (*Source) Read([]byte) (int, error) { return 0, nil }

type Outer struct{ *Source }

type Text struct{}

func (Text) Read() string { return "" }
`})
	// #nosec G204 -- The verified test Go SDK downloads only from the owned fixture proxy.
	command := exec.CommandContext(ctx, testGo(t), "mod", "download", "-modcacherw", "example.test/provider")
	command.Dir = f.root
	command.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOWORK=off", "GOENV=off", "GOFLAGS=",
		"GOPROXY="+watch.PathURI(proxy), "GOSUMDB=off", "GONOPROXY=none", "GOMODCACHE="+cache)
	output, err := command.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("download fixture: %s", output))
	indexed, closeIndexed := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
	defer closeIndexed()

	const declaring, importing = "query in the declaring package", "query in an importing package"
	results := compareIndexedWithNative(t, ctx, f, indexed, f.root, []differentialProbe{
		{name: declaring, file: "reading/reading.go", anchor: "reader.Read(nil)", identifier: "Read"},
		{name: importing, file: "caller/caller.go", anchor: "reader.Read(nil)", identifier: "Read"},
	})
	expected := fixtureLocations(t, f.root, sources, "Read", []fixtureUse{
		{"reading/reading.go", "{ Read([]byte)"},
		{"reading/reading.go", "reader.Read(nil)"},
		{"reading/reading.go", "buffer.Read(nil)"},
		{"reading/reading.go", "cached.Read(nil)"},
		{"reading/reading.go", "replaced.Read(nil)"},
		{"caller/caller.go", "reader.Read(nil)"},
	})
	c.Assert(results[declaring][1], qt.DeepEquals, expected)
	c.Assert(results[importing][1], qt.DeepEquals, expected)
}

// dependencyMethodSources selects methods that package bytes and package io
// declare. Package reading declares types that correspond to them, caller
// imports it, and alone declares a corresponding type of its own. Package
// plain calls the same methods and reaches no corresponding type.
var dependencyMethodSources = map[string]string{
	"reading/reading.go": `package reading

import (
	"bytes"
	"io"
)

type Reader interface{ Read([]byte) (int, error) }

type Grower interface {
	Read([]byte) (int, error)
	Grow(int)
}

type Missing interface {
	Read([]byte) (int, error)
	Missing()
}

type Text interface{ Read() string }

type Mine struct{}

func (Mine) Read([]byte) (int, error) { return 0, nil }

type Holder struct{ *bytes.Buffer }

func Use(reader Reader, grower Grower, missing Missing, text Text, mine Mine, holder Holder, buffer *bytes.Buffer, source io.Reader) {
	reader.Read(nil)
	grower.Read(nil)
	missing.Read(nil)
	text.Read()
	mine.Read(nil)
	holder.Read(nil)
	buffer.Read(nil)
	source.Read(nil)
	buffer.Grow(1)
}
`,
	"caller/caller.go": `package caller

import (
	"bytes"
	"io"

	"example.test/dependencymethod/reading"
)

func Use(reader reading.Reader, mine reading.Mine, buffer *bytes.Buffer, source io.Reader) {
	reader.Read(nil)
	mine.Read(nil)
	buffer.Read(nil)
	source.Read(nil)
}
`,
	"alone/alone.go": `package alone

type Reader interface{ Read([]byte) (int, error) }

func Use(reader Reader) { reader.Read(nil) }
`,
	"plain/plain.go": `package plain

import (
	"bytes"
	"io"
)

func Use(buffer *bytes.Buffer, source io.Reader) {
	buffer.Read(nil)
	source.Read(nil)
	buffer.Len()
}
`,
}

// A query can start on a method that a dependency declares. Native gopls then
// returns the uses through the corresponding types of workspace packages, and
// the uses inside the dependency. The index searches only workspace packages,
// so the test leaves the second kind out of the native result.
func TestIndexedMCPDifferentialDependencyMethod(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, differentialLimits(), editorFixtureSetup{profiles: differentialProfiles})
	replaceFixtureSources(t, f.root, "module example.test/dependencymethod\n\ngo 1.26.11\n", dependencyMethodSources)
	indexed, closeIndexed := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
	defer closeIndexed()
	oracle, closeOracle := openDifferentialOracle(t, ctx, f, f.root)
	defer closeOracle()
	root, err := project.CanonicalPath(f.root)
	c.Assert(err, qt.IsNil)

	for _, probe := range []struct {
		file, anchor, identifier string
		uses                     int
	}{
		{"reading/reading.go", "buffer.Read(nil)", "Read", 8},
		{"reading/reading.go", "source.Read(nil)", "Read", 14},
		{"caller/caller.go", "buffer.Read(nil)", "Read", 8},
		{"caller/caller.go", "source.Read(nil)", "Read", 14},
		{"plain/plain.go", "buffer.Read(nil)", "Read", 8},
		{"plain/plain.go", "source.Read(nil)", "Read", 14},
		{"reading/reading.go", "holder.Read(nil)", "Read", 8},
		{"reading/reading.go", "buffer.Grow(1)", "Grow", 1},
		{"plain/plain.go", "buffer.Len()", "Len", 1},
	} {
		name := probe.file + " " + probe.anchor
		query := differentialProbe{name: name, file: probe.file, anchor: probe.anchor, identifier: probe.identifier}
		results := readIndexedLocations(t, ctx, indexed, f.root, []differentialProbe{query})[name]
		definition, references := results[0], results[1]
		c.Assert(definition, qt.DeepEquals, nativeProbeLocations(t, ctx, oracle, f.root, query, false), qt.Commentf("%s", name))
		native := slices.DeleteFunc(nativeProbeLocations(t, ctx, oracle, f.root, query, true), func(location indexLocation) bool {
			path, err := watch.URIPath(location.URI)
			c.Assert(err, qt.IsNil)
			return !watch.Within(root, path) && !slices.Contains(definition, location)
		})
		sortIndexLocations(references)
		sortIndexLocations(native)
		c.Check(references, qt.DeepEquals, native, qt.Commentf("%s", name))
		// The declaration is one of the references.
		c.Check(references, qt.HasLen, probe.uses+1, qt.Commentf("%s", name))
	}
}

// searchScopeSources has two targets that other types embed: the method of
// fmt.Stringer, through naming.Wide, and the method of part.Part, through
// naming.Whole. Package dependent imports naming, and unrelated does not.
var searchScopeSources = map[string]string{
	"naming/naming.go": `package naming

import (
	"fmt"

	"example.test/searchscope/part"
)

type Wide interface{ fmt.Stringer }

type Name struct{}

func (Name) String() string { return "" }

type Closer interface {
	Close()
	Reset()
}

type Whole struct{ part.Part }

func (Whole) Reset() {}

func Use(name Name, closer Closer) {
	_ = name.String()
	closer.Close()
}
`,
	"part/part.go": `package part

type Part struct{}

func (Part) Close() {}

func Use(part Part) { part.Close() }
`,
	"dependent/dependent.go": `package dependent

import (
	"fmt"

	_ "example.test/searchscope/naming"
	"example.test/searchscope/part"
)

func Use(value fmt.Stringer, part part.Part) {
	_ = value.String()
	part.Close()
}
`,
	"unrelated/unrelated.go": `package unrelated

import (
	"fmt"

	"example.test/searchscope/part"
)

func Use(value fmt.Stringer, part part.Part) {
	_ = value.String()
	part.Close()
}
`,
}

// A method that a candidate embeds counts only in the packages that depend
// on the candidate's package or on the declaring package of the queried
// method. The index must not return its uses from other packages, whether
// the method belongs to an interface outside the workspace or to a type of
// another workspace package.
func TestIndexedMCPDifferentialEmbeddedMethodScope(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, differentialLimits(), editorFixtureSetup{profiles: differentialProfiles})
	replaceFixtureSources(t, f.root, "module example.test/searchscope\n\ngo 1.26.11\n", searchScopeSources)
	indexed, closeIndexed := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
	defer closeIndexed()

	const external, workspace = "method of an external interface", "method of a workspace type"
	results := compareIndexedWithNative(t, ctx, f, indexed, f.root, []differentialProbe{
		{name: external, file: "naming/naming.go", anchor: "name.String()", identifier: "String"},
		{name: workspace, file: "naming/naming.go", anchor: "closer.Close()", identifier: "Close"},
	})
	c.Assert(results[external][1], qt.DeepEquals, fixtureLocations(t, f.root, searchScopeSources, "String", []fixtureUse{
		{"naming/naming.go", ") String() string"},
		{"naming/naming.go", "name.String()"},
		{"dependent/dependent.go", "value.String()"},
	}))
	c.Assert(results[workspace][1], qt.DeepEquals, fixtureLocations(t, f.root, searchScopeSources, "Close", []fixtureUse{
		{"naming/naming.go", "\tClose()\n\tReset()"},
		{"naming/naming.go", "closer.Close()"},
		{"dependent/dependent.go", "part.Close()"},
	}))
}

// replaceFixtureSources replaces the editor fixture's sources and module
// declaration with the given ones.
func replaceFixtureSources(t *testing.T, root, declaration string, sources map[string]string) {
	t.Helper()
	c := qt.New(t)
	for _, name := range []string{"api.go", "external.go"} {
		c.Assert(os.Remove(filepath.Join(root, name)), qt.IsNil)
	}
	writeSourceFiles(t, root, map[string]string{"go.mod": declaration})
	writeSourceFiles(t, root, sources)
}

func writeSourceFiles(t *testing.T, root string, sources map[string]string) {
	t.Helper()
	c := qt.New(t)
	for name, source := range sources {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(source), 0o600), qt.IsNil)
	}
}

// fixtureUse names one expected location: the identifier in the first match
// of anchor in file.
type fixtureUse struct{ file, anchor string }

func fixtureLocations(t *testing.T, root string, sources map[string]string, identifier string, uses []fixtureUse) []indexLocation {
	t.Helper()
	c := qt.New(t)
	locations := make([]indexLocation, 0, len(uses))
	for _, use := range uses {
		source := sources[use.file]
		offset := differentialOffset(t, source, differentialProbe{name: use.file, anchor: use.anchor, identifier: identifier})
		canonical, err := project.CanonicalPath(filepath.Join(root, filepath.FromSlash(use.file)))
		c.Assert(err, qt.IsNil)
		line, character := lspPoint(source, offset)
		locations = append(locations, indexLocation{URI: watch.PathURI(canonical), Range: indexRange{
			Start: indexPoint{Line: line, Character: character}, End: indexPoint{Line: line, Character: character + len(identifier)},
		}})
	}
	sortIndexLocations(locations)
	return locations
}

// prepareDifferentialFixture replaces the editor fixture's sources with the
// differential application and adds a linked worktree whose application
// differs. It returns the worktree root.
func prepareDifferentialFixture(t *testing.T, ctx context.Context, f *editorFixture) string {
	t.Helper()
	c := qt.New(t)
	for _, name := range []string{"api.go", "external.go"} {
		c.Assert(os.Remove(filepath.Join(f.root, name)), qt.IsNil)
	}
	c.Assert(os.WriteFile(filepath.Join(f.root, "go.mod"), []byte("module example.test/differential\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	writeDifferentialSources(t, f.root, differentialApplication, differentialDependency, differentialForeign)
	gitRun(t, ctx, f.root, "init", "-q")
	gitRun(t, ctx, f.root, "add", ".")
	gitRun(t, ctx, f.root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "fixture")
	worktreeParent := t.TempDir()
	child := filepath.Join(worktreeParent, "child")
	gitRun(t, ctx, f.root, "worktree", "add", "-q", "-b", "child", child)
	childApplication := strings.Replace(differentialApplication,
		"func WorktreeValue() int { return 1 }",
		"// Child has distinct source and a distinct definition position.\nfunc WorktreeValue() int { return 2 }", 1)
	c.Assert(os.WriteFile(filepath.Join(child, "application", "application.go"), []byte(childApplication), 0o600), qt.IsNil)

	registrations, err := f.s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(registrations, qt.HasLen, 1)
	config := registrations[0].Config
	config.Discovery = "git"
	_, err = f.s.registry.Update(ctx, registrations[0].ID, registrations[0].Revision, config)
	c.Assert(err, qt.IsNil)

	return child
}

func checkDifferentialInitial(t *testing.T, ctx context.Context, f *editorFixture, mainIndex, childIndex *mcp.ClientSession, child string) {
	t.Helper()
	c := qt.New(t)
	mainInitial := compareIndexedWithNative(t, ctx, f, mainIndex, f.root, differentialProbes)
	childInitial := compareIndexedWithNative(t, ctx, f, childIndex, child, differentialProbes)
	mainDefinition := mainInitial["worktree function"][0][0]
	childDefinition := childInitial["worktree function"][0][0]
	c.Assert(mainDefinition.URI, qt.Not(qt.Equals), childDefinition.URI)
	c.Assert(mainDefinition.Range.Start.Line, qt.Not(qt.Equals), childDefinition.Range.Start.Line)
}

func checkDifferentialEdits(t *testing.T, ctx context.Context, f *editorFixture, mainIndex, childIndex *mcp.ClientSession, child string) {
	t.Helper()
	c := qt.New(t)
	// An immediate request after editing package A must reread the young file.
	// The unchanged dependency must be imported from the retained artifact.
	beforeApplication := f.s.index.status()
	applicationEdit := strings.Replace(differentialApplication, "func Use() int {", "func Use() int {\n\t// Package A body edit.", 1)
	applicationPath := filepath.Join(f.root, "application", "application.go")
	c.Assert(os.WriteFile(applicationPath, []byte(applicationEdit), 0o600), qt.IsNil)
	info, err := os.Stat(applicationPath)
	c.Assert(err, qt.IsNil)
	requestStarted := time.Now()
	c.Assert(requestStarted.Before(info.ModTime().Add(2*time.Second)), qt.IsTrue,
		qt.Commentf("edited file is not inside the young-file window: %s", info.ModTime()))
	applicationResults := readIndexedLocations(t, ctx, mainIndex, f.root, differentialProbes)
	// #nosec G304 -- applicationPath is inside this test's owned temporary repository.
	applicationBytes, err := os.ReadFile(applicationPath)
	c.Assert(err, qt.IsNil)
	c.Assert(applicationBytes, qt.DeepEquals, []byte(applicationEdit))
	compareIndexedResultsWithNative(t, ctx, f, f.root, differentialProbes, applicationResults)
	afterApplication := f.s.index.status()
	c.Assert(afterApplication.TypeChecks-beforeApplication.TypeChecks, qt.Equals, 1)
	c.Assert(afterApplication.ArtifactHits > beforeApplication.ArtifactHits, qt.IsTrue,
		qt.Commentf("dependency artifact was not reused: before=%+v after=%+v", beforeApplication, afterApplication))

	// Shift dependency B and change Method's public signature. Updating both
	// packages exercises an actual dependency API edit rather than only a body
	// change: the rebuilt correspondence must still resolve every definition and
	// reference to the same locations as native gopls.
	beforeDependency := f.s.index.status()
	dependencyEdit := strings.Replace(differentialDependency, "package dependency\n",
		"package dependency\n\n// Dependency B edit.\n", 1)
	dependencyEdit = strings.Replace(dependencyEdit,
		"func (item Item) Method() int { return item.X + ExportedVar }",
		"func (item Item) Method(delta int) int { return item.X + ExportedVar + delta }", 1)
	applicationAPIEdit := strings.ReplaceAll(applicationEdit, "item.Method()", "item.Method(0)")
	applicationAPIEdit = strings.ReplaceAll(applicationAPIEdit, "embedded.Method()", "embedded.Method(0)")
	c.Assert(os.WriteFile(filepath.Join(f.root, "dependency", "dependency.go"), []byte(dependencyEdit), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(applicationPath, []byte(applicationAPIEdit), 0o600), qt.IsNil)
	apiEditProbes := slices.Clone(differentialProbes)
	for index := range apiEditProbes {
		apiEditProbes[index].anchor = strings.ReplaceAll(apiEditProbes[index].anchor, "item.Method()", "item.Method(0)")
		apiEditProbes[index].anchor = strings.ReplaceAll(apiEditProbes[index].anchor, "embedded.Method()", "embedded.Method(0)")
	}
	compareIndexedWithNative(t, ctx, f, mainIndex, f.root, apiEditProbes)
	afterDependency := f.s.index.status()
	c.Assert(afterDependency.TypeChecks > beforeDependency.TypeChecks, qt.IsTrue)

	// The sibling remains pinned to its own bytes after both main-worktree edits.
	compareIndexedWithNative(t, ctx, f, childIndex, child, differentialProbes)
}

func TestIndexedMCPDifferentialTestVariants(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour
	limits.RequestTimeout = time.Minute
	limits.InitializationTimeout = time.Minute
	f := newEditorFixtureWithProfiles(t, ctx, limits, map[string]project.Profile{
		"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", IndexTests: true, Tags: []string{"testtag"}},
	})
	for _, name := range []string{"api.go", "external.go"} {
		c.Assert(os.Remove(filepath.Join(f.root, name)), qt.IsNil)
	}
	c.Assert(os.WriteFile(filepath.Join(f.root, "go.mod"), []byte("module example.test/testvariants\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	writeIndexedTestVariantSources(t, f.root)
	gitRun(t, ctx, f.root, "init", "-q")
	gitRun(t, ctx, f.root, "add", ".")
	gitRun(t, ctx, f.root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "fixture")
	child := filepath.Join(t.TempDir(), "child")
	gitRun(t, ctx, f.root, "worktree", "add", "-q", "-b", "test-child", child)
	shiftedInternal := strings.Replace(testVariantInternal, "func TestInternal", "\nfunc TestInternal", 1)
	c.Assert(os.WriteFile(filepath.Join(child, "library", "internal_test.go"), []byte(shiftedInternal), 0o600), qt.IsNil)

	registrations, err := f.s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	config := registrations[0].Config
	config.Discovery = "git"
	_, err = f.s.registry.Update(ctx, registrations[0].ID, registrations[0].Revision, config)
	c.Assert(err, qt.IsNil)

	main, closeMain := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
	defer closeMain()
	beforeChild := f.s.index.status()
	other, closeOther := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: child, Indexed: true})
	defer closeOther()
	afterChild := f.s.index.status()
	c.Assert(afterChild.ArtifactHits > beforeChild.ArtifactHits, qt.IsTrue,
		qt.Commentf("identical test variants were not reused: before=%+v after=%+v", beforeChild, afterChild))

	mainResults := compareIndexedWithNative(t, ctx, f, main, f.root, testVariantProbes)
	childResults := compareIndexedWithNative(t, ctx, f, other, child, testVariantProbes)
	mainInternal := mainResults["internal test function"][0][0]
	childInternal := childResults["internal test function"][0][0]
	c.Assert(mainInternal.Range.Start.Line, qt.Not(qt.Equals), childInternal.Range.Start.Line)

	scope := callIndexedTool(t, ctx, main, indexReferences, indexedProbeArguments(t, f.root, testVariantProbes[0])).Scope
	c.Assert(scope, qt.DeepEquals, indexScope{SavedFiles: true, MainModules: 1, Tests: true,
		GOOS: "linux", GOARCH: "amd64", BuildTags: []string{"testtag"}})

	const added = "package library\nfunc AddedOnlyForTests() int { return Production() }\n"
	addedPath := filepath.Join(f.root, "library", "added_test.go")
	c.Assert(os.WriteFile(addedPath, []byte(added), 0o600), qt.IsNil)
	addedProbe := differentialProbe{name: "added test", file: "library/added_test.go", anchor: "AddedOnlyForTests", identifier: "AddedOnlyForTests"}
	compareIndexedWithNative(t, ctx, f, main, f.root, []differentialProbe{addedProbe, testVariantProbes[0]})

	renamedPath := filepath.Join(f.root, "library", "renamed_test.go")
	c.Assert(os.Rename(addedPath, renamedPath), qt.IsNil)
	renamedProbe := addedProbe
	renamedProbe.name, renamedProbe.file = "renamed test", "library/renamed_test.go"
	compareIndexedWithNative(t, ctx, f, main, f.root, []differentialProbe{renamedProbe, testVariantProbes[0]})
	c.Assert(os.Remove(renamedPath), qt.IsNil)
	afterDelete := compareIndexedWithNative(t, ctx, f, main, f.root, []differentialProbe{testVariantProbes[0]})
	for _, location := range afterDelete[testVariantProbes[0].name][1] {
		c.Assert(location.URI, qt.Not(qt.Equals), watch.PathURI(renamedPath))
	}

	helperPath := filepath.Join(f.root, "testonly", "helper.go")
	externalPath := filepath.Join(f.root, "library", "external_test.go")
	c.Assert(os.WriteFile(helperPath, []byte(strings.Replace(testVariantHelper, "Helper", "ChangedHelper", 1)), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(externalPath, []byte(strings.ReplaceAll(testVariantExternal, "Helper", "ChangedHelper")), 0o600), qt.IsNil)
	changedHelper := differentialProbe{name: "changed test-only dependency", file: "library/external_test.go",
		anchor: "testonly.ChangedHelper()", identifier: "ChangedHelper"}
	compareIndexedWithNative(t, ctx, f, main, f.root, []differentialProbe{changedHelper, testVariantProbes[0]})
	// The sibling remains pinned to its own test-only dependency and source.
	compareIndexedWithNative(t, ctx, f, other, child, testVariantProbes)
}

func writeIndexedTestVariantSources(t *testing.T, root string) {
	t.Helper()
	c := qt.New(t)
	for _, file := range []struct{ name, contents string }{
		{"library/library.go", testVariantProduction},
		{"library/internal_test.go", testVariantInternal},
		{"library/external_test.go", testVariantExternal},
		{"library/tagged_test.go", testVariantTagged},
		{"testonly/helper.go", testVariantHelper},
	} {
		path := filepath.Join(root, filepath.FromSlash(file.name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(file.contents), 0o600), qt.IsNil)
	}
}

var testVariantProbes = []differentialProbe{
	{name: "production references in tests", file: "library/library.go", anchor: "func Production", identifier: "Production"},
	{name: "internal test function", file: "library/internal_test.go", anchor: "func TestInternal", identifier: "TestInternal"},
	{name: "internal generic method", file: "library/internal_test.go", anchor: "box.Get()", identifier: "Get"},
	{name: "external production reference", file: "library/external_test.go", anchor: "library.Production()", identifier: "Production"},
	{name: "test-only import", file: "library/external_test.go", anchor: "testonly.Helper()", identifier: "Helper"},
	{name: "tagged test", file: "library/tagged_test.go", anchor: "func TaggedHelper", identifier: "TaggedHelper"},
	{name: "example", file: "library/external_test.go", anchor: "func ExampleProduction", identifier: "ExampleProduction"},
	{name: "benchmark", file: "library/external_test.go", anchor: "func BenchmarkProduction", identifier: "BenchmarkProduction"},
	{name: "fuzz", file: "library/external_test.go", anchor: "func FuzzProduction", identifier: "FuzzProduction"},
}

const testVariantProduction = `package library

func Production() int { return 1 }

type Box[T any] struct{ Value T }
func (box Box[T]) Get() T { return box.Value }
`

const testVariantInternal = `package library

import "testing"

func TestInternal(t *testing.T) {
	_ = Production()
	box := Box[int]{Value: 1}
	_ = box.Get()
}
func InternalHelper() int { return Production() }
`

const testVariantExternal = `package library_test

import (
	"testing"

	library "example.test/testvariants/library"
	"example.test/testvariants/testonly"
)

func TestExternal(t *testing.T) { _, _ = library.Production(), testonly.Helper() }
func BenchmarkProduction(b *testing.B) { _ = library.Production() }
func FuzzProduction(f *testing.F) { f.Fuzz(func(t *testing.T) { _ = library.Production() }) }
func ExampleProduction() { _ = library.Production() }
`

const testVariantTagged = `//go:build testtag

package library

func TaggedHelper() int { return Production() }
`

const testVariantHelper = `package testonly

func Helper() int { return 2 }
`

func writeDifferentialSources(t *testing.T, root, application, dependency, foreign string) {
	t.Helper()
	c := qt.New(t)
	for _, directory := range []string{"application", "dependency", "foreign"} {
		c.Assert(os.MkdirAll(filepath.Join(root, directory), 0o700), qt.IsNil)
	}
	c.Assert(os.WriteFile(filepath.Join(root, "application", "application.go"), []byte(application), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "dependency", "dependency.go"), []byte(dependency), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "foreign", "foreign.go"), []byte(foreign), 0o600), qt.IsNil)
}

func compareIndexedWithNative(t *testing.T, ctx context.Context, fixture *editorFixture, indexed *mcp.ClientSession,
	root string, probes []differentialProbe,
) map[string][][]indexLocation {
	t.Helper()
	results := readIndexedLocations(t, ctx, indexed, root, probes)
	compareIndexedResultsWithNative(t, ctx, fixture, root, probes, results)
	return results
}

func readIndexedLocations(t *testing.T, ctx context.Context, indexed *mcp.ClientSession,
	root string, probes []differentialProbe,
) map[string][][]indexLocation {
	t.Helper()
	results := make(map[string][][]indexLocation, len(probes))
	for _, probe := range probes {
		arguments := indexedProbeArguments(t, root, probe)
		definition := callIndexedTool(t, ctx, indexed, indexDefinition, arguments).Locations
		references := callIndexedTool(t, ctx, indexed, indexReferences, arguments).Locations
		results[probe.name] = [][]indexLocation{definition, references}
	}
	return results
}

func compareIndexedResultsWithNative(t *testing.T, ctx context.Context, fixture *editorFixture,
	root string, probes []differentialProbe, results map[string][][]indexLocation, openedFiles ...string,
) {
	t.Helper()
	c := qt.New(t)
	oracle, closeOracle := openDifferentialProfileOracle(t, ctx, fixture, root, "", openedFiles)
	defer closeOracle()
	for _, probe := range probes {
		definition := results[probe.name][0]
		references := results[probe.name][1]
		nativeDefinition := nativeProbeLocations(t, ctx, oracle, root, probe, false)
		nativeReferences := nativeProbeLocations(t, ctx, oracle, root, probe, true)
		sortIndexLocations(definition)
		sortIndexLocations(references)
		sortIndexLocations(nativeDefinition)
		sortIndexLocations(nativeReferences)
		c.Assert(definition, qt.DeepEquals, nativeDefinition, qt.Commentf("%s definition", probe.name))
		c.Assert(references, qt.DeepEquals, nativeReferences, qt.Commentf("%s references", probe.name))
	}
}

func indexedProbeArguments(t *testing.T, root string, probe differentialProbe) map[string]any {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(probe.file))
	// #nosec G304 -- path is a static probe inside this test's owned temporary repository.
	text, err := os.ReadFile(path)
	qt.New(t).Assert(err, qt.IsNil)
	offset := differentialOffset(t, string(text), probe)
	return map[string]any{"uri": watch.PathURI(path), "byteOffset": offset}
}

func nativeProbeLocations(t *testing.T, ctx context.Context, client *keeper.Client, root string,
	probe differentialProbe, references bool,
) []indexLocation {
	t.Helper()
	c := qt.New(t)
	path := filepath.Join(root, filepath.FromSlash(probe.file))
	// #nosec G304 -- path is a static probe inside this test's owned temporary repository.
	text, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	offset := differentialOffset(t, string(text), probe)
	line, character := lspPoint(string(text), offset)
	params := map[string]any{
		"textDocument": map[string]any{"uri": keeper.FileURI(path)},
		"position":     map[string]int{"line": line, "character": character},
	}
	method := "textDocument/definition"
	if references {
		method = "textDocument/references"
		params["context"] = map[string]bool{"includeDeclaration": true}
	}
	var locations []indexLocation
	err = client.Call(ctx, method, params, &locations)
	c.Assert(err, qt.IsNil, qt.Commentf("%s %s response cause: %v", probe.name, method, errors.Unwrap(err)))
	for i, location := range locations {
		path, err := watch.URIPath(location.URI)
		c.Assert(err, qt.IsNil)
		locations[i].URI = watch.PathURI(canonicalResultPath(t, root, path))
	}
	return locations
}

// canonicalResultPath removes directory aliases from a native result. A link
// that leaves root keeps its name, which is the only name root has for it.
func canonicalResultPath(t *testing.T, root, path string) string {
	t.Helper()
	c := qt.New(t)
	canonical, err := project.CanonicalPath(path)
	c.Assert(err, qt.IsNil)
	root, err = project.CanonicalPath(root)
	c.Assert(err, qt.IsNil)
	parent, err := project.CanonicalPath(filepath.Dir(path))
	c.Assert(err, qt.IsNil)
	if watch.Within(root, parent) && !watch.Within(root, canonical) {
		return filepath.Join(parent, filepath.Base(path))
	}
	return canonical
}

func differentialOffset(t *testing.T, text string, probe differentialProbe) int {
	t.Helper()
	c := qt.New(t)
	anchor := strings.Index(text, probe.anchor)
	c.Assert(anchor, qt.Not(qt.Equals), -1, qt.Commentf("missing %s anchor %q", probe.name, probe.anchor))
	identifier := strings.Index(probe.anchor, probe.identifier)
	c.Assert(identifier, qt.Not(qt.Equals), -1,
		qt.Commentf("missing %s identifier %q", probe.name, probe.identifier))
	return anchor + identifier
}

func lspPoint(text string, offset int) (int, int) {
	line := strings.Count(text[:offset], "\n")
	start := strings.LastIndex(text[:offset], "\n") + 1
	return line, offset - start
}

func sortIndexLocations(locations []indexLocation) {
	slices.SortFunc(locations, func(left, right indexLocation) int {
		if order := strings.Compare(left.URI, right.URI); order != 0 {
			return order
		}
		for _, pair := range [][2]int{
			{left.Range.Start.Line, right.Range.Start.Line},
			{left.Range.Start.Character, right.Range.Start.Character},
			{left.Range.End.Line, right.Range.End.Line},
			{left.Range.End.Character, right.Range.End.Character},
		} {
			if pair[0] < pair[1] {
				return -1
			}
			if pair[0] > pair[1] {
				return 1
			}
		}
		return 0
	})
}

func openDifferentialOracle(t *testing.T, ctx context.Context, fixture *editorFixture, root string) (*keeper.Client, func()) {
	t.Helper()
	return openDifferentialProfileOracle(t, ctx, fixture, root, "", nil)
}

// Select the qualified native profile. A targeted test opens only files that
// belong to that profile, so gopls cannot infer a view for an excluded file.
func openDifferentialProfileOracle(t *testing.T, ctx context.Context, fixture *editorFixture, root, profile string, files []string) (*keeper.Client, func()) {
	t.Helper()
	c := qt.New(t)
	conn, err := Dial(ctx, fixture.runtimeDir)
	c.Assert(err, qt.IsNil)
	c.Assert(conn.SetDeadline(time.Now().Add(time.Minute)), qt.IsNil)
	c.Assert(json.NewEncoder(conn).Encode(Request{Version: 1, Operation: "lsp", Selection: bridge.Selection{Root: root, Profile: profile},
		ClientName: "indexed-differential-oracle"}), qt.IsNil)
	reader := bufio.NewReaderSize(conn, bridge.MaxFrame+1)
	line, err := reader.ReadBytes('\n')
	c.Assert(err, qt.IsNil)
	var acknowledgment Response
	c.Assert(json.Unmarshal(line, &acknowledgment), qt.IsNil)
	c.Assert(acknowledgment.Error, qt.IsNil)
	c.Assert(conn.SetDeadline(time.Time{}), qt.IsNil)
	client, err := keeper.New(&bufferedConnection{Conn: conn, reader: reader}, keeper.Options{
		Identity: contract.Identity{ContextID: "indexed-differential-oracle", BackendEpoch: 1}, Root: root,
	})
	c.Assert(err, qt.IsNil)
	abort := ownFixtureCleanup(t, client.Abort)
	var initialized json.RawMessage
	c.Assert(client.Call(ctx, "initialize", map[string]any{
		"processId": os.Getpid(), "clientInfo": map[string]any{"name": "indexed-differential-oracle"},
		"rootUri": keeper.FileURI(root), "workspaceFolders": []map[string]string{{"uri": keeper.FileURI(root), "name": "oracle"}},
		"capabilities":          map[string]any{"window": map[string]any{"workDoneProgress": true}, "workspace": map[string]any{"configuration": true, "workspaceFolders": true}},
		"initializationOptions": map[string]any{"verboseWorkDoneProgress": true},
	}, &initialized), qt.IsNil)
	c.Assert(client.Notify(ctx, "initialized", map[string]any{}), qt.IsNil)
	open := func(path string) error {
		// #nosec G304 -- Paths are owned temporary test fixtures.
		text, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		return client.Notify(ctx, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{
			"uri": keeper.FileURI(path), "languageId": "go", "version": 1, "text": string(text),
		}})
	}
	if files != nil {
		for _, file := range files {
			c.Assert(open(filepath.Join(root, filepath.FromSlash(file))), qt.IsNil)
		}
	} else {
		c.Assert(filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() && entry.Name() == ".git" {
				return filepath.SkipDir
			}
			if entry.IsDir() || filepath.Ext(path) != ".go" {
				return nil
			}
			return open(path)
		}), qt.IsNil)
	}
	c.Assert(client.AwaitInitialLoad(ctx), qt.IsNil)
	return client, abort
}
