package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

func readStatus(ctx context.Context, c *qt.C, s *Service, operation string) (Status, string) {
	c.Helper()
	response := s.Control(ctx, Request{Version: ProtocolVersion, Operation: operation})
	c.Assert(response.Error, qt.IsNil)
	status, ok := response.Result.(Status)
	c.Assert(ok, qt.IsTrue)
	data, err := json.Marshal(response)
	c.Assert(err, qt.IsNil)
	return status, string(data)
}

func TestStatusNamesWorktreesWithoutKeepingThemAlive(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	const source = "package fixture\nfunc Lookup() {}\nfunc Use() { Lookup() }\n"
	roots := []string{filepath.Join(base, "private-opened"), filepath.Join(base, "private-waiting")}
	for _, root := range roots {
		c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/status\n\ngo 1.27.5\n"), 0o600), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(root, "fixture.go"), []byte(source), 0o600), qt.IsNil)
	}
	s, factory, runtimeDir := serveIndexedFixture(t, ctx)
	for _, root := range roots {
		added := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
			Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}},
		}})
		c.Assert(added.Error, qt.IsNil)
	}
	before, _ := readStatus(ctx, c, s, "status")
	c.Assert(before.Projects, qt.HasLen, 2)
	c.Assert(before.Manager.Contexts, qt.HasLen, 0)
	c.Assert(before.Worktrees, qt.HasLen, 0)

	client, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: roots[0], Indexed: true})
	callIndexedTool(t, ctx, client, indexDefinition, map[string]any{"uri": watch.PathURI(filepath.Join(roots[0], "fixture.go")), "byteOffset": strings.LastIndex(source, "Lookup")})
	contexts := s.manager.Status().Contexts
	c.Assert(contexts, qt.HasLen, 1)
	id := contexts[0].ContextID
	s.mu.Lock()
	used := s.contexts[id].Used
	s.mu.Unlock()
	for range 5 {
		status, _ := readStatus(ctx, c, s, "status")
		c.Assert(status.Worktrees, qt.DeepEquals, []WorktreeStatus{{
			ContextID: id, ProjectID: contexts[0].ProjectID, Name: "private-opened", Root: roots[0], Profile: "default",
		}})
		c.Assert(status.Manager.Contexts, qt.HasLen, 1)
		c.Assert(status.Manager.Contexts[0].Requests, qt.Equals, contexts[0].Requests)
		c.Assert(status.Manager.Contexts[0].ClientIDs, qt.HasLen, 1)
		// Only the opened project has an outcome to report.
		c.Assert(status.Manager.Projects, qt.HasLen, 1)
		c.Assert(status.Manager.Projects[0].ProjectID, qt.Equals, contexts[0].ProjectID)
	}
	s.mu.Lock()
	open, usedNow := len(s.contexts), s.contexts[id].Used
	s.mu.Unlock()
	c.Assert(open, qt.Equals, 1)
	c.Assert(usedNow, qt.Equals, used)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))

	support, data := readStatus(ctx, c, s, "support")
	c.Assert(support.Worktrees, qt.HasLen, 0)
	c.Assert(data, qt.Not(qt.Contains), "private-")
}

func TestStatusSamplesTheServiceProcess(t *testing.T) {
	c := qt.New(t)
	s, _ := testService(t)
	status, _ := readStatus(t.Context(), c, s, "status")
	c.Assert(status.StartedAt.After(status.SampledAt), qt.IsFalse)
	c.Assert(time.Since(status.SampledAt) < time.Minute, qt.IsTrue)
	c.Assert(status.System.OS, qt.Equals, runtime.GOOS)
	c.Assert(status.Processes.Backends, qt.HasLen, 0)
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return
	}
	c.Assert(status.Processes.Daemon.MemoryBytes, qt.IsNotNil)
	c.Assert(status.Processes.Daemon.OpenFiles, qt.IsNotNil)
	c.Assert(status.Processes.Helpers, qt.IsNotNil)
}

func TestStatusRemembersAProjectThatCannotBeOpened(t *testing.T) {
	c := qt.New(t)
	s, factory := testService(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/blocked\n\ngo 1.27.5\n"), 0o600), qt.IsNil)
	added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {GOWORK: filepath.Join(root, "missing.work")}},
	}})
	c.Assert(added.Error, qt.IsNil)
	_, attachErr := s.Attach(t.Context(), bridge.Selection{Root: root}, "client")
	c.Assert(attachErr, qt.IsNotNil)
	status, _ := readStatus(t.Context(), c, s, "status")
	c.Assert(status.Manager.Contexts, qt.HasLen, 0)
	c.Assert(status.Manager.Projects, qt.HasLen, 1)
	c.Assert(status.Manager.Projects[0].ProjectID, qt.Equals, status.Projects[0].ID)
	c.Assert(status.Manager.Projects[0].AnalyzedAt.IsZero(), qt.IsTrue)
	c.Assert(status.Manager.Projects[0].LastFailure.Code, qt.Equals, failureData(attachErr).Code)

	// A canceled attach leaves the recorded reason alone.
	failedAt := status.Manager.Projects[0].FailedAt
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, attachErr = s.Attach(ctx, bridge.Selection{Root: root}, "client")
	c.Assert(attachErr, qt.IsNotNil)
	status, _ = readStatus(t.Context(), c, s, "status")
	c.Assert(status.Manager.Projects[0].FailedAt, qt.Equals, failedAt)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}
