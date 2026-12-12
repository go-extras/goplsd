package service

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/engine"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
)

// sliceDeadline bounds every response of the integrated slice.
const sliceDeadline = 10 * time.Second

// The integrated slice of docs/shared-engine-architecture.md (delivery step
// 5): three identical worktrees that share a dependency module outside
// them, served through MCP and two editors on one engine with sharing, in
// both orders. After the first worktree, identical packages are neither
// type-checked nor analyzed again, and every response meets the deadline.
// No backend process exists.
func TestEngineIntegratedSlice(t *testing.T) {
	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) { runIntegratedSlice(t, order) })
	}
}

func runIntegratedSlice(t *testing.T, order []int) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true, sharing: true})
	c.Assert(f.pool, qt.IsNil)

	// The nonce keeps this run's packages apart from results of earlier runs
	// in the process.
	nonce := rand.Text()
	dependency, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(dependency, "go.mod"), []byte("module example.com/slicedep\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(dependency, "dep.go"), []byte("package slicedep\n\n// Value is shared by every worktree.\nfunc Value() int { return 7 }\n\n// run "+nonce+"\n"), 0o600), qt.IsNil)
	files := map[string]string{
		"go.mod":      "module example.com/editorfixture\n\ngo 1.26.11\n\nrequire example.com/slicedep v0.0.0\n\nreplace example.com/slicedep => " + filepath.ToSlash(dependency) + "\n",
		"api.go":      editorSource("Disk"), // openEditorAt opens exactly these saved bytes.
		"external.go": "package fixture\n\nimport \"example.com/slicedep\"\n\n// Uses calls the dependency.\nfunc Uses() int { return slicedep.Value() + len(\"" + nonce + "\") }\n",
		"lint.go":     "package fixture\n\n// Tail drops the first element.\nfunc Tail(s []int) []int { return s[1:len(s)] }\n",
	}
	roots := []string{f.root, t.TempDir(), t.TempDir()}
	for i, root := range roots {
		for name, text := range files {
			c.Assert(os.WriteFile(filepath.Join(root, name), []byte(text), 0o600), qt.IsNil) // #nosec G703 -- fixed fixture names.
		}
		if i > 0 {
			c.Assert(f.s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: root, Discovery: "none"}}).Error, qt.IsNil)
		}
	}

	var slowest time.Duration
	timed := func(name string, run func(context.Context) error) {
		t.Helper()
		callCtx, cancel := context.WithTimeout(ctx, sliceDeadline)
		defer cancel()
		started := time.Now()
		err := run(callCtx)
		elapsed := time.Since(started)
		slowest = max(slowest, elapsed)
		c.Assert(err, qt.IsNil, qt.Commentf("%s after %s", name, elapsed))
	}
	tool := func(name string, session *mcp.ClientSession, arguments map[string]any, want string) {
		t.Helper()
		timed(name, func(ctx context.Context) error {
			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
			if err != nil {
				return err
			}
			if result.IsError {
				return fmt.Errorf("%s", contentText(result))
			}
			c.Assert(contentText(result), qt.Contains, want, qt.Commentf("%s", name))
			return nil
		})
	}
	lsp := func(name string, client *keeper.Client, params map[string]any, want string) {
		t.Helper()
		timed(name, func(ctx context.Context) error {
			var result json.RawMessage
			if err := client.Call(ctx, name, params, &result); err != nil {
				return err
			}
			c.Assert(string(result), qt.Contains, want, qt.Commentf("%s", name))
			return nil
		})
	}

	var syntaxChecks, analysisRuns []int64
	editors := 0
	for _, index := range order {
		root := roots[index]
		before := engine.ReadStats()
		session, closeSession := nativeClient(t, ctx, f.runtimeDir, root)
		tool("go_search", session, map[string]any{"query": "Value"}, "dep.go")
		tool("go_diagnostics", session, map[string]any{"files": []string{filepath.Join(root, "lint.go"), filepath.Join(root, "external.go")}}, "len(s)")
		tool("go_symbol_references", session, map[string]any{"file": filepath.Join(root, "api.go"), "symbol": "DiskMarker"}, "api.go")
		tool("go_file_context", session, map[string]any{"file": filepath.Join(root, "external.go")}, "slicedep")
		closeSession()
		if editors < 2 {
			editors++
			name := fmt.Sprintf("editor %d", editors)
			// The fixture aborts the editor when the test ends.
			client, _, _ := openEditorAt(t, ctx, f, root, name, "Disk")
			uri := keeper.FileURI(filepath.Join(root, "api.go"))
			lsp("textDocument/definition", client, map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]int{"line": 3, "character": 15}}, `"line":2`)
			lsp("textDocument/hover", client, map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]int{"line": 2, "character": 7}}, "DiskMarker")
			lsp("textDocument/references", client, map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]int{"line": 2, "character": 7},
				"context": map[string]bool{"includeDeclaration": true}}, "api.go")
		}
		after := settleEngine(t)
		syntaxChecks = append(syntaxChecks, after.SyntaxChecks-before.SyntaxChecks)
		analysisRuns = append(analysisRuns, after.AnalysisRuns-before.AnalysisRuns)
	}
	t.Logf("order %v: syntax checks per worktree %v, analysis runs %v, slowest response %s", order, syntaxChecks, analysisRuns, slowest)
	c.Assert(syntaxChecks[0] > 0, qt.IsTrue)
	for i := 1; i < len(order); i++ {
		c.Assert(syntaxChecks[i], qt.Equals, int64(0), qt.Commentf("worktree %d of order %v", order[i], order))
		c.Assert(analysisRuns[i], qt.Equals, int64(0), qt.Commentf("worktree %d of order %v", order[i], order))
	}
	c.Assert(slices.Max(syntaxChecks), qt.Equals, syntaxChecks[0])
}

// settleEngine waits until the engine's counters stop changing.
func settleEngine(t *testing.T) engine.Stats {
	t.Helper()
	previous := engine.ReadStats()
	stable := 0
	deadline := time.Now().Add(time.Minute)
	for stable < 10 {
		time.Sleep(100 * time.Millisecond)
		current := engine.ReadStats()
		if current.SyntaxChecks == previous.SyntaxChecks && current.ImportChecks == previous.ImportChecks &&
			current.SharedBinds == previous.SharedBinds && current.AnalysisRuns == previous.AnalysisRuns &&
			current.AnalysisHits == previous.AnalysisHits {
			stable++
		} else {
			stable = 0
		}
		previous = current
		if time.Now().After(deadline) {
			t.Fatal("the engine did not settle")
		}
	}
	return previous
}
