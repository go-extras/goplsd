package service

import (
	"context"
	"maps"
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

// TestIndexedMCPLineDirectiveTargets requests directive targets through the
// indexed MCP service. Default results stay physical; opted-in results keep
// the same physical locations and add targets that match the go/token oracle.
func TestIndexedMCPLineDirectiveTargets(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(stop)
	base, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	root, child := filepath.Join(base, "main"), filepath.Join(base, "child")
	mainGen := lineDirectiveSource("", filepath.Join(child, "mapped", "plain.go"))
	writeLineDirectiveSources(t, root, mainGen)
	writeDirectiveTargets(t, root)
	gitRun(t, ctx, root, "init", "-q")
	gitRun(t, ctx, root, "add", ".")
	gitRun(t, ctx, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "fixture")
	gitRun(t, ctx, root, "worktree", "add", "-q", "--detach", child)
	childGen := lineDirectiveSource("\n//line child.tmpl:1\nvar childOnly = 1\n", filepath.Join(root, "mapped", "plain.go"))
	c.Assert(os.WriteFile(filepath.Join(child, "mapped", "gen.go"), []byte(childGen), 0o600), qt.IsNil)

	s, _, runtimeDir := serveIndexedFixture(t, ctx)
	registration := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "git",
		Profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}},
	}})
	c.Assert(registration.Error, qt.IsNil)
	mainIndex, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	childIndex, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: child, Indexed: true})

	check := func(checkout string, client *mcp.ClientSession) map[string]int {
		t.Helper()
		statuses := map[string]int{}
		for _, probe := range lineDirectiveProbes {
			arguments := indexedProbeArguments(t, checkout, probe)
			var queries []map[string]any
			var mappedSets [][]indexLocation
			for _, tool := range []string{indexDefinition, indexReferences} {
				physical := callIndexedTool(t, ctx, client, tool, arguments).Locations
				for _, location := range physical {
					c.Assert(location.LineDirective, qt.IsNil, qt.Commentf("%s: default result names a directive", probe.name))
				}
				mappedArguments := map[string]any{"lineDirectives": true}
				maps.Copy(mappedArguments, arguments)
				mapped := callIndexedTool(t, ctx, client, tool, mappedArguments).Locations
				c.Assert(mapped, qt.HasLen, len(physical))
				for i, location := range mapped {
					c.Assert(location.LineDirective, qt.DeepEquals, expectedLocationDirective(t, checkout, location),
						qt.Commentf("%s %s %s", probe.name, tool, location.URI))
					if location.LineDirective != nil {
						statuses[location.LineDirective.Status]++
					}
					location.LineDirective = nil
					c.Assert(location, qt.DeepEquals, physical[i], qt.Commentf("%s %s physical location", probe.name, tool))
				}
				operation := map[string]any{"operation": strings.TrimPrefix(tool, "goplsd_index_")}
				maps.Copy(operation, mappedArguments)
				queries = append(queries, operation)
				mappedSets = append(mappedSets, mapped)
			}
			// A batch shares one request's reads and returns the same targets.
			c.Assert(callIndexedBatch(t, ctx, client, queries...), qt.DeepEquals, mappedSets, qt.Commentf("%s batch", probe.name))
		}
		return statuses
	}
	statuses := check(root, mainIndex)
	for _, status := range []string{lineDirectiveMapped, lineDirectiveMissing, lineDirectiveNoFilename, lineDirectiveOutsideScope} {
		c.Assert(statuses[status] > 0, qt.IsTrue, qt.Commentf("%s not covered: %v", status, statuses))
	}
	// The sibling's target names this checkout and stays outside its scope.
	childStatuses := check(child, childIndex)
	c.Assert(childStatuses[lineDirectiveOutsideScope] > 0, qt.IsTrue, qt.Commentf("%v", childStatuses))

	// A frontend target edit must update directive mappings even when the Go inputs are unchanged.
	c.Assert(os.WriteFile(filepath.Join(root, "mapped", "utf.ts"), []byte("\U0001F600\U0001F600\U0001F600é"+strings.Repeat("-", 60)+"\n"), 0o600), qt.IsNil)
	check(root, mainIndex)
	// A directive edit rebuilds the package and moves the target.
	edited := strings.Replace(mainGen, "//line template.tmpl:40:1\n", "//line template.tmpl:12\n", 1)
	c.Assert(os.WriteFile(filepath.Join(root, "mapped", "gen.go"), []byte(edited), 0o600), qt.IsNil)
	check(root, mainIndex)
	probe := lineDirectiveProbes[3]
	c.Assert(probe.name, qt.Equals, "relative target declaration")
	arguments := indexedProbeArguments(t, root, probe)
	arguments["lineDirectives"] = true
	moved := callIndexedTool(t, ctx, mainIndex, indexDefinition, arguments).Locations
	c.Assert(moved, qt.HasLen, 1)
	c.Assert(moved[0].LineDirective, qt.DeepEquals, &indexLineDirective{Status: lineDirectiveMapped,
		URI:   watch.PathURI(filepath.Join(root, "mapped", "template.tmpl")),
		Range: &indexRange{Start: indexPoint{Line: 11}, End: indexPoint{Line: 11}}, Columns: "unknown"})
}
