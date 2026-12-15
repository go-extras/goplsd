package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestIndexedMCPReusesRetainedGraphForBodyEdit(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	name := filepath.Join(root, "fixture.go")
	const source = "package fixture\nimport \"strings\"\nfunc A() { _ = strings.Builder{} }\nfunc Lookup() int { return 1 }\nfunc Use() int { return Lookup() }\n"
	c.Assert(os.WriteFile(name, []byte(source), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/body\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	s, _, runtimeDir := serveIndexedFixture(t, ctx)
	registered := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {
			GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off",
		}},
	}})
	c.Assert(registered.Error, qt.IsNil)
	resolved, err := s.resolve(ctx, bridge.Selection{Root: root, Indexed: true})
	c.Assert(err, qt.IsNil)
	if !resolved.HasDirectGoSDK() {
		t.Skipf("requires a direct Go SDK, resolved %s at %s", resolved.Profile.GoVersion, resolved.Profile.GoPath)
	}
	client, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	definition := func(text string) indexPoint {
		t.Helper()
		result := callIndexedTool(t, ctx, client, indexDefinition,
			map[string]any{"uri": watch.PathURI(name), "byteOffset": strings.LastIndex(text, "Lookup")})
		c.Assert(result.Locations, qt.HasLen, 1)
		return result.Locations[0].Range.Start
	}
	c.Assert(definition(source), qt.Equals, indexPoint{Line: 3, Character: 5})
	initial := s.index.status()
	if initial.ExternalHashedBytes == initial.ExternalBytes {
		t.Skip("requires qualified direct Go SDK with header evidence")
	}
	c.Assert(initial.RetainedGraphBytes > 0, qt.IsTrue, qt.Commentf("index status: %+v", initial))
	c.Assert(initial.RetainedExternalSets > 0, qt.IsTrue, qt.Commentf("index status: %+v", initial))
	c.Assert(initial.RetainedExternalFiles > 0, qt.IsTrue, qt.Commentf("index status: %+v", initial))
	c.Assert(initial.RetainedExternalBytes > 0, qt.IsTrue, qt.Commentf("index status: %+v", initial))
	contexts := s.manager.Status().Contexts
	c.Assert(contexts, qt.HasLen, 1)
	identity := contexts[0].Identity
	frontend := filepath.Join(root, "frontend")
	c.Assert(os.Mkdir(frontend, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(frontend, "view.ts"), []byte("export const n = 1"), 0o600), qt.IsNil)
	c.Assert(definition(source), qt.Equals, indexPoint{Line: 3, Character: 5})
	contexts = s.manager.Status().Contexts
	c.Assert(contexts, qt.HasLen, 1)
	c.Assert(contexts[0].Identity, qt.Equals, identity)

	changed := strings.Replace(source, "func A() { _", "func A() {\n _", 1)
	temporary := filepath.Join(root, "fixture.go.tmp")
	c.Assert(os.WriteFile(temporary, []byte(changed), 0o600), qt.IsNil)
	c.Assert(os.Rename(temporary, name), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(frontend, "view.ts"), []byte("export const n = 2"), 0o600), qt.IsNil)
	c.Assert(definition(changed), qt.Equals, indexPoint{Line: 4, Character: 5})
	reused := s.index.status()
	c.Assert(reused.MetadataJobs, qt.Equals, initial.MetadataJobs)
	c.Assert(reused.MetadataReuses, qt.Equals, initial.MetadataReuses+1)
	c.Assert(reused.SpeculativeReuses >= initial.SpeculativeReuses &&
		reused.SpeculativeReuses <= initial.SpeculativeReuses+1, qt.IsTrue,
		qt.Commentf("external observation may finish before checkout observation: before=%+v after=%+v", initial, reused))
	c.Assert(reused.ExternalInputBorrows-initial.ExternalInputBorrows, qt.Equals, reused.SpeculativeReuses-initial.SpeculativeReuses)
	c.Assert(reused.RetainedGraphBytes, qt.Equals, initial.RetainedGraphBytes)
	c.Assert(reused.RetainedExternalSets, qt.Equals, initial.RetainedExternalSets)
	c.Assert(reused.RetainedExternalFiles, qt.Equals, initial.RetainedExternalFiles)
	c.Assert(reused.RetainedExternalBytes, qt.Equals, initial.RetainedExternalBytes)

	changed = strings.ReplaceAll(changed, "strings", "bytes")
	changed = strings.ReplaceAll(changed, "Builder", "Buffer")
	c.Assert(os.WriteFile(name, []byte(changed), 0o600), qt.IsNil)
	c.Assert(definition(changed), qt.Equals, indexPoint{Line: 4, Character: 5})
	after := s.index.status()
	// The new import requires a graph to establish the outside scope,
	// then a confirming listing within that scope's observation.
	c.Assert(after.MetadataJobs, qt.Equals, reused.MetadataJobs+2)
	c.Assert(after.MetadataReuses, qt.Equals, reused.MetadataReuses)
	c.Assert(after.ExternalInputBorrows, qt.Equals, reused.ExternalInputBorrows)
	c.Assert(after.SpeculativeReuses, qt.Equals, reused.SpeculativeReuses)
}

// A type error leaves the last good generation behind. The repair and a comment
// above the imports do not change what Go loads, so neither lists packages.
func TestIndexedMCPReusesRetainedGraphAfterATypeError(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	name := filepath.Join(root, "fixture.go")
	const source = "package fixture\n\nimport \"strings\"\n\nfunc A() { _ = strings.Builder{} }\nfunc Lookup() int { return 1 }\nfunc Use() int { return Lookup() }\n"
	write := func(text string) { c.Assert(os.WriteFile(name, []byte(text), 0o600), qt.IsNil) }
	write(source)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/repair\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	s, _, runtimeDir := serveIndexedFixture(t, ctx)
	registered := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {
			GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off",
		}},
	}})
	c.Assert(registered.Error, qt.IsNil)
	selection := bridge.Selection{Root: root, Indexed: true}
	resolved, err := s.resolve(ctx, selection)
	c.Assert(err, qt.IsNil)
	if !resolved.HasDirectGoSDK() {
		t.Skipf("requires a direct Go SDK, resolved %s at %s", resolved.Profile.GoVersion, resolved.Profile.GoPath)
	}
	arguments := func(text string) map[string]any {
		return map[string]any{"uri": watch.PathURI(name), "byteOffset": strings.LastIndex(text, "Lookup")}
	}
	definition := func(client *mcp.ClientSession, text string) int {
		t.Helper()
		result := callIndexedTool(t, ctx, client, indexDefinition, arguments(text))
		c.Assert(result.Locations, qt.HasLen, 1)
		return result.Locations[0].Range.Start.Line
	}
	resident, _ := selectedNativeClient(t, ctx, runtimeDir, selection)
	c.Assert(definition(resident, source), qt.Equals, 5)
	initial := s.index.status()
	if initial.ExternalHashedBytes == initial.ExternalBytes {
		t.Skip("requires qualified direct Go SDK with header evidence")
	}

	broken := strings.Replace(source, "func A()", "var _ = undefinedName\nfunc A()", 1)
	write(broken)
	refused, err := resident.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: arguments(broken)})
	c.Assert(err, qt.IsNil)
	c.Assert(refused.IsError, qt.IsTrue)
	_, err = connectNativeClient(t, ctx, runtimeDir, selection)
	c.Assert(err, qt.ErrorMatches, ".*workspace loading failed.*")

	write(source)
	later, _ := selectedNativeClient(t, ctx, runtimeDir, selection)
	c.Assert(definition(later, source), qt.Equals, 5)
	c.Assert(definition(resident, source), qt.Equals, 5)
	repaired := s.index.status()
	c.Assert(repaired.MetadataJobs, qt.Equals, initial.MetadataJobs)
	c.Assert(repaired.MetadataReuses > initial.MetadataReuses, qt.IsTrue)

	moved := strings.Replace(source, "package fixture\n", "package fixture\n// A comment above the imports.\n", 1)
	write(moved)
	c.Assert(definition(later, moved), qt.Equals, 6)
	c.Assert(s.index.status().MetadataJobs, qt.Equals, initial.MetadataJobs)

	// A repair that also changes an import has another graph.
	write(broken)
	refused, err = later.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: arguments(broken)})
	c.Assert(err, qt.IsNil)
	c.Assert(refused.IsError, qt.IsTrue)
	other := strings.ReplaceAll(strings.ReplaceAll(source, "strings", "bytes"), "Builder", "Buffer")
	write(other)
	c.Assert(definition(later, other), qt.Equals, 5)
	c.Assert(s.index.status().MetadataJobs > initial.MetadataJobs, qt.IsTrue)
}

// Edits reuse the graph whatever the profile selects besides its root module.
func TestIndexedMCPReusesRetainedGraphForSelectedSources(t *testing.T) {
	const library = "package shared\n\nimport \"strings\"\n\nfunc before() { _ = strings.Builder{} }\n\nfunc Shared() int { before(); return 1 }\n"
	const caller = "package use\n\nimport \"example.test/shared\"\n\nfunc Use() int { return shared.Shared() }\n"
	nested := map[string]string{
		"go.mod":        "module example.test/shared\n\ngo 1.26.11\n",
		"shared.go":     library,
		"nested/go.mod": "module example.test/shared/nested\n\ngo 1.26.11\n\nrequire example.test/shared v0.0.0\n\nreplace example.test/shared => ../\n",
		"nested/use.go": caller,
	}
	for _, test := range []struct {
		name    string
		files   map[string]string
		root    string
		filters []string
		profile project.Profile
		edited  string
	}{
		{
			name: "directory filters", edited: "shared/shared.go", filters: []string{"-skipped"},
			files: map[string]string{
				"go.mod": "module example.test\n\ngo 1.26.11\n", "shared/shared.go": library, "nested/use.go": caller,
				"skipped/skipped.go": "package skipped\n\nfunc broken( {\n",
			},
			profile: project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"},
		},
		{
			name: "other target", edited: "shared/shared.go",
			files: map[string]string{
				"go.mod": "module example.test\n\ngo 1.26.11\n", "shared/shared.go": library, "nested/use.go": caller,
			},
			profile: project.Profile{GOOS: "darwin", GOARCH: "arm64", CGO: "0", GOWORK: "off"},
		},
		{
			name: "replaced parent module", edited: "shared.go", files: nested, root: "nested",
			profile: project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"},
		},
		{
			name: "workspace module outside the root", edited: "shared.go", root: "nested",
			files: map[string]string{
				"go.work": "go 1.26.11\n\nuse (\n\t.\n\t./nested\n)\n", "go.mod": nested["go.mod"], "shared.go": library,
				"nested/go.mod": "module example.test/shared/nested\n\ngo 1.26.11\n", "nested/use.go": caller,
			},
			profile: project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			ctx, stop := context.WithTimeout(t.Context(), time.Minute)
			t.Cleanup(stop)
			base, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			write := func(name, text string) {
				t.Helper()
				path := filepath.Join(base, filepath.FromSlash(name))
				c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
				c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
			}
			for name, text := range test.files {
				write(name, text)
			}
			root := filepath.Join(base, test.root)
			s, _, runtimeDir := serveIndexedFixture(t, ctx)
			registered := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
				Root: root, Discovery: "none", DirectoryFilters: test.filters, Profiles: map[string]project.Profile{"default": test.profile},
			}})
			c.Assert(registered.Error, qt.IsNil)
			resolved, err := s.resolve(ctx, bridge.Selection{Root: root, Indexed: true})
			c.Assert(err, qt.IsNil)
			if !resolved.HasDirectGoSDK() {
				t.Skipf("requires a direct Go SDK, resolved %s at %s", resolved.Profile.GoVersion, resolved.Profile.GoPath)
			}
			client, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
			use := filepath.Join(base, "nested", "use.go")
			definition := func(text string) indexPoint {
				t.Helper()
				result := readIndexedToolResult(t, ctx, client, indexDefinition,
					map[string]any{"uri": watch.PathURI(use), "byteOffset": strings.LastIndex(text, "Shared")})
				c.Assert(result.Locations, qt.HasLen, 1)
				c.Assert(result.Locations[0].URI, qt.Equals, watch.PathURI(filepath.Join(base, filepath.FromSlash(test.edited))))
				return result.Locations[0].Range.Start
			}
			c.Assert(definition(caller), qt.Equals, indexPoint{Line: 6, Character: 5})
			initial := s.index.status()
			c.Assert(initial.RetainedGraphBytes > 0, qt.IsTrue, qt.Commentf("index status: %+v", initial))

			// A body edit moves the declaration and changes no API.
			changed := strings.Replace(library, "func before() { _", "func before() {\n\t_", 1)
			write(test.edited, changed)
			c.Assert(definition(caller), qt.Equals, indexPoint{Line: 7, Character: 5})
			body := s.index.status()
			c.Assert(body.MetadataJobs, qt.Equals, initial.MetadataJobs)
			c.Assert(body.MetadataReuses, qt.Equals, initial.MetadataReuses+1)
			c.Assert(body.TypeChecks, qt.Equals, initial.TypeChecks+1)

			// An API edit checks the importer too, still from the same graph.
			changed = strings.Replace(changed, "func Shared() int", "func Shared(...int) int", 1)
			write(test.edited, changed)
			c.Assert(definition(caller), qt.Equals, indexPoint{Line: 7, Character: 5})
			api := s.index.status()
			c.Assert(api.MetadataJobs, qt.Equals, body.MetadataJobs)
			c.Assert(api.MetadataReuses, qt.Equals, body.MetadataReuses+1)
			c.Assert(api.TypeChecks, qt.Equals, body.TypeChecks+2)
		})
	}
}
