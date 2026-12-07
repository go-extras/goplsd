package service

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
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

// A restart restores the workspace package from the SQLite store while the
// build cache no longer holds its dependency's export. The restored context
// keeps that dependency pinned, so a body edit still answers after the
// module on disk changes.
func TestIndexedMCPRestoredWorkspaceKeepsUncachedDependencyPinned(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	modules, cache := filepath.Join(base, "module-cache"), filepath.Join(base, "build-cache")
	c.Assert(os.MkdirAll(cache, 0o700), qt.IsNil)
	const dependency = "example.test/dependency"
	const original = "package fixture\n\nimport \"example.test/dependency\"\n\nfunc Read() int { return dependency.Value }\nvar Used = Read()\n"
	file := filepath.Join(root, "fixture.go")
	c.Assert(os.WriteFile(file, []byte(original), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/fixture\n\ngo 1.26.11\n\nrequire example.test/dependency v1.0.0\n"), 0o600), qt.IsNil)
	dependencyFile := installIndexedDependency(t, ctx, root, modules)
	warm := exec.CommandContext(ctx, testGo(t), "list", "-export", "-pgo=off", dependency) // #nosec G204 -- the test runs its own go with fixed arguments.
	warm.Dir = root
	warm.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOFLAGS=-mod=readonly", "GOWORK=off", "GOOS=linux", "GOARCH=amd64",
		"CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off", "GOCACHE="+cache, "GOMODCACHE="+modules)
	output, err := warm.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("warm go build cache: %s", output))

	dir := artifactStoreDir(t)
	start := func(t *testing.T) (*Service, *coldFactory, *mcp.ClientSession) {
		t.Helper()
		c := qt.New(t)
		persister, _ := openTestPersister(t, ctx, dir)
		s, factory := testServiceWith(t, base, persister)
		runtimeDir := serveTestService(t, ctx, s)
		registration := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
			Root: root, Discovery: "none", Profiles: map[string]project.Profile{
				"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", Env: map[string]string{"GOMODCACHE": modules, "GOCACHE": cache}},
			},
		}})
		c.Assert(registration.Error, qt.IsNil)
		client, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
		return s, factory, client
	}
	query := func(text string) map[string]any {
		return map[string]any{"uri": watch.PathURI(file), "byteOffset": strings.LastIndex(text, "Read")}
	}
	var want []indexLocation
	if !t.Run("warm compiler cache", func(t *testing.T) {
		c := qt.New(t)
		s, _, client := start(t)
		want = callIndexedTool(t, ctx, client, indexDefinition, query(original)).Locations
		c.Assert(want, qt.HasLen, 1)
		for {
			index := indexStatus(t, s)
			if index.ArtifactStore.Pending == 0 {
				c.Assert(index.CompilerExportLoads, qt.Equals, 1)
				c.Assert(index.TypeChecks, qt.Equals, 1)
				c.Assert(index.ArtifactStore.Saved, qt.Equals, int64(1))
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}) {
		return
	}

	// Remove only the graph from the SQLite store. A process restart will
	// restore the workspace fact payload while its compiler export is absent.
	databases, err := filepath.Glob(filepath.Join(dir, "artifacts-*.db"))
	c.Assert(err, qt.IsNil)
	c.Assert(databases, qt.HasLen, 1)
	db, err := sql.Open("sqlite", databases[0])
	c.Assert(err, qt.IsNil)
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	c.Assert(err, qt.IsNil)
	deleted, err := db.ExecContext(ctx, "DELETE FROM artifacts WHERE key LIKE 'package-graph:%'")
	c.Assert(err, qt.IsNil)
	deletedCount, err := deleted.RowsAffected()
	c.Assert(err, qt.IsNil)
	c.Assert(deletedCount, qt.Equals, int64(1))
	c.Assert(db.Close(), qt.IsNil)
	c.Assert(os.RemoveAll(cache), qt.IsNil)
	c.Assert(os.MkdirAll(cache, 0o700), qt.IsNil)

	t.Run("restore with uncached dependency", func(t *testing.T) {
		s, factory, client := start(t)
		check := qt.New(t)
		check.Assert(callIndexedTool(t, ctx, client, indexDefinition, query(original)).Locations, qt.DeepEquals, want)
		before := indexStatus(t, s)
		check.Assert(before.StoreHits, qt.Equals, 1)
		check.Assert(before.CompilerExportLoads, qt.Equals, 0)
		prior := s.manager.Status().Contexts[0].Identity
		check.Assert(os.WriteFile(dependencyFile, []byte("package dependency\nvar Value = \"changed after attach\"\n"), 0o600), qt.IsNil)
		edited := strings.Replace(original, "return dependency.Value", "return 1 + dependency.Value", 1)
		check.Assert(os.WriteFile(file, []byte(edited), 0o600), qt.IsNil)
		check.Assert(callIndexedTool(t, ctx, client, indexDefinition, query(edited)).Locations, qt.DeepEquals, want)
		check.Assert(s.manager.Status().Contexts[0].Identity.Generation > prior.Generation, qt.IsTrue)
		check.Assert(factory.opens.Load(), qt.Equals, int32(0))
	})
}
