package cli_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/artifactstore"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/ownerfs"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestNativeCLIArtifactStoreRollsBackAcrossBuilds(t *testing.T) {
	older := os.Getenv("GOPLSD_TEST_BINARY")
	newer := os.Getenv("GOPLSD_TEST_UPGRADE_BINARY")
	backend := os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	if older == "" || newer == "" || backend == "" {
		t.Skip("two packaged daemon builds and the private backend are required")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	goPath, err := exec.LookPath("go")
	c.Assert(err, qt.IsNil)
	parent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	runtimeDir := filepath.Join(parent, "gds-"+rand.Text()[:10])
	c.Assert(localipc.Prepare(runtimeDir), qt.IsNil)
	t.Cleanup(func() { c.Check(os.RemoveAll(runtimeDir), qt.IsNil) })
	base := t.TempDir()
	store := filepath.Join(base, "artifacts")
	c.Assert(ownerfs.Mkdir(store), qt.IsNil)
	root := filepath.Join(base, "workspace")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/cli-restart\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	const source = "package fixture\nfunc Lookup() int { return 1 }\nfunc Use() int { return Lookup() }\n"
	path := filepath.Join(root, "lookup.go")
	c.Assert(os.WriteFile(path, []byte(source), 0o600), qt.IsNil)
	canonical, err := project.CanonicalPath(path)
	c.Assert(err, qt.IsNil)
	uri := watch.PathURI(canonical)
	config := filepath.Join(base, "registry")
	registration := filepath.Join(base, "project.json")
	projectJSON, err := json.Marshal(project.Config{
		Root: root, Discovery: "none", DefaultProfile: "default",
		Profiles: map[string]project.Profile{
			"default": {GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, CGO: "0", GOWORK: "off"},
		},
	})
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(registration, projectJSON, 0o600), qt.IsNil)
	serveArgs := func(rundir, cfg string) []string {
		return []string{"serve", "--runtime-dir", rundir, "--config-dir", cfg, "--backend", backend,
			"--backend-manifest", backend + ".manifest.json", "--go", goPath, "--experimental-artifact-store", store}
	}
	phases := []struct {
		name, binary   string
		register, cold bool
		wantDatabases  int
	}{
		{name: "older-fill", binary: older, register: true, cold: true, wantDatabases: 1},
		{name: "upgrade", binary: newer, cold: true, wantDatabases: 2},
		{name: "rollback", binary: older, wantDatabases: 2},
		{name: "return-to-upgrade", binary: newer, wantDatabases: 2},
	}
	for _, phase := range phases {
		if !t.Run(phase.name, func(t *testing.T) {
			c := qt.New(t)
			binary := phase.binary
			invoke := func(args ...string) []byte {
				t.Helper()
				// #nosec G204 G702 -- The opted-in fixture uses the selected package and private runtime directory.
				cmd := exec.CommandContext(ctx, binary, append(args, "--runtime-dir", runtimeDir, "--json")...)
				cmd.WaitDelay = time.Second
				out, err := cmd.Output()
				c.Assert(err, qt.IsNil)
				return out
			}
			serveCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
			defer stop()
			// #nosec G204 G702 -- The opted-in fixture uses the selected package and private runtime directory.
			daemon := exec.CommandContext(serveCtx, binary, serveArgs(runtimeDir, config)...)
			var diagnostics strings.Builder
			daemon.Stderr = &diagnostics
			daemon.WaitDelay = 5 * time.Second
			c.Assert(daemon.Start(), qt.IsNil)
			done := make(chan struct{})
			var exit error
			go func() {
				exit = daemon.Wait()
				close(done)
			}()
			started := false
			defer func() {
				if started {
					cleanupCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
					defer cancel()
					// #nosec G204 G702 -- Shut down only this test's broker.
					shutdown := exec.CommandContext(cleanupCtx, binary, "shutdown", "--runtime-dir", runtimeDir)
					out, err := shutdown.CombinedOutput()
					c.Check(err, qt.IsNil, qt.Commentf("shutdown: %s", out))
				} else {
					stop()
				}
				select {
				case <-done:
					c.Check(exit, qt.IsNil, qt.Commentf("serve: %s", diagnostics.String()))
				case <-time.After(20 * time.Second):
					stop()
					<-done
					t.Error("artifact store fixture did not stop")
				}
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for !started {
				conn, err := service.Dial(ctx, runtimeDir)
				if err == nil {
					started = true
					c.Assert(conn.Close(), qt.IsNil)
					break
				}
				select {
				case <-done:
					t.Fatalf("serve failed: %v: %s", exit, diagnostics.String())
				case <-ctx.Done():
					t.Fatal("service startup expired")
				case <-ticker.C:
				}
			}
			if phase.register {
				invoke("project", "add", "--config", registration)
				other := filepath.Join(parent, "gds-"+rand.Text()[:10])
				c.Assert(localipc.Prepare(other), qt.IsNil)
				t.Cleanup(func() { c.Check(os.RemoveAll(other), qt.IsNil) })
				otherCtx, stopOther := context.WithTimeout(ctx, 10*time.Second)
				defer stopOther()
				// #nosec G204 G702 -- Start a contender in a separate owned runtime directory.
				cmd := exec.CommandContext(otherCtx, binary, serveArgs(other, filepath.Join(base, "contender"))...)
				cmd.WaitDelay = time.Second
				out, err := cmd.CombinedOutput()
				c.Assert(err, qt.IsNotNil)
				c.Assert(string(out), qt.Contains, artifactstore.ErrOwned.Error())
			}
			// #nosec G204 G702 -- The opted-in fixture uses the selected package and private runtime directory.
			cmd := exec.CommandContext(ctx, binary, "mcp", "--runtime-dir", runtimeDir, "--root", root, "--indexed")
			cmd.WaitDelay = time.Second
			client := mcp.NewClient(&mcp.Implementation{Name: "native-store-restart", Version: "1"}, nil)
			session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
			c.Assert(err, qt.IsNil)
			defer func() { c.Check(session.Close(), qt.IsNil) }()
			type point struct {
				Line      int `json:"line"`
				Character int `json:"character"`
			}
			type location struct {
				URI   string `json:"uri"`
				Range struct {
					Start point `json:"start"`
					End   point `json:"end"`
				} `json:"range"`
			}
			for _, query := range []struct {
				name   string
				starts map[point]point
			}{
				{"definition", map[point]point{{1, 5}: {1, 11}}},
				{"references", map[point]point{{1, 5}: {1, 11}, {2, 24}: {2, 30}}},
			} {
				args := map[string]any{"uri": uri, "byteOffset": strings.LastIndex(source, "Lookup")}
				if query.name == "references" {
					args["includeDeclaration"] = true
				}
				result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "goplsd_index_" + query.name, Arguments: args})
				c.Assert(err, qt.IsNil)
				c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%v", result.Content))
				payload, err := json.Marshal(result.StructuredContent)
				c.Assert(err, qt.IsNil)
				var answer struct {
					Locations []location `json:"locations"`
				}
				c.Assert(json.Unmarshal(payload, &answer), qt.IsNil)
				got := make(map[point]point)
				c.Assert(answer.Locations, qt.HasLen, len(query.starts))
				for _, entry := range answer.Locations {
					c.Assert(entry.URI, qt.Equals, uri)
					got[entry.Range.Start] = entry.Range.End
				}
				c.Assert(got, qt.DeepEquals, query.starts)
			}
			var status struct {
				Result service.Status `json:"result"`
			}
			for {
				c.Assert(json.Unmarshal(invoke("status"), &status), qt.IsNil)
				index := status.Result.Index
				c.Assert(index.ArtifactStoreUnavailable, qt.Equals, "")
				c.Assert(index.ArtifactStore, qt.IsNotNil)
				if index.ArtifactStore.Pending == 0 {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("artifact saves did not drain")
				case <-ticker.C:
				}
			}
			index := status.Result.Index
			c.Assert(index.StoreErrors, qt.Equals, 0)
			c.Assert(index.ArtifactStore.Failed, qt.Equals, int64(0))
			c.Assert(index.ArtifactStore.Dropped, qt.Equals, int64(0))
			if phase.cold {
				c.Assert(index.TypeChecks, qt.Equals, 1)
				c.Assert(index.StoreHits, qt.Equals, 0)
				c.Assert(index.ArtifactStore.Saved, qt.Equals, int64(1))
			} else {
				c.Assert(index.TypeChecks, qt.Equals, 0)
				c.Assert(index.StoreHits, qt.Equals, 1)
				c.Assert(index.StoreMisses, qt.Equals, 0)
				c.Assert(index.ArtifactStore.Saved, qt.Equals, int64(0))
			}
			t.Logf("phase=%s typeChecks=%d storeHits=%d storeMisses=%d storeErrors=%d saved=%d", phase.name, index.TypeChecks,
				index.StoreHits, index.StoreMisses, index.StoreErrors, index.ArtifactStore.Saved)
		}) {
			return
		}
		databases, err := filepath.Glob(filepath.Join(store, "artifacts-*.db"))
		c.Assert(err, qt.IsNil)
		c.Assert(databases, qt.HasLen, phase.wantDatabases)
	}
}
