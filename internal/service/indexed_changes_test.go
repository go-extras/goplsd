package service

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

// This test sends no semantic query after the write until the observer itself
// has published a successor. Both checkouts contain the same module and symbol.
func TestIndexedCheckoutEventPublishesBeforeQuery(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("no native checkout observation on this platform")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	mainRoot, child := filepath.Join(base, "main"), filepath.Join(base, "branch")
	c.Assert(os.Mkdir(mainRoot, 0o700), qt.IsNil)
	const decl = "package fixture\nfunc Lookup() {}\n"
	const calls = "package fixture\nfunc First() { Lookup() }\nfunc Other() { First () }\n"
	c.Assert(os.WriteFile(filepath.Join(mainRoot, "go.mod"), []byte("module example.test/observed\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(mainRoot, "decl.go"), []byte(decl), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(mainRoot, "calls.go"), []byte(calls), 0o600), qt.IsNil)
	gitRun(t, ctx, mainRoot, "init", "-q")
	gitRun(t, ctx, mainRoot, "add", ".")
	gitRun(t, ctx, mainRoot, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "base")
	// This cache-sharing fixture requires byte-identical source and offsets.
	gitRun(t, ctx, mainRoot, "-c", "core.autocrlf=false", "worktree", "add", "-q", "--detach", child)
	service, _, endpoint := serveIndexedFixture(t, ctx)
	add := service.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: mainRoot, Discovery: "git",
		Profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}}}})
	c.Assert(add.Error, qt.IsNil)
	current, _ := selectedNativeClient(t, ctx, endpoint, bridge.Selection{Root: mainRoot, Indexed: true})
	other, _ := selectedNativeClient(t, ctx, endpoint, bridge.Selection{Root: child, Indexed: true})
	query := func(root string) map[string]any {
		return map[string]any{"operation": "references", "uri": watch.PathURI(filepath.Join(root, "decl.go")), "byteOffset": strings.Index(decl, "Lookup"), "includeDeclaration": false}
	}
	original, mainID := callIndexedBatchVersion(t, ctx, current, "", query(mainRoot))
	previous, id := callIndexedBatchVersion(t, ctx, other, "", query(child))
	c.Assert(original[0], qt.HasLen, 1)
	c.Assert(previous[0], qt.HasLen, 1)
	waitFor := func(pred func(manager.ContextStatus) bool) {
		t.Helper()
		timer := time.NewTicker(10 * time.Millisecond)
		defer timer.Stop()
		for {
			for _, v := range service.manager.Status().Contexts {
				if v.ContextID == id.Identity.ContextID && pred(v) {
					return
				}
			}
			select {
			case <-ctx.Done():
				t.Fatal("no observed checkout generation before any query")
			case <-timer.C:
			}
		}
	}
	waitFor(func(v manager.ContextStatus) bool { return v.WatchingCheckout })
	path := filepath.Join(child, "calls.go")
	info, err := os.Stat(path)
	c.Assert(err, qt.IsNil)
	modified := strings.Replace(calls, "First ()", "Lookup()", 1)
	c.Assert(modified, qt.HasLen, len(calls))
	tmp := filepath.Join(child, "replacement")
	c.Assert(os.WriteFile(tmp, []byte(modified), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(tmp, info.ModTime(), info.ModTime()), qt.IsNil)
	c.Assert(os.Rename(tmp, path), qt.IsNil)
	waitFor(func(v manager.ContextStatus) bool {
		return v.ObservedUpdates > 0 && v.Identity.Generation > id.Identity.Generation
	})
	now, after := callIndexedBatchVersion(t, ctx, other, "", query(child))
	c.Assert(after.Identity.BackendEpoch, qt.Equals, id.Identity.BackendEpoch)
	c.Assert(now[0], qt.HasLen, 2)
	c.Assert(now[0][0].URI, qt.Equals, watch.PathURI(path))
	c.Assert(now[0][1].URI, qt.Equals, watch.PathURI(path))
	c.Assert(now[0][0].Range.Start.Line, qt.Equals, 1)
	c.Assert(now[0][1].Range.Start.Line, qt.Equals, 2)
	unchanged, same := callIndexedBatchVersion(t, ctx, current, "", query(mainRoot))
	c.Assert(unchanged, qt.DeepEquals, original)
	c.Assert(same.Identity, qt.Equals, mainID.Identity)
}
