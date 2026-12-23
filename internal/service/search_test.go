package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestSearchRejectsUnscopedAndEffectfulRequests(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, factory := testService(t)
	for _, params := range []bridge.SearchParams{
		{Operation: bridge.SearchOperation, Query: "Marker"},
		{Operation: bridge.SearchOperation, ContextIDs: []string{"one", "one"}, Query: "Marker"},
		{Operation: bridge.SearchOperation, ContextIDs: []string{"../outside"}, Query: "Marker"},
		{Operation: "go_rename_symbol", ContextIDs: []string{"one"}, Query: "Marker"},
	} {
		_, err := s.Search(t.Context(), params, "test")
		c.Assert(err, qt.IsNotNil)
	}
	result, err := s.Search(t.Context(), bridge.SearchParams{Operation: bridge.SearchOperation, ContextIDs: []string{"unknown"}, Query: "Marker"}, "test")
	c.Assert(err, qt.IsNil)
	c.Assert(result.Complete, qt.IsFalse)
	c.Assert(result.Contexts, qt.HasLen, 1)
	c.Assert(result.Contexts[0].State, qt.Equals, "failed")
	c.Assert(result.Contexts[0].Failure.Code, qt.Equals, contract.CodeUnknownContext)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

func TestSearchReportsSkippedAndPendingContexts(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, factory := testService(t)
	root := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/searchbudget\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: root, Discovery: "none"}})
	c.Assert(added.Error, qt.IsNil)
	choices, err := s.Choices(t.Context(), "")
	c.Assert(err, qt.IsNil)
	c.Assert(choices, qt.HasLen, 1)
	params := bridge.SearchParams{Operation: bridge.SearchOperation, ContextIDs: []string{choices[0].ContextID}, Query: "Marker"}
	for range cap(s.searchSlots) {
		s.searchSlots <- struct{}{}
	}
	skipped, err := s.Search(t.Context(), params, "test")
	c.Assert(err, qt.IsNil)
	c.Assert(skipped.Complete, qt.IsFalse)
	c.Assert(skipped.Contexts[0].State, qt.Equals, "skipped")
	c.Assert(skipped.Contexts[0].Failure.Code, qt.Equals, contract.CodeOverloaded)
	for range cap(s.searchSlots) {
		<-s.searchSlots
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	pending, err := s.Search(ctx, params, "test")
	c.Assert(err, qt.IsNil)
	c.Assert(pending.Complete, qt.IsFalse)
	c.Assert(pending.Contexts[0].State, qt.Equals, "pending")
	c.Assert(pending.Contexts[0].Failure.Code, qt.Equals, contract.CodeCancelled)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

type slowSearchCloseFactory struct {
	closing chan struct{}
	unblock chan struct{}
}

func (f *slowSearchCloseFactory) Open(_ context.Context, spec manager.Spec, generation uint64, _ *watch.Set) (manager.Session, error) {
	return &slowSearchCloseSession{
		identity: contract.Identity{ContextID: spec.ContextID, Generation: generation, BackendEpoch: 1},
		done:     make(chan struct{}),
		client:   &slowSearchCloseClient{closing: f.closing, unblock: f.unblock},
	}, nil
}

type slowSearchCloseSession struct {
	closeErrorSession
	client *slowSearchCloseClient
}

func (s *slowSearchCloseSession) Connect(context.Context) (manager.Client, error) {
	return s.client, nil
}

func (s *slowSearchCloseSession) Close(context.Context) error {
	s.once.Do(func() { close(s.done) })
	return nil
}

type slowSearchCloseClient struct {
	closeErrorClient
	closing chan struct{}
	unblock chan struct{}
}

func (*slowSearchCloseClient) CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "Marker"}}}, nil
}

func (c *slowSearchCloseClient) Close() error {
	close(c.closing)
	<-c.unblock
	return errors.New("fixture native close failure")
}

func TestSearchPublishesPartialReportDuringSlowBindingCleanup(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	factory := &slowSearchCloseFactory{closing: make(chan struct{}), unblock: make(chan struct{})}
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(factory.unblock) }) }
	root := t.TempDir()
	s, err := New(Config{
		RuntimeDir: filepath.Join(root, "run"), ConfigDir: filepath.Join(root, "config"),
		Go: testGo(t), Environment: os.Environ(), BackendIdentity: "fixture", Limits: manager.DefaultOptions(),
	}, factory)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() {
		unblock()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Second)
		defer closeCancel()
		c.Check(s.Close(closeCtx), qt.IsNil)
	})
	projectRoot := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(projectRoot, "go.mod"), []byte("module example.com/search\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	added := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: projectRoot, Discovery: "none"}})
	c.Assert(added.Error, qt.IsNil)
	choices, err := s.Choices(ctx, "")
	c.Assert(err, qt.IsNil)
	c.Assert(choices, qt.HasLen, 1)

	type observation struct {
		report bridge.SearchReport
		err    error
	}
	completed := make(chan observation, 1)
	go func() {
		report, err := s.Search(ctx, bridge.SearchParams{
			Operation: bridge.SearchOperation, ContextIDs: []string{choices[0].ContextID, "unknown"}, Query: "Marker",
		}, "test")
		completed <- observation{report: report, err: err}
	}()
	select {
	case <-factory.closing:
	case <-ctx.Done():
		t.Fatal("search did not reach native close")
	}
	select {
	case actual := <-completed:
		c.Assert(actual.err, qt.IsNil)
		c.Assert(actual.report.Complete, qt.IsFalse)
		c.Assert(actual.report.Contexts, qt.HasLen, 2)
		entry := actual.report.Contexts[0]
		c.Assert(entry.State, qt.Equals, "completed")
		c.Assert(entry.Failure, qt.IsNil)
		c.Assert(string(entry.NativeResult), qt.Contains, "Marker")
		c.Assert(actual.report.Contexts[1].Failure.Code, qt.Equals, contract.CodeUnknownContext)
		c.Assert(s.searchSlots, qt.HasLen, 1)
	case <-ctx.Done():
		t.Fatal("partial report waited for native close")
	}
	unblock()
	resume, err := s.pauseAdmission(ctx)
	c.Assert(err, qt.IsNil)
	defer resume()
	c.Assert(s.searchSlots, qt.HasLen, 0)
}

func TestNativeCrossProjectSearch(t *testing.T) { runCrossProjectSearch(t, editorFixtureSetup{}) }

// The embedded engine with package sharing serves cross-project search the
// same way, one engine session per context.
func TestEngineCrossProjectSearch(t *testing.T) {
	runCrossProjectSearch(t, editorFixtureSetup{embedded: true, sharing: true})
}

func runCrossProjectSearch(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), setup)
	gitRun(t, ctx, f.root, "init", "-q")
	gitRun(t, ctx, f.root, "add", ".")
	gitRun(t, ctx, f.root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "search fixture")
	child := filepath.Join(t.TempDir(), "sibling")
	gitRun(t, ctx, f.root, "worktree", "add", "-q", "-b", "search-sibling", child)
	regs, err := f.s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(regs, qt.HasLen, 1)
	config := regs[0].Config
	config.Discovery = "git"
	c.Assert(f.s.Control(ctx, Request{Version: 1, Operation: "project.update", ID: regs[0].ID, Revision: regs[0].Revision, Config: &config}).Error, qt.IsNil)

	other := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(other, "go.mod"), []byte("module example.com/othersearch\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(f.s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: other, Discovery: "none"}}).Error, qt.IsNil)
	roots := []string{f.root, child, other}
	sources := []string{"type SharedSearchMarker struct{}", "func SharedSearchMarker() {}", "var SharedSearchMarker int"}
	for i, root := range roots {
		c.Assert(os.WriteFile(filepath.Join(root, "search.go"), []byte("package fixture\n"+sources[i]+"\n"), 0o600), qt.IsNil)
	}
	choices, err := f.s.Choices(ctx, "")
	c.Assert(err, qt.IsNil)
	c.Assert(choices, qt.HasLen, len(roots))
	ids := make([]string, len(roots))
	for i, root := range roots {
		canonical, pathErr := project.CanonicalPath(root)
		c.Assert(pathErr, qt.IsNil)
		for _, choice := range choices {
			if choice.Root == canonical {
				ids[i] = choice.ContextID
				break
			}
		}
		c.Assert(ids[i], qt.Not(qt.Equals), "")
	}
	if f.pool != nil {
		c.Assert(f.pool.Status(), qt.HasLen, 0)
	}
	client, closeClient := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Multi: true})
	defer closeClient()
	tools, err := client.ListTools(ctx, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(tools.Tools, qt.HasLen, 3)
	params := bridge.SearchParams{
		Operation: bridge.SearchOperation, ContextIDs: []string{ids[1], "unknown", ids[0]}, Query: "SharedSearchMarker",
	}
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: bridge.SearchTool, Arguments: params})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse)
	encoded, err := json.Marshal(result.StructuredContent)
	c.Assert(err, qt.IsNil)
	var report bridge.SearchReport
	c.Assert(json.Unmarshal(encoded, &report), qt.IsNil)
	c.Assert(report.Complete, qt.IsFalse)
	c.Assert(report.Contexts, qt.HasLen, 3)
	c.Assert(report.Contexts[1].ContextID, qt.Equals, "unknown")
	c.Assert(report.Contexts[1].Failure.Code, qt.Equals, contract.CodeUnknownContext)
	for index, entry := range map[int]bridge.SearchContext{0: report.Contexts[0], 1: report.Contexts[2]} {
		rootIndex := 1 - index
		c.Assert(entry.ContextID, qt.Equals, ids[rootIndex])
		c.Assert(entry.State, qt.Equals, "completed")
		c.Assert(entry.ProjectID, qt.Equals, regs[0].ID)
		c.Assert(entry.Profile, qt.Equals, "default")
		c.Assert(entry.Provenance, qt.IsNotNil)
		c.Assert(entry.Provenance.Generation, qt.Not(qt.Equals), "0")
		c.Assert(entry.Provenance.Revision, qt.Not(qt.Equals), "")
		raw := string(entry.NativeResult)
		c.Assert(raw, qt.Contains, "SharedSearchMarker")
		direct, closeDirect := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{ContextID: entry.ContextID})
		want := nativeText(t, ctx, direct, "go_search", map[string]any{"query": params.Query})
		closeDirect()
		var native mcp.CallToolResult
		c.Assert(json.Unmarshal(entry.NativeResult, &native), qt.IsNil)
		c.Assert(contentText(&native), qt.Equals, want)
	}
	c.Assert(string(report.Contexts[0].NativeResult), qt.Not(qt.Equals), string(report.Contexts[2].NativeResult))
	c.Assert(f.s.manager.Status().Contexts, qt.HasLen, 2)
	for i, path := range roots {
		// #nosec G304 -- Read a fixed file created in an owned fixture worktree.
		data, readErr := os.ReadFile(filepath.Join(path, "search.go"))
		c.Assert(readErr, qt.IsNil)
		c.Assert(string(data), qt.Equals, "package fixture\n"+sources[i]+"\n")
	}
}
