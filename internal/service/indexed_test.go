package service

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/testdir"
	"github.com/go-extras/goplsd/internal/testmodule"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestIndexedMCPReplacementRetainsPackageFacts(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	declaration := filepath.Join(root, "go.mod")
	const mod = "module example.test/replacement\n\ngo 1.26.11\n"
	const source = "package fixture\n\nfunc Lookup() {}\nfunc Use() { Lookup() }\n"
	name := filepath.Join(root, "fixture.go")
	c.Assert(os.WriteFile(declaration, []byte(mod), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(name, []byte(source), 0o600), qt.IsNil)
	s, factory, runtimeDir := serveIndexedFixture(t, ctx)
	registration := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}},
	}})
	c.Assert(registration.Error, qt.IsNil)
	args := map[string]any{"uri": watch.PathURI(name), "byteOffset": strings.LastIndex(source, "Lookup")}
	selection := bridge.Selection{Root: root, Indexed: true}
	client, _ := selectedNativeClient(t, ctx, runtimeDir, selection)
	first := callIndexedTool(t, ctx, client, indexDefinition, args)
	before := s.manager.Status().Contexts
	c.Assert(before, qt.HasLen, 1)
	initial := before[0]
	const replacements = 4
	for i := range replacements {
		c.Assert(os.WriteFile(declaration, []byte(fmt.Sprintf("%s\n// Rebind %d.\n", mod, i)), 0o600), qt.IsNil)
		previous := client
		client, _ = selectedNativeClient(t, ctx, runtimeDir, selection)
		answer := callIndexedTool(t, ctx, client, indexDefinition, args)
		c.Assert(answer.Locations, qt.DeepEquals, first.Locations)
		stale, err := previous.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: args})
		if err == nil {
			c.Assert(stale.IsError, qt.IsTrue)
		} else {
			c.Assert(err, qt.ErrorMatches, `(?i).*request was cancel.*`)
		}
	}
	after := s.manager.Status().Contexts
	c.Assert(after, qt.HasLen, 1)
	c.Assert(after[0].Identity.ContextID, qt.Not(qt.Equals), initial.Identity.ContextID)
	c.Assert(after[0].Identity.BackendEpoch, qt.Equals, initial.Identity.BackendEpoch)
	indexStatus := func() IndexStatus {
		response := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "status"})
		c.Assert(response.Error, qt.IsNil)
		status, ok := response.Result.(Status)
		c.Assert(ok, qt.IsTrue)
		return status.Index
	}
	owned := indexStatus()
	c.Assert(owned.MetadataJobs, qt.Equals, replacements+1)
	c.Assert(owned.ArtifactHits, qt.Equals, replacements)
	c.Assert(owned.TypeChecks, qt.Equals, 1)
	c.Assert(owned.Checkouts, qt.Equals, 1)
	c.Assert(owned.Snapshots, qt.Equals, 1)
	c.Assert(owned.ArtifactEntries, qt.Equals, 1)
	c.Assert(owned.Handoffs, qt.Equals, 0)
	c.Assert(s.closeContext(ctx, after[0].ContextID), qt.IsNil)
	c.Assert(indexStatus(), qt.DeepEquals, IndexStatus{})
	c.Assert(s.index.handoffSlots, qt.HasLen, 0)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

func TestIndexedMCPReusesRecentPackageAfterReconcile(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/toggle\n\ngo 1.27.5\n"), 0o600), qt.IsNil)
	const source = "package fixture\nfunc Lookup() {}\nfunc Use() { Lookup() }\n"
	name := filepath.Join(root, "fixture.go")
	c.Assert(os.WriteFile(name, []byte(source), 0o600), qt.IsNil)
	s, factory, runtimeDir := serveIndexedFixture(t, ctx)
	registration := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}},
	}})
	c.Assert(registration.Error, qt.IsNil)
	client, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	lookup := func(contents string, line int) {
		t.Helper()
		args := map[string]any{"uri": watch.PathURI(name), "byteOffset": strings.LastIndex(contents, "Lookup")}
		answer := callIndexedTool(t, ctx, client, indexDefinition, args)
		c.Assert(answer.Locations, qt.HasLen, 1)
		c.Assert(answer.Locations[0].Range.Start, qt.Equals, indexPoint{Line: line, Character: 5})
	}
	lookup(source, 1)
	edited := strings.Replace(source, "func Lookup", "func Added() {}\nfunc Lookup", 1)
	c.Assert(os.WriteFile(name, []byte(edited), 0o600), qt.IsNil)
	lookup(edited, 2)
	c.Assert(os.WriteFile(name, []byte(source), 0o600), qt.IsNil)
	lookup(source, 1)
	status := s.index.status()
	c.Assert(status.TypeChecks, qt.Equals, 2)
	c.Assert(status.RecentArtifacts, qt.Equals, 1)
	c.Assert(status.RecentHits, qt.Equals, 1)
	c.Assert(status.StoreHits, qt.Equals, 0)
	c.Assert(status.Snapshots, qt.Equals, 1)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

func TestIndexedMCPDeclaresAndEnforcesTestScope(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	const source = "package fixture\n\nfunc Lookup() {}\n"
	const testSource = "package fixture\n\nimport \"testing\"\n\nfunc TestLookup(t *testing.T) { Lookup() }\n"
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/testscope\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "fixture.go"), []byte(source), 0o600), qt.IsNil)
	testFile := filepath.Join(root, "fixture_test.go")
	c.Assert(os.WriteFile(testFile, []byte(testSource), 0o600), qt.IsNil)
	s, _, runtimeDir := serveIndexedFixture(t, ctx)
	registration := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Profiles: map[string]project.Profile{
			"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"},
			"tests":   {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", IndexTests: true},
		},
	}})
	c.Assert(registration.Error, qt.IsNil)
	arguments := map[string]any{"uri": watch.PathURI(testFile), "byteOffset": strings.Index(testSource, "Lookup()")}
	withoutTests, closeWithoutTests := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Profile: "default", Indexed: true})
	defer closeWithoutTests()
	refused, err := withoutTests.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: arguments})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, refused, contract.CodeIndexQuery)
	withTests, closeWithTests := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Profile: "tests", Indexed: true})
	defer closeWithTests()
	result := callIndexedTool(t, ctx, withTests, indexDefinition, arguments)
	c.Assert(result.Scope.Tests, qt.IsTrue)
	c.Assert(result.Locations, qt.HasLen, 1)
	c.Assert(result.Locations[0].URI, qt.Equals, watch.PathURI(filepath.Join(root, "fixture.go")))
	production := callIndexedTool(t, ctx, withoutTests, indexDefinition, map[string]any{
		"uri": watch.PathURI(filepath.Join(root, "fixture.go")), "byteOffset": strings.Index(source, "Lookup"),
	})
	c.Assert(production.Scope.Tests, qt.IsFalse)
}

func TestIndexedMCPWorktreeIsolation(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	base := t.TempDir()
	root, child := filepath.Join(base, "main"), filepath.Join(base, "child")
	const source = "package fixture\n\nfunc Lookup() {}\nfunc Use() { Lookup() }\n"
	const changed = "package fixture\n\n// Child has a different definition position.\nfunc Lookup() {}\nfunc Use() { Lookup() }\n"
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/indexfixture\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "fixture.go"), []byte(source), 0o600), qt.IsNil)
	gitRun(t, ctx, root, "init", "-q")
	gitRun(t, ctx, root, "add", ".")
	gitRun(t, ctx, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "fixture")
	gitRun(t, ctx, root, "worktree", "add", "-q", "--detach", child)
	c.Assert(os.WriteFile(filepath.Join(child, "fixture.go"), []byte(changed), 0o600), qt.IsNil)

	s, factory, runtimeDir := serveIndexedFixture(t, ctx)
	registration := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "git",
		Profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}},
	}})
	c.Assert(registration.Error, qt.IsNil)
	main, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	other, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: child, Indexed: true})
	tools, err := main.ListTools(ctx, &mcp.ListToolsParams{})
	c.Assert(err, qt.IsNil)
	c.Assert(tools.Tools, qt.HasLen, 3)
	c.Assert(tools.Tools[0].Name, qt.Equals, indexDefinition)
	c.Assert(tools.Tools[0].Description, qt.Contains, "Use goplsd_index_batch")
	c.Assert(tools.Tools[1].Name, qt.Equals, indexReferences)
	c.Assert(tools.Tools[1].Description, qt.Contains, "Use goplsd_index_batch")
	c.Assert(tools.Tools[2].Name, qt.Equals, indexBatch)
	c.Assert(tools.Tools[2].Description, qt.Equals, indexedBatchHelp)
	c.Assert((&indexedClient{}).InitializeResult().Instructions, qt.Equals, indexedInstructions)

	mainURI, childURI := watch.PathURI(filepath.Join(root, "fixture.go")), watch.PathURI(filepath.Join(child, "fixture.go"))
	mainFile, err := filepath.EvalSymlinks(filepath.Join(root, "fixture.go"))
	c.Assert(err, qt.IsNil)
	childFile, err := filepath.EvalSymlinks(filepath.Join(child, "fixture.go"))
	c.Assert(err, qt.IsNil)
	for _, test := range []struct {
		client      *mcp.ClientSession
		uri         string
		file        string
		source      string
		declaration int
	}{{main, mainURI, mainFile, source, 2}, {other, childURI, childFile, changed, 3}, {main, mainURI, mainFile, source, 2}} {
		offset := strings.LastIndex(test.source, "Lookup")
		arguments := map[string]any{"uri": test.uri, "byteOffset": offset}
		result := callIndexedTool(t, ctx, test.client, indexDefinition, arguments)
		c.Assert(result.Locations, qt.HasLen, 1)
		c.Assert(result.Locations[0].URI, qt.Equals, watch.PathURI(test.file))
		c.Assert(result.Locations[0].Range.Start, qt.Equals, indexPoint{Line: test.declaration, Character: 5})
		definition := result.Locations
		arguments["includeDeclaration"] = false
		result = callIndexedTool(t, ctx, test.client, indexReferences, arguments)
		c.Assert(result.Locations, qt.HasLen, 1)
		c.Assert(result.Locations[0].URI, qt.Equals, watch.PathURI(test.file))
		c.Assert(result.Locations[0].Range.Start.Line, qt.Equals, test.declaration+1)
		batch := callIndexedBatch(t, ctx, test.client,
			map[string]any{"operation": "references", "uri": test.uri, "byteOffset": offset, "includeDeclaration": false},
			map[string]any{"operation": "definition", "uri": test.uri, "byteOffset": offset})
		c.Assert(batch, qt.DeepEquals, [][]indexLocation{result.Locations, definition})
	}
	foreign, err := main.CallTool(ctx, &mcp.CallToolParams{Name: indexBatch, Arguments: map[string]any{"queries": []map[string]any{
		{"operation": "definition", "uri": mainURI, "byteOffset": strings.LastIndex(source, "Lookup")},
		{"operation": "references", "uri": childURI, "byteOffset": strings.LastIndex(changed, "Lookup")},
	}}})
	c.Assert(err, qt.IsNil)
	c.Assert(foreign.IsError, qt.IsTrue)
	c.Assert(foreign.StructuredContent, qt.IsNil)
	_, mainVersion := callIndexedBatchVersion(t, ctx, main, "", map[string]any{
		"operation": "definition", "uri": watch.PathURI(mainFile), "byteOffset": strings.LastIndex(source, "Lookup"),
	})
	c.Assert(mainVersion.Snapshot, qt.Not(qt.Equals), "")
	childQuery := map[string]any{"operation": "definition", "uri": watch.PathURI(childFile), "byteOffset": strings.LastIndex(changed, "Lookup")}
	expectIndexedSnapshotFailure(t, ctx, other, mainVersion.Snapshot, contract.CodeStaleGeneration, childQuery)
	expectIndexedSnapshotFailure(t, ctx, other, "", contract.CodeInvalidConfiguration, childQuery)
	oldContexts := s.manager.Status().Contexts
	c.Assert(oldContexts, qt.HasLen, 2)
	epoch := oldContexts[0].Identity.BackendEpoch
	c.Assert(oldContexts[1].Identity.BackendEpoch, qt.Equals, epoch)
	mod := "module example.test/indexfixture\n\ngo 1.26.11\n\n// Keep package semantics unchanged.\n"
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte(mod), 0o600), qt.IsNil)
	mainArgs := map[string]any{"uri": mainURI, "byteOffset": strings.LastIndex(source, "Lookup")}
	stale, err := main.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: mainArgs})
	c.Assert(err, qt.IsNil)
	c.Assert(stale.IsError, qt.IsTrue)
	metadata, err := json.Marshal(stale.Meta[contract.ErrorMetadataKey])
	c.Assert(err, qt.IsNil)
	var failure contract.Failure
	c.Assert(json.Unmarshal(metadata, &failure), qt.IsNil)
	c.Assert(failure.Code, qt.Equals, contract.CodeStaleGeneration)
	reconnected, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	mainAnswer := callIndexedTool(t, ctx, reconnected, indexDefinition, mainArgs)
	childAnswer := callIndexedTool(t, ctx, other, indexDefinition,
		map[string]any{"uri": childURI, "byteOffset": strings.LastIndex(changed, "Lookup")})
	c.Assert(mainAnswer.Locations, qt.HasLen, 1)
	c.Assert(childAnswer.Locations, qt.HasLen, 1)
	c.Assert(mainAnswer.Locations[0].URI, qt.Equals, watch.PathURI(mainFile))
	c.Assert(mainAnswer.Locations[0].Range.Start.Line, qt.Equals, 2)
	c.Assert(childAnswer.Locations[0].URI, qt.Equals, watch.PathURI(childFile))
	c.Assert(childAnswer.Locations[0].Range.Start.Line, qt.Equals, 3)
	contexts := s.manager.Status().Contexts
	c.Assert(contexts, qt.HasLen, 2)
	for _, item := range contexts {
		c.Assert(item.Identity.BackendEpoch, qt.Equals, epoch)
	}
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

func TestIndexedMCPMethodsAndFields(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	const source = `package fixture

type Reader interface {
	Read() int
}

type Item struct {
	Value int
}

func (item Item) Read() int { return item.Value }

type Other struct{}
func (Other) Read() int { return 0 }

type Wrapper struct{ Item }

type Box[T any] struct{ Value T }
func (box Box[T]) Get() T { return box.Value }

func use(reader Reader, item Item, other Other, wrapper Wrapper) {
	_ = reader.Read()
	_ = item.Read()
	_ = other.Read()
	_ = wrapper.Value
	_ = wrapper.Item
	_ = Item{Value: 1}
	box := Box[int]{Value: 1}
	_ = box.Get()
}
`
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/methods\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	name := filepath.Join(root, "fixture.go")
	c.Assert(os.WriteFile(name, []byte(source), 0o600), qt.IsNil)
	s, factory, runtimeDir := serveIndexedFixture(t, ctx)
	registration := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}},
	}})
	c.Assert(registration.Error, qt.IsNil)
	client, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	uri := watch.PathURI(name)
	arguments := func(anchor, token string) map[string]any {
		t.Helper()
		at := strings.Index(source, anchor)
		c.Assert(at, qt.Not(qt.Equals), -1)
		return map[string]any{"uri": uri, "byteOffset": at + strings.Index(anchor, token)}
	}
	line := func(anchor string) int {
		t.Helper()
		at := strings.Index(source, anchor)
		c.Assert(at, qt.Not(qt.Equals), -1)
		return strings.Count(source[:at], "\n")
	}
	check := func(args map[string]any, definitionLine, referenceCount int) {
		t.Helper()
		definition := callIndexedTool(t, ctx, client, indexDefinition, args)
		c.Assert(definition.Locations, qt.HasLen, 1)
		c.Assert(definition.Locations[0].Range.Start.Line, qt.Equals, definitionLine)
		references := callIndexedTool(t, ctx, client, indexReferences, args)
		c.Assert(references.Locations, qt.HasLen, referenceCount)
		batch := callIndexedBatch(t, ctx, client,
			map[string]any{"operation": "definition", "uri": args["uri"], "byteOffset": args["byteOffset"]},
			map[string]any{"operation": "references", "uri": args["uri"], "byteOffset": args["byteOffset"]})
		c.Assert(batch, qt.DeepEquals, [][]indexLocation{definition.Locations, references.Locations})
	}

	check(arguments("reader.Read()", "Read"), line("Read() int"), 4)
	check(arguments("item.Read()", "Read"), line("func (item Item) Read"), 3)
	check(arguments("wrapper.Value", "Value"), line("Value int"), 4)
	check(arguments("Item{Value", "Value"), line("Value int"), 4)
	check(arguments("wrapper.Item", "Item"), line("type Wrapper"), 2)
	embedded := arguments("struct{ Item }", "Item")
	c.Assert(callIndexedTool(t, ctx, client, indexDefinition, embedded).Locations[0].Range.Start.Line,
		qt.Equals, line("type Item struct"))

	generic := arguments("box.Get()", "Get")
	c.Assert(callIndexedTool(t, ctx, client, indexDefinition, generic).Locations[0].Range.Start.Line,
		qt.Equals, line("func (box Box[T]) Get"))
	c.Assert(callIndexedTool(t, ctx, client, indexReferences, generic).Locations, qt.HasLen, 2)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

func TestIndexedBatchBoundsWorkAndRetainedResults(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	source := filepath.Join(root, "source.go")
	c.Assert(os.WriteFile(source, []byte("package fixture\n"), 0o600), qt.IsNil)
	inputs := scannedInputs(t, root)
	session := &indexedSession{root: root, pool: &indexPool{maxBytes: 1 << 20, maxResultBytes: 24}}
	query := map[string]any{"operation": "references", "uri": watch.PathURI(source), "byteOffset": 0}
	lookups := 0
	lookup := func(context.Context, semanticindex.Query, bool) (semanticindex.Result, error) {
		lookups++
		return semanticindex.Result{}, nil
	}
	expectFailure := func(queries []map[string]any, code contract.Code) {
		t.Helper()
		result, err := session.lookupIndexedTool(t.Context(), contract.Identity{}, inputs, &mcp.CallToolParams{
			Name: indexBatch, Arguments: map[string]any{"queries": queries},
		}, lookup)
		c.Assert(result, qt.IsNil)
		failure, ok := errors.AsType[*contract.Error](err)
		c.Assert(ok, qt.IsTrue)
		c.Assert(failure.Data().Code, qt.Equals, code)
	}
	expectFailure(make([]map[string]any, maxIndexBatchQueries+1), contract.CodeInvalidConfiguration)
	c.Assert(lookups, qt.Equals, 0)
	expectFailure([]map[string]any{query, query, query}, contract.CodeResourceExhausted)
	c.Assert(lookups, qt.Equals, 2)
}

func TestIndexedMCPPinsDependenciesUntilBuildConfigurationChanges(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	moduleCache := t.TempDir()
	const source = `package fixture
import (
	"strings"
	"example.test/dependency"
)
func Lookup(value int) {}
func Use() { Lookup(dependency.Value); _ = strings.Builder{} }
`
	c.Assert(os.WriteFile(filepath.Join(root, "fixture.go"), []byte(source), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/indexfixture\n\ngo 1.26.11\n\nrequire example.test/dependency v1.0.0\n"), 0o600), qt.IsNil)
	dependency := installIndexedDependency(t, ctx, root, moduleCache)
	testFile := filepath.Join(filepath.Dir(dependency), "dependency_test.go")
	const testHeader = "package dependency\n\nfunc testHelper() {\n"
	c.Assert(os.WriteFile(testFile, []byte(testHeader+strings.Repeat("// test body\n", 800)+"}\n"), 0o600), qt.IsNil)
	s, factory, runtimeDir := serveIndexedFixture(t, ctx)
	registration := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {
			GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", Env: map[string]string{"GOMODCACHE": moduleCache},
		}},
	}})
	c.Assert(registration.Error, qt.IsNil)
	client, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	arguments := map[string]any{"uri": watch.PathURI(filepath.Join(root, "fixture.go")), "byteOffset": strings.LastIndex(source, "Lookup")}
	before := callIndexedTool(t, ctx, client, indexDefinition, arguments)
	c.Assert(before.Locations, qt.HasLen, 1)
	c.Assert(before.Locations[0].Range.Start.Line, qt.Equals, 5)
	status := s.manager.Status()
	c.Assert(status.Contexts, qt.HasLen, 1)
	prior := status.Contexts[0].Identity

	// External module and SDK state is pinned for the context. Warm requests do
	// not poll it, even if a module-cache file changes underneath the process.
	c.Assert(os.WriteFile(testFile, []byte(testHeader+"// Changed body.\n}\n"), 0o600), qt.IsNil)
	tagPath := filepath.Join(filepath.Dir(dependency), "tagged.go")
	c.Assert(os.Chmod(tagPath, 0o600), qt.IsNil)
	tagInfo, err := os.Stat(tagPath)
	c.Assert(err, qt.IsNil)
	active := strings.Replace(indexedDependencyTagged, "freebsd", "linux  ", 1)
	c.Assert(int64(len(active)), qt.Equals, tagInfo.Size())
	c.Assert(os.WriteFile(tagPath, []byte(active), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(tagPath, tagInfo.ModTime(), tagInfo.ModTime()), qt.IsNil)
	info, err := os.Stat(dependency)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(dependency, []byte(strings.Replace(indexedDependencySource, "= 0", "= 1", 1)), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(dependency, info.ModTime(), info.ModTime()), qt.IsNil)
	c.Assert(callIndexedTool(t, ctx, client, indexDefinition, arguments), qt.DeepEquals, before)
	status = s.manager.Status()
	c.Assert(status.Contexts[0].Identity, qt.Equals, prior)

	// A local source edit is still observed and reconciled without consulting
	// the pinned dependency tree.
	local := strings.Replace(source, "func Use() {", "func Use() {\n", 1)
	c.Assert(os.WriteFile(filepath.Join(root, "fixture.go"), []byte(local), 0o600), qt.IsNil)
	localArguments := map[string]any{"uri": watch.PathURI(filepath.Join(root, "fixture.go")), "byteOffset": strings.LastIndex(local, "Lookup")}
	c.Assert(callIndexedTool(t, ctx, client, indexDefinition, localArguments), qt.DeepEquals, before)
	status = s.manager.Status()
	c.Assert(status.Contexts[0].Identity.Generation > prior.Generation, qt.IsTrue)

	// Build declarations are part of every checkout proof. Their change makes
	// the old context stale; resolving its successor rechecks SDK/dependencies.
	goMod := filepath.Join(root, "go.mod")
	declaration, err := os.ReadFile(goMod)
	c.Assert(err, qt.IsNil)
	// #nosec G703 -- goMod is inside the owned temporary fixture.
	c.Assert(os.WriteFile(goMod, append(declaration, []byte("\n// force dependency re-resolution\n")...), 0o600), qt.IsNil)
	failed, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: arguments})
	c.Assert(err, qt.IsNil)
	c.Assert(failed.IsError, qt.IsTrue)
	c.Assert(failed.StructuredContent, qt.IsNil)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

func serveIndexedFixture(t *testing.T, ctx context.Context) (*Service, *coldFactory, string) {
	t.Helper()
	s, factory := testService(t)
	return s, factory, serveTestService(t, ctx, s)
}

// serveTestService serves s on a new private runtime directory until the
// test ends.
func serveTestService(t *testing.T, ctx context.Context, s *Service) string {
	t.Helper()
	c := qt.New(t)
	runtimeParent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	runtimeDir := filepath.Join(runtimeParent, "gd-"+rand.Text()[:12])
	_, err = os.Lstat(runtimeDir)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	c.Assert(localipc.Prepare(runtimeDir), qt.IsNil)
	t.Cleanup(func() { c.Check(testdir.Remove(runtimeDir), qt.IsNil) })
	s.config.RuntimeDir = runtimeDir
	serveCtx, stopServing := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- s.Serve(serveCtx) }()
	t.Cleanup(func() {
		stopServing()
		select {
		case err := <-served:
			c.Check(err, qt.IsNil)
		case <-time.After(5 * time.Second):
			t.Error("service did not stop")
		}
	})
	waitService(t, ctx, runtimeDir)
	return runtimeDir
}

const indexedDependencySource = "package dependency\nvar Value int = 0\n"
const indexedDependencyTagged = "//go:build freebsd\n\npackage dependency\n\nvar Value int = 1\n"

func installIndexedDependency(t *testing.T, ctx context.Context, root, moduleCache string) string {
	t.Helper()
	c := qt.New(t)
	const module = "example.test/dependency"
	const filename = "dependency.go"
	proxy := testmodule.Proxy(t, module, map[string]string{filename: indexedDependencySource, "tagged.go": indexedDependencyTagged})
	// #nosec G204 -- The verified test Go SDK loads a fixture from a local proxy in an owned temporary directory.
	command := exec.CommandContext(ctx, testGo(t), "mod", "download", "-modcacherw", module)
	command.Dir = root
	command.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOWORK=off", "GOENV=off", "GOFLAGS=", "GOPROXY="+watch.PathURI(proxy), "GOSUMDB=off", "GONOPROXY=none", "GOMODCACHE="+moduleCache)
	output, err := command.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("go mod download: %s", output))
	path := filepath.Join(moduleCache, module+"@"+testmodule.Version, filename)
	c.Assert(os.Chmod(path, 0o600), qt.IsNil)
	return path
}

func callIndexedTool(t *testing.T, ctx context.Context, client *mcp.ClientSession, name string, arguments map[string]any) indexResult {
	t.Helper()
	return callIndexedToolInModules(t, ctx, client, name, arguments, 1)
}

func callIndexedToolInModules(t *testing.T, ctx context.Context, client *mcp.ClientSession, name string, arguments map[string]any, mainModules int) indexResult {
	t.Helper()
	result := readIndexedToolResult(t, ctx, client, name, arguments)
	c := qt.New(t)
	c.Assert(result.Scope.MainModules, qt.Equals, mainModules)
	c.Assert(result.Scope.GOOS, qt.Equals, "linux")
	c.Assert(result.Scope.GOARCH, qt.Equals, "amd64")
	return result
}

func readIndexedToolResult(t *testing.T, ctx context.Context, client *mcp.ClientSession, name string, arguments map[string]any) indexResult {
	t.Helper()
	c := qt.New(t)
	wire, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
	c.Assert(err, qt.IsNil)
	c.Assert(wire.IsError, qt.IsFalse, qt.Commentf("result: %+v", wire))
	payload, err := json.Marshal(wire.StructuredContent)
	c.Assert(err, qt.IsNil)
	var result indexResult
	c.Assert(json.Unmarshal(payload, &result), qt.IsNil)
	c.Assert(result.Engine, qt.Equals, "shared-index")
	c.Assert(result.Coverage, qt.Equals, "complete")
	c.Assert(result.Scope.SavedFiles, qt.IsTrue)
	c.Assert(result.Scope.CGOEnabled, qt.IsFalse)
	return result
}

func callIndexedBatch(t *testing.T, ctx context.Context, client *mcp.ClientSession, queries ...map[string]any) [][]indexLocation {
	t.Helper()
	locations, _ := callIndexedBatchVersion(t, ctx, client, "", queries...)
	return locations
}

func callIndexedBatchVersion(t *testing.T, ctx context.Context, client *mcp.ClientSession, snapshot string, queries ...map[string]any) ([][]indexLocation, manager.Metadata) {
	t.Helper()
	c := qt.New(t)
	args := map[string]any{"queries": queries}
	if snapshot != "" {
		args["snapshot"] = snapshot
	}
	wire, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexBatch, Arguments: args})
	c.Assert(err, qt.IsNil)
	return decodeIndexedBatch(t, wire, len(queries))
}

func decodeIndexedBatch(t *testing.T, wire *mcp.CallToolResult, count int) ([][]indexLocation, manager.Metadata) {
	t.Helper()
	c := qt.New(t)
	c.Assert(wire.IsError, qt.IsFalse, qt.Commentf("result: %+v", wire))
	payload, err := json.Marshal(wire.StructuredContent)
	c.Assert(err, qt.IsNil)
	var result struct {
		Engine, Coverage string
		Scope            indexScope
		Results          []struct{ Locations []indexLocation }
	}
	c.Assert(json.Unmarshal(payload, &result), qt.IsNil)
	c.Assert(result.Engine, qt.Equals, "shared-index")
	c.Assert(result.Coverage, qt.Equals, "complete")
	c.Assert(result.Scope.SavedFiles, qt.IsTrue)
	c.Assert(result.Scope.MainModules, qt.Equals, 1)
	c.Assert(result.Results, qt.HasLen, count)
	locations := make([][]indexLocation, len(result.Results))
	for i, item := range result.Results {
		locations[i] = item.Locations
	}
	encoded, err := json.Marshal(wire.GetMeta()[bridge.MetadataKey])
	c.Assert(err, qt.IsNil)
	var metadata manager.Metadata
	c.Assert(json.Unmarshal(encoded, &metadata), qt.IsNil)
	return locations, metadata
}

func expectIndexedSnapshotFailure(t *testing.T, ctx context.Context, client *mcp.ClientSession, snapshot string, code contract.Code, queries ...map[string]any) {
	t.Helper()
	c := qt.New(t)
	wire, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexBatch, Arguments: map[string]any{"queries": queries, "snapshot": snapshot}})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, wire, code)
}

func assertIndexedSnapshotFailure(t *testing.T, wire *mcp.CallToolResult, code contract.Code) {
	t.Helper()
	c := qt.New(t)
	c.Assert(wire.IsError, qt.IsTrue)
	c.Assert(wire.StructuredContent, qt.IsNil)
	encoded, err := json.Marshal(wire.GetMeta()[contract.ErrorMetadataKey])
	c.Assert(err, qt.IsNil)
	var failure contract.Failure
	c.Assert(json.Unmarshal(encoded, &failure), qt.IsNil)
	c.Assert(failure.Code, qt.Equals, code)
}
