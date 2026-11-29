package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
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
	choices, err := s.Choices(t.Context())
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

func TestNativeCrossProjectSearch(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	f := newEditorFixture(t, ctx, manager.DefaultOptions())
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
	choices, err := f.s.Choices(ctx)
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
	c.Assert(f.pool.Status(), qt.HasLen, 0)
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
