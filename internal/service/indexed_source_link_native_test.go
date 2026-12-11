package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

// The client module selects a test file of the tests module through a link.
// The index and the native route must agree with gopls about the link name.
func TestIndexedMCPSourceLinksMatchNative(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, differentialLimits(), editorFixtureSetup{profiles: sourceLinkProfiles()})
	for _, name := range []string{"go.mod", "api.go", "external.go"} {
		c.Assert(os.Remove(filepath.Join(f.root, name)), qt.IsNil)
	}
	writeSourceLinkFixture(t, f.root)
	client := filepath.Join(f.root, "client")
	link, target := filepath.Join(client, "example_test.go"), filepath.Join(f.root, "tests", "ex", "example_test.go")
	probes := []differentialProbe{
		{name: "declaration used through the link", file: "client.go", anchor: "func Read", identifier: "Read"},
		{name: "use in the linked file", file: "example_test.go", anchor: "client.Read()", identifier: "Read"},
		{name: "declaration in the linked file", file: "example_test.go", anchor: "func ExampleRead", identifier: "ExampleRead"},
	}

	indexed, closeIndexed := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: client, Indexed: true})
	defer closeIndexed()
	results := compareIndexedWithNative(t, ctx, f, indexed, client, probes)
	c.Assert(results[probes[0].name][1], qt.HasLen, 2)
	c.Assert(results[probes[0].name][1][1].URI, qt.Equals, watch.PathURI(canonicalResultPath(t, client, link)))
	c.Assert(os.WriteFile(target, []byte(strings.Replace(sourceLinkExample, "func ExampleRead", "// Edited.\nfunc ExampleRead", 1)), 0o600), qt.IsNil)
	compareIndexedWithNative(t, ctx, f, indexed, client, probes)
	sourceLink(t, "../tests/ex/sibling_test.go", link)
	results = compareIndexedWithNative(t, ctx, f, indexed, client, []differentialProbe{probes[0],
		{name: "declaration in the new target", file: "example_test.go", anchor: "var sibling", identifier: "sibling"}})
	c.Assert(results[probes[0].name][1][1].Range.Start.Line, qt.Equals, 6)
	sourceLink(t, "../tests/ex/example_test.go", link)

	// The native route reads the same file under the same name.
	binding, err := f.s.Attach(ctx, bridge.Selection{Root: client}, "source-link")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(binding.Release(), qt.IsNil) })
	checked, ok := binding.(*checkedBinding)
	c.Assert(ok, qt.IsTrue)
	lease := checked.lease
	oracle, closeOracle := openDifferentialOracle(t, ctx, f, client)
	defer closeOracle()
	for _, probe := range probes {
		query := savedProbe(t, client, probe)
		query.IncludeDeclaration = true
		for _, references := range []bool{false, true} {
			query.References = references
			locations, _, err := lease.NavigateSaved(ctx, query, 0)
			c.Assert(err, qt.IsNil, qt.Commentf("%s", probe.name))
			actual := make([]indexLocation, 0, len(locations))
			for _, location := range locations {
				actual = append(actual, indexLocation{URI: location.URI, Range: indexRange{
					Start: indexPoint{Line: location.Range.Start.Line, Character: location.Range.Start.Character},
					End:   indexPoint{Line: location.Range.End.Line, Character: location.Range.End.Character},
				}})
			}
			want := nativeProbeLocations(t, ctx, oracle, client, probe, references)
			sortIndexLocations(actual)
			sortIndexLocations(want)
			c.Assert(actual, qt.DeepEquals, want, qt.Commentf("%s", probe.name))
		}
	}
	for _, moved := range []struct {
		content string
		line    int
	}{{sourceLinkExample, 4}, {strings.Replace(sourceLinkExample, "func ExampleRead", "\n\nfunc ExampleRead", 1), 6}} {
		c.Assert(os.WriteFile(target, []byte(moved.content), 0o600), qt.IsNil)
		query := savedProbe(t, client, probes[1])
		query.References = true
		locations, _, err := lease.NavigateSaved(ctx, query, 0)
		c.Assert(err, qt.IsNil)
		c.Assert(locations, qt.HasLen, 1)
		c.Assert(locations[0].Range.Start.Line, qt.Equals, moved.line)
	}
	_, _, err = lease.NavigateSaved(ctx, manager.SavedNavigation{URI: watch.PathURI(target), ByteOffset: 0}, 0)
	c.Assert(codeIs(err, contract.CodePermissionDenied), qt.IsTrue, qt.Commentf("got %v", err))

	// Reading the linked file grants no authority to change it, also when a
	// rename of another symbol would reach it.
	native, closeNative := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: client})
	defer closeNative()
	c.Assert(nativeText(t, ctx, native, "go_diagnostics", map[string]any{"files": []string{link}}), qt.Contains, "No diagnostics")
	for _, rename := range []map[string]any{
		{"file": link, "symbol": "ExampleRead", "new_name": "ExampleRead_renamed"},
		{"file": target, "symbol": "ExampleRead", "new_name": "ExampleRead_renamed"},
		{"file": filepath.Join(client, "client.go"), "symbol": "Read", "new_name": "ReadValue"},
	} {
		refused, err := native.CallTool(ctx, &mcp.CallToolParams{Name: "go_rename_symbol", Arguments: rename})
		c.Assert(err, qt.IsNil)
		c.Assert(refused.IsError, qt.IsTrue, qt.Commentf("%v: %s", rename, contentText(refused)))
		encoded, err := json.Marshal(refused.GetMeta()[contract.ErrorMetadataKey])
		c.Assert(err, qt.IsNil)
		c.Assert(string(encoded), qt.Contains, string(contract.CodePermissionDenied), qt.Commentf("%v", rename))
	}
}

func savedProbe(t *testing.T, root string, probe differentialProbe) manager.SavedNavigation {
	t.Helper()
	c := qt.New(t)
	path := filepath.Join(root, filepath.FromSlash(probe.file))
	// #nosec G304 -- path is a static probe inside this test's owned temporary repository.
	text, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	return manager.SavedNavigation{URI: watch.PathURI(path), ByteOffset: differentialOffset(t, string(text), probe)}
}
