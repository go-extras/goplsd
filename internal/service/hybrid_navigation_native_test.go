package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestNativeHybridCatalogMatchesBackend(t *testing.T) {
	runHybridCatalogMatchesBackend(t, editorFixtureSetup{})
}

func TestEngineHybridCatalogMatchesBackend(t *testing.T) {
	runHybridCatalogMatchesBackend(t, editorFixtureSetup{embedded: true, sharing: true})
}

func runHybridCatalogMatchesBackend(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	toolSettings := make(map[string]bool)
	for tool := range editguard.NativeAudit() {
		toolSettings[tool] = true
	}
	settings, err := json.Marshal(toolSettings)
	c.Assert(err, qt.IsNil)
	setup.profiles = map[string]project.Profile{
		"default": {GOWORK: "off"},
		"all":     {GOWORK: "off", Settings: map[string]json.RawMessage{"mcpTools": settings}},
	}
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), setup)
	for _, profile := range []string{"default", "all"} {
		selection := bridge.Selection{Root: f.root, Profile: profile}
		native, closeNative := selectedNativeClient(t, ctx, f.runtimeDir, selection)
		expected, err := native.ListTools(ctx, nil)
		closeNative()
		c.Assert(err, qt.IsNil)
		c.Assert(expected.NextCursor, qt.Equals, "")
		allowed := slices.DeleteFunc(expected.Tools, func(t *mcp.Tool) bool {
			_, err := editguard.Classify(t.Name)
			return err != nil
		})
		if profile == "all" {
			// go_vulncheck is refused, and only the embedded core has
			// go_call_hierarchy and go_symbol_source.
			missing := 3
			if setup.embedded {
				missing = 1
			}
			c.Assert(allowed, qt.HasLen, len(toolSettings)-missing)
		}
		if os.Getenv("GOPLSD_PRINT_HYBRID_CATALOG") == "1" {
			if profile == "all" {
				data, err := json.Marshal(allowed)
				c.Assert(err, qt.IsNil)
				t.Logf("GOPLSD_HYBRID_CATALOG_JSON=%s", data)
			}
			continue
		}
		selection.Hybrid = true
		hybrid, closeHybrid := selectedNativeClient(t, ctx, f.runtimeDir, selection)
		offered, err := hybrid.ListTools(ctx, nil)
		closeHybrid()
		c.Assert(err, qt.IsNil)
		advertisedNative := slices.DeleteFunc(offered.Tools, func(t *mcp.Tool) bool { return strings.HasPrefix(t.Name, "goplsd_") })
		c.Assert(advertisedNative, qt.DeepEquals, allowed, qt.Commentf("catalog for %s", profile))
	}
}

// A test-origin request must not open the native keeper of a test-free view.
func TestNativeHybridRefusesExcludedTestOriginBeforeBorrow(t *testing.T) {
	runHybridRefusesExcludedTestOriginBeforeBorrow(t, editorFixtureSetup{})
}

func TestEngineHybridRefusesExcludedTestOriginBeforeBorrow(t *testing.T) {
	runHybridRefusesExcludedTestOriginBeforeBorrow(t, editorFixtureSetup{embedded: true, sharing: true})
}

func runHybridRefusesExcludedTestOriginBeforeBorrow(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	setup.profiles = map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}}
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), setup)
	const source = "package fixture\nfunc testOnly() { BeforeSignal() }\n"
	path := filepath.Join(f.root, "source_test.go")
	c.Assert(os.WriteFile(path, []byte(source), 0o600), qt.IsNil)
	hybrid, closeHybrid := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Hybrid: true})
	defer closeHybrid()
	for _, tool := range []string{hybridDefinition, hybridReferences} {
		result, err := hybrid.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: map[string]any{
			"uri": watch.PathURI(path), "byteOffset": strings.Index(source, "BeforeSignal"),
		}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsTrue)
		payload, err := json.Marshal(result)
		c.Assert(err, qt.IsNil)
		c.Assert(string(payload), qt.Contains, string(contract.CodeIndexQuery))
		contexts := f.s.manager.Status().Contexts
		c.Assert(contexts, qt.HasLen, 1)
		c.Assert(contexts[0].Indexed, qt.IsTrue)
	}
}

func TestNativeSavedNavigationMatchesPinnedLSP(t *testing.T) {
	runSavedNavigationMatchesPinnedLSP(t, editorFixtureSetup{})
}

func TestEngineSavedNavigationMatchesPinnedLSP(t *testing.T) {
	runSavedNavigationMatchesPinnedLSP(t, editorFixtureSetup{embedded: true, sharing: true})
}

func runSavedNavigationMatchesPinnedLSP(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour
	setup.profiles = map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}}
	f := newEditorFixtureWith(t, ctx, limits, setup)
	const source = "package fixture\r\n\r\nfunc Marker() {}\r\nfunc Use() { /* 🌕 */ Marker() }\r\n"
	path := filepath.Join(f.root, "api.go")
	c.Assert(os.WriteFile(path, []byte(source), 0o600), qt.IsNil)
	c.Assert(f.s.Loaded(ctx, bridge.Selection{Root: f.root}), qt.IsFalse)
	binding, err := f.s.Attach(ctx, bridge.Selection{Root: f.root}, "saved-navigation")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() {
		c.Check(binding.Release(), qt.IsNil)
		c.Check(f.s.Loaded(context.WithoutCancel(ctx), bridge.Selection{Root: f.root}), qt.IsTrue) // without a client
	})
	checked, ok := binding.(*checkedBinding)
	c.Assert(ok, qt.IsTrue)
	lease := checked.lease
	id := lease.Metadata().Identity.ContextID
	for _, selection := range []bridge.Selection{{Root: f.root}, {ContextID: id}, {Root: f.root, ContextID: id}, {Root: f.root, Profile: "default"}} {
		c.Check(f.s.Loaded(ctx, selection), qt.IsTrue, qt.Commentf("%+v", selection))
	}
	for _, selection := range []bridge.Selection{{Root: filepath.Dir(f.root)}, {ContextID: "c-other"}, {Root: f.root, ContextID: "c-other"}, {Root: f.root, Profile: "other"}, {}} {
		c.Check(f.s.Loaded(ctx, selection), qt.IsFalse, qt.Commentf("%+v", selection))
	}
	c.Assert(checked.resolved.Profile.GOOS, qt.Equals, "linux")
	oracle, closeOracle := openDifferentialOracle(t, ctx, f, f.root)
	defer closeOracle()
	const anchor = "Marker() }"
	probe := differentialProbe{name: "UTF-16 saved navigation", file: "api.go", anchor: anchor, identifier: "Marker"}
	for _, references := range []bool{false, true} {
		locations, metadata, err := lease.NavigateSaved(ctx, manager.SavedNavigation{
			URI: watch.PathURI(path), ByteOffset: strings.Index(source, anchor), IncludeDeclaration: true, References: references,
		}, 0)
		c.Assert(err, qt.IsNil)
		c.Assert(metadata.Fresh, qt.IsTrue)
		c.Assert(metadata.Snapshot, qt.Equals, "")
		c.Assert(metadata.Identity, qt.Equals, lease.Metadata().Identity)
		_, release, err := lease.PinDelivery(ctx, metadata)
		c.Assert(err, qt.IsNil)
		release()
		var actual []indexLocation
		for _, location := range locations {
			actual = append(actual, indexLocation{URI: location.URI, Range: indexRange{
				Start: indexPoint{Line: location.Range.Start.Line, Character: location.Range.Start.Character},
				End:   indexPoint{Line: location.Range.End.Line, Character: location.Range.End.Character},
			}})
		}
		want := nativeProbeLocations(t, ctx, oracle, f.root, probe, references)
		sortIndexLocations(actual)
		sortIndexLocations(want)
		c.Assert(actual, qt.DeepEquals, want)
	}
	_, _, err = lease.NavigateSaved(ctx, manager.SavedNavigation{URI: watch.PathURI(filepath.Join(t.TempDir(), "outside.go")), ByteOffset: 0}, 0)
	failure, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodePermissionDenied)
}

func TestNativeHybridKeepsIndexAndBorrowsNativeOnDemand(t *testing.T) {
	runHybridKeepsIndexAndBorrowsOnDemand(t, editorFixtureSetup{}, "native-gopls")
}

// With the embedded engine, a query the index refuses is answered by an
// engine session, and the result names that engine.
func TestEngineHybridKeepsIndexAndBorrowsOnDemand(t *testing.T) {
	runHybridKeepsIndexAndBorrowsOnDemand(t, editorFixtureSetup{embedded: true, sharing: true}, "goplsd-engine")
}

func runHybridKeepsIndexAndBorrowsOnDemand(t *testing.T, setup editorFixtureSetup, fallback string) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour
	setup.profiles = map[string]project.Profile{
		"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"},
		"arm64": {GOOS: "linux", GOARCH: "arm64", CGO: "0", GOWORK: "off", Tags: []string{"enterprise"},
			BuildFlags: []string{"-tags=old"}, Env: map[string]string{"GOFLAGS": "-tags=ambient"}},
	}
	f := newEditorFixtureWith(t, ctx, limits, setup)
	const source = `package fixture

func Marker() {}
func Use() { /* 🌕 */ Marker() }

type readConstraint interface { ~int; Read() int }
func ReadValue[T readConstraint](value T) int { return value.Read() }
`
	path := filepath.Join(f.root, "api_linux.go")
	c.Assert(os.Remove(filepath.Join(f.root, "api.go")), qt.IsNil)
	c.Assert(os.WriteFile(path, []byte(source), 0o600), qt.IsNil)
	hybrid, closeHybrid := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Hybrid: true})
	defer closeHybrid()
	listed, err := hybrid.ListTools(ctx, nil)
	c.Assert(err, qt.IsNil)
	for _, name := range []string{hybridDefinition, hybridReferences, indexBatch, "go_diagnostics", "go_rename_symbol"} {
		c.Assert(slices.ContainsFunc(listed.Tools, func(t *mcp.Tool) bool { return t.Name == name }), qt.IsTrue, qt.Commentf("missing %s", name))
	}
	assertOnlyIndex := func() {
		if f.pool != nil {
			c.Assert(f.pool.Status(), qt.HasLen, 0)
		}
		contexts := f.s.manager.Status().Contexts
		c.Assert(contexts, qt.HasLen, 1)
		c.Assert(contexts[0].Indexed, qt.IsTrue)
	}
	assertOnlyIndex()
	argument := func(offset int) map[string]any {
		return map[string]any{"uri": watch.PathURI(path), "byteOffset": offset}
	}
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		result, err := hybrid.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s: %v", name, result.GetMeta()))
		return result
	}
	indexed := call(hybridDefinition, argument(strings.Index(source, "Marker() }")))
	c.Assert(navigationPayload(t, indexed).Engine, qt.Equals, "shared-index")
	indexProof, err := json.Marshal(indexed.GetMeta()[bridge.MetadataKey])
	c.Assert(err, qt.IsNil)
	var indexMetadata manager.Metadata
	c.Assert(json.Unmarshal(indexProof, &indexMetadata), qt.IsNil)
	c.Assert(indexMetadata.Snapshot, qt.Not(qt.Equals), "")
	invalid, err := hybrid.CallTool(ctx, &mcp.CallToolParams{Name: hybridDefinition, Arguments: argument(len(source) + 1)})
	c.Assert(err, qt.IsNil)
	c.Assert(invalid.IsError, qt.IsTrue)
	invalidText, err := json.Marshal(invalid)
	c.Assert(err, qt.IsNil)
	c.Assert(string(invalidText), qt.Contains, string(contract.CodeInvalidConfiguration))
	assertOnlyIndex()

	offset := strings.Index(source, "value.Read()") + len("value.")
	native := call(hybridReferences, argument(offset))
	navigation := navigationPayload(t, native)
	c.Assert(navigation.Engine, qt.Equals, fallback)
	proof, err := json.Marshal(native.GetMeta()[bridge.MetadataKey])
	c.Assert(err, qt.IsNil)
	var metadata manager.Metadata
	c.Assert(json.Unmarshal(proof, &metadata), qt.IsNil)
	c.Assert(metadata.Fresh, qt.IsTrue)
	c.Assert(metadata.Snapshot, qt.Equals, "")
	oracle, closeOracle := openDifferentialOracle(t, ctx, f, f.root)
	defer closeOracle()
	want := nativeProbeLocations(t, ctx, oracle, f.root, differentialProbe{
		name: "constraint fallback", file: "api_linux.go", anchor: "value.Read()", identifier: "Read",
	}, true)
	c.Assert(want, qt.Not(qt.HasLen), 0)
	sortIndexLocations(navigation.Locations)
	sortIndexLocations(want)
	c.Assert(navigation.Locations, qt.DeepEquals, want)
	physicalPath, err := project.CanonicalPath(path)
	c.Assert(err, qt.IsNil)
	batchArgs := map[string]any{"snapshot": indexMetadata.Snapshot, "queries": []map[string]any{
		{"operation": "definition", "uri": watch.PathURI(physicalPath), "byteOffset": strings.Index(source, "Marker() }")},
	}}
	historical := call(indexBatch, batchArgs)
	batch, ok := historical.StructuredContent.(map[string]any)
	c.Assert(ok, qt.IsTrue)
	c.Assert(batch["engine"], qt.Equals, "shared-index")
	batchArgs["queries"] = []map[string]any{{"operation": "references", "uri": watch.PathURI(physicalPath), "byteOffset": offset}}
	unsupportedBatch, err := hybrid.CallTool(ctx, &mcp.CallToolParams{Name: indexBatch, Arguments: batchArgs})
	c.Assert(err, qt.IsNil)
	c.Assert(unsupportedBatch.IsError, qt.IsTrue)
	unsupportedJSON, err := json.Marshal(unsupportedBatch)
	c.Assert(err, qt.IsNil)
	c.Assert(string(unsupportedJSON), qt.Contains, string(contract.CodeIndexQuery))

	c.Assert(os.WriteFile(filepath.Join(f.root, "variants_test.go"), []byte("package fixture\nfunc testOnly() {}\n"), 0o600), qt.IsNil)
	refused, err := hybrid.CallTool(ctx, &mcp.CallToolParams{Name: hybridReferences, Arguments: argument(offset)})
	c.Assert(err, qt.IsNil)
	c.Assert(refused.IsError, qt.IsTrue)
	refusalJSON, err := json.Marshal(refused)
	c.Assert(err, qt.IsNil)
	c.Assert(string(refusalJSON), qt.Contains, string(contract.CodeIndexQuery))

	call("go_search", map[string]any{"query": "Marker"})
	for _, state := range f.s.manager.Status().Contexts {
		if !state.Indexed {
			// The wire write completes asynchronously. Deadline-bounded polling
			// waits for the transport to release its own pin and borrowed lease.
			waitNoHybridLease(t, ctx, f.s, state.ContextID)
		}
	}
	arm, closeArm := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Profile: "arm64", Hybrid: true})
	defer closeArm()
	armList, err := arm.ListTools(ctx, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(slices.ContainsFunc(armList.Tools, func(t *mcp.Tool) bool { return t.Name == indexBatch }), qt.IsFalse)
	armResult, err := arm.CallTool(ctx, &mcp.CallToolParams{Name: hybridDefinition, Arguments: argument(strings.Index(source, "Marker() }"))})
	c.Assert(err, qt.IsNil)
	c.Assert(armResult.IsError, qt.IsFalse, qt.Commentf("%v", armResult.Content))
	armScope := navigationPayload(t, armResult).Scope
	c.Assert(armScope.GOOS, qt.Equals, "linux")
	c.Assert(armScope.GOARCH, qt.Equals, "arm64")
	c.Assert(armScope.BuildTags, qt.DeepEquals, []string{"enterprise"})
}

func TestNativeHybridIsolatesDivergentWorktreesAndGuardsRename(t *testing.T) {
	runHybridIsolatesDivergentWorktreesAndGuardsRename(t, editorFixtureSetup{}, "native-gopls")
}

func TestEngineHybridIsolatesDivergentWorktreesAndGuardsRename(t *testing.T) {
	runHybridIsolatesDivergentWorktreesAndGuardsRename(t, editorFixtureSetup{embedded: true, sharing: true}, "goplsd-engine")
}

func runHybridIsolatesDivergentWorktreesAndGuardsRename(t *testing.T, setup editorFixtureSetup, fallback string) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour
	setup.profiles = map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", IndexTests: true}}
	f := newEditorFixtureWith(t, ctx, limits, setup)
	const source = `package fixture

type readConstraint interface { ~int; Read() int }
func ReadValue[T readConstraint](value T) int { return value.Read() }
`
	c.Assert(os.WriteFile(filepath.Join(f.root, "api.go"), []byte(source), 0o600), qt.IsNil)
	gitRun(t, ctx, f.root, "init", "-q")
	gitRun(t, ctx, f.root, "add", ".")
	gitRun(t, ctx, f.root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "fixture")
	child := filepath.Join(t.TempDir(), "child")
	gitRun(t, ctx, f.root, "worktree", "add", "--detach", "-q", child)
	childSource := strings.Replace(source, "type readConstraint", "// Distinct source positions.\n\ntype readConstraint", 1)
	c.Assert(os.WriteFile(filepath.Join(child, "api.go"), []byte(childSource), 0o600), qt.IsNil)
	registrations, err := f.s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(registrations, qt.HasLen, 1)
	registered := registrations[0]
	config := registered.Config
	config.Discovery = "git"
	_, err = f.s.registry.Update(ctx, registered.ID, registered.Revision, config)
	c.Assert(err, qt.IsNil)

	mainClient, closeMain := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Hybrid: true})
	defer closeMain()
	childClient, closeChild := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: child, Hybrid: true})
	defer closeChild()
	contexts := f.s.manager.Status().Contexts
	c.Assert(contexts, qt.HasLen, 2)
	c.Assert(slices.ContainsFunc(contexts, func(state manager.ContextStatus) bool { return !state.Indexed }), qt.IsFalse)
	probe := differentialProbe{name: "constraint fallback", file: "api.go", anchor: "value.Read()", identifier: "Read"}
	arguments := func(root, contents string) map[string]any {
		return map[string]any{"uri": watch.PathURI(filepath.Join(root, "api.go")),
			"byteOffset": strings.Index(contents, "value.Read()") + len("value.")}
	}
	read := func(client *mcp.ClientSession, root, contents string) []indexLocation {
		result, callErr := client.CallTool(ctx, &mcp.CallToolParams{Name: hybridReferences, Arguments: arguments(root, contents)})
		c.Assert(callErr, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%v", result.Content))
		payload := navigationPayload(t, result)
		c.Assert(payload.Engine, qt.Equals, fallback)
		oracle, closeOracle := openDifferentialOracle(t, ctx, f, root)
		defer closeOracle()
		want := nativeProbeLocations(t, ctx, oracle, root, probe, true)
		c.Assert(want, qt.Not(qt.HasLen), 0)
		sortIndexLocations(payload.Locations)
		sortIndexLocations(want)
		c.Assert(payload.Locations, qt.DeepEquals, want)
		return payload.Locations
	}
	mainLocations := read(mainClient, f.root, source)
	childLocations := read(childClient, child, childSource)
	c.Assert(mainLocations[0].URI, qt.Not(qt.Equals), childLocations[0].URI)
	c.Assert(mainLocations[0].Range.Start.Line, qt.Not(qt.Equals), childLocations[0].Range.Start.Line)
	foreign, err := mainClient.CallTool(ctx, &mcp.CallToolParams{Name: hybridReferences, Arguments: arguments(child, childSource)})
	c.Assert(err, qt.IsNil)
	c.Assert(foreign.IsError, qt.IsTrue)
	c.Assert(foreign.StructuredContent, qt.IsNil)

	path := filepath.Join(child, "api.go")
	c.Assert(nativeText(t, ctx, childClient, "go_diagnostics", map[string]any{"files": []string{path}}), qt.Contains, "No diagnostics")
	proposal, err := childClient.CallTool(ctx, &mcp.CallToolParams{Name: "go_rename_symbol",
		Arguments: map[string]any{"file": path, "symbol": "ReadValue", "new_name": "RenamedReadValue"}})
	c.Assert(err, qt.IsNil)
	c.Assert(proposal.IsError, qt.IsFalse, qt.Commentf("%v", proposal.Content))
	c.Assert(contentText(proposal), qt.Contains, "RenamedReadValue")
	proof, err := json.Marshal(proposal.GetMeta()[bridge.MetadataKey])
	c.Assert(err, qt.IsNil)
	var metadata manager.Metadata
	c.Assert(json.Unmarshal(proof, &metadata), qt.IsNil)
	c.Assert(metadata.Proposal, qt.IsNotNil)
	c.Assert(metadata.Proposal.Preconditions, qt.HasLen, 1)
	// #nosec G304 -- path is inside the owned worktree fixture.
	saved, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	c.Assert(string(saved), qt.Equals, childSource)
}

func navigationPayload(t *testing.T, result *mcp.CallToolResult) hybridResult {
	t.Helper()
	c := qt.New(t)
	encoded, err := json.Marshal(result.StructuredContent)
	c.Assert(err, qt.IsNil)
	var navigation hybridResult
	c.Assert(json.Unmarshal(encoded, &navigation), qt.IsNil)
	return navigation
}

func waitNoHybridLease(t *testing.T, ctx context.Context, s *Service, id string) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		retained := slices.ContainsFunc(s.manager.Status().Contexts, func(state manager.ContextStatus) bool {
			return state.ContextID == id && !state.Indexed && state.Clients > 0
		})
		if !retained {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("native borrowed lease remained attached after response")
		case <-ticker.C:
		}
	}
}
