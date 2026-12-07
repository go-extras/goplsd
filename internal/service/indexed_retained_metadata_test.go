package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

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

	changed := strings.Replace(source, "func A() { _", "func A() {\n _", 1)
	c.Assert(os.WriteFile(name, []byte(changed), 0o600), qt.IsNil)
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
