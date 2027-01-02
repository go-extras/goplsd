package cli_test

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testdir"
	"github.com/go-extras/goplsd/internal/version"
)

// Use the same CLI fixture for source and extracted release packages. In
// particular, no test consults a running user's registry or Go workspace.
func exerciseAutomaticCLI(t *testing.T, ctx context.Context, runtimeDir, sdk string) {
	t.Helper()
	c := qt.New(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	testdir.UseHome(t, home)
	root := filepath.Join(home, "new")
	pkg := filepath.Join(root, "pkg")
	c.Assert(os.MkdirAll(pkg, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/second\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	const source = `package pkg
func AutomaticMarker() {}
func Double(n int) int { return n * 2 }
func Total(n int) int { return Double(n) }
`
	c.Assert(os.WriteFile(filepath.Join(pkg, "pkg.go"), []byte(source), 0o600), qt.IsNil)
	tagged := filepath.Join(pkg, "tagged.go")
	c.Assert(os.WriteFile(tagged, []byte("//go:build special\n\npackage pkg\n\nfunc TaggedMarker() { AutomaticMarker() }\n"), 0o600), qt.IsNil)
	t.Chdir(pkg)
	// Have two fresh launches compete to register the same physical module.
	first := startAutomaticCLI(t, ctx, runtimeDir, sdk)
	second := startAutomaticCLI(t, ctx, runtimeDir, sdk)
	for _, launch := range []automaticLauncher{first, second} {
		client := launch.connect(t, ctx)
		// Codex can show just the first 250 characters of the first line
		// before the model asks for a tool definition.
		line, _, _ := strings.Cut(client.InitializeResult().Instructions, "\n")
		c.Check(line[:min(len(line), 250)], qt.Contains, "go_query")
		// On a slow computer, the first answers would be partial.
		checkAutomaticStatus(t, ctx, client, "attached")
		checkNamedQuery(t, ctx, client)
		res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_workspace", Arguments: map[string]any{}})
		c.Assert(err, qt.IsNil)
		c.Assert(res.IsError, qt.IsFalse)
		data, err := json.Marshal(res.Content)
		c.Assert(err, qt.IsNil)
		c.Check(string(data), qt.Contains, "example.test/second")
		c.Check(string(data), qt.Not(qt.Contains), "example.com/cli")
		c.Check(string(data), qt.Contains, "This build leaves out 1 Go file:")
		checkTaggedFile(t, ctx, client, tagged)
		checkWrongCalls(t, ctx, client)
		checkErrorsInTime(t, ctx, client, filepath.Join(pkg, "broken.go"))
		c.Assert(client.Close(), qt.IsNil)
		launch.wait(t)
	}
	var out, diagnostic strings.Builder
	code := runNativeCLI(ctx, []string{"project", "list", "--runtime-dir", runtimeDir, "--json"}, strings.NewReader(""), &out, &diagnostic, version.Info{})
	c.Assert(code, qt.Equals, 0, qt.Commentf("%s", diagnostic.String()))
	var list struct{ Result []project.Project }
	c.Assert(json.Unmarshal([]byte(out.String()), &list), qt.IsNil)
	c.Assert(list.Result, qt.HasLen, 2)
	var match *project.Project
	for i, p := range list.Result {
		if p.ResolvedRoot == root {
			match = &list.Result[i]
		}
	}
	c.Assert(match, qt.IsNotNil)
	c.Check(match.Discovery, qt.Equals, "none")
	c.Check(match.Revision, qt.Equals, uint64(1))

	// A new, incomplete project must keep its own identity even when a
	// different, healthy module is already available in the same service.
	missing := filepath.Join(home, "incomplete")
	c.Assert(os.Mkdir(missing, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(missing, "go.mod"), []byte("module example.test/incomplete\n\ngo 1.26.11\n\nrequire example.test/missing v1.0.0\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(missing, "app.go"), []byte("package app\nimport _ \"example.test/missing\"\n"), 0o600), qt.IsNil)
	t.Chdir(missing)
	broken := startAutomaticCLI(t, ctx, runtimeDir, sdk)
	broker := broken.connect(t, ctx)
	checkAutomaticStatus(t, ctx, broker, "degraded", "module_inputs_unavailable")
	// The catalog stays complete, and the tool itself gives the reason. Some
	// tools can answer from the source files in addition.
	for tool, partial := range map[string]bool{"go_diagnostics": false, "go_workspace": true} {
		answer, err := broker.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: map[string]any{}})
		c.Assert(err, qt.IsNil)
		c.Assert(answer.IsError, qt.Equals, !partial)
		text, err := json.Marshal(answer.Content)
		c.Assert(err, qt.IsNil)
		c.Check(string(text), qt.Contains, "go.sum")
		c.Check(strings.Contains(string(text), "PARTIAL ANSWER"), qt.Equals, partial)
		c.Check(strings.Contains(string(text), "example.test/incomplete"), qt.Equals, partial)
	}
	c.Assert(broker.Close(), qt.IsNil)
	broken.wait(t)

	checkOtherModules(t, ctx, runtimeDir, sdk, home)

	// Launching outside a Go project retains explicit broker tools only.
	t.Chdir(home)
	outside := startAutomaticCLI(t, ctx, runtimeDir, sdk)
	client := outside.connect(t, ctx)
	checkAutomaticStatus(t, ctx, client, "inactive")
	tools, err := client.ListTools(ctx, nil)
	c.Assert(err, qt.IsNil)
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	c.Check(names, qt.Contains, "goplsd_contexts")
	c.Check(names, qt.Contains, "goplsd_dispatch")
	c.Check(names, qt.Not(qt.Contains), "go_workspace")
	c.Assert(client.Close(), qt.IsNil)
	outside.wait(t)
}

// A session finds the other modules of its checkout without a registration by
// hand, also if the checkout has none in its root.
func checkOtherModules(t *testing.T, ctx context.Context, runtimeDir, sdk, home string) {
	t.Helper()
	c := qt.New(t)
	files := map[string]string{
		".git/HEAD":          "",
		"web/index.js":       "",
		"app/go.mod":         "module example.test/app\n\ngo 1.26.11\n\nrequire example.test/clone v0.0.0\n\nreplace example.test/clone => ../clone\n",
		"app/app.go":         "package app\n\nimport \"example.test/clone\"\n\nfunc InApp() { clone.InClone() }\n",
		"app/other.go":       "package app\n\n// In line 5 of this file.\n\nfunc Other() {}\n",
		"clone/.git/HEAD":    "",
		"clone/go.mod":       "module example.test/clone\n\ngo 1.26.11\n",
		"clone/clone.go":     "package clone\n\nfunc InClone() {}\n",
		"fork/.git/HEAD":     "",
		"fork/go.mod":        "module example.test/fork\n\ngo 1.26.11\n\nrequire example.test/lint v0.0.0\n\nreplace example.test/lint => ../tools/lint\n",
		"fork/fork.go":       "package fork\n\nimport \"example.test/lint\"\n\nfunc InFork() { lint.InLint() }\n",
		"tools/lint/go.mod":  "module example.test/lint\n\ngo 1.26.11\n",
		"tools/lint/lint.go": "package lint\n\nfunc InLint() {}\n",
	}
	quoted := func(path string) string {
		data, err := json.Marshal(path)
		c.Assert(err, qt.IsNil)
		return strings.Trim(string(data), `"`)
	}
	rename := func(client *mcp.ClientSession, file, symbol string) (string, bool) {
		answer, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_rename_symbol", Arguments: map[string]any{"file": file, "symbol": symbol, "new_name": "Renamed"}})
		c.Assert(err, qt.IsNil)
		text, err := json.Marshal(answer.Content)
		c.Assert(err, qt.IsNil)
		return string(text), answer.IsError
	}
	search := func(client *mcp.ClientSession, query, dir string) (string, bool) {
		arguments := map[string]any{"query": query}
		if dir != "" {
			arguments["dir"] = dir
		}
		answer, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: arguments})
		c.Assert(err, qt.IsNil)
		text, err := json.Marshal(answer.Content)
		c.Assert(err, qt.IsNil)
		return string(text), answer.IsError
	}
	for _, launch := range []struct{ directory, state string }{{"web", "inactive"}, {"app", "attached"}} {
		// Each launch has to register its own checkout.
		checkout := filepath.Join(home, "several-"+launch.directory)
		for name, content := range files {
			file := filepath.Join(checkout, filepath.FromSlash(name))
			c.Assert(os.MkdirAll(filepath.Dir(file), 0o700), qt.IsNil)
			c.Assert(os.WriteFile(file, []byte(content), 0o600), qt.IsNil)
		}
		cwd, tool := filepath.Join(checkout, launch.directory), filepath.Join(checkout, "tools", "lint")
		t.Chdir(cwd)
		launcher := startAutomaticCLI(t, ctx, runtimeDir, sdk)
		client := launcher.connect(t, ctx)
		checkAutomaticStatus(t, ctx, client, launch.state)
		text, failed := search(client, "InLint", "")
		c.Check(failed, qt.Equals, launch.state == "inactive")
		c.Check(text, qt.Contains, quoted(tool))
		text, failed = search(client, "InLint", cwd)
		c.Check(failed, qt.Equals, launch.state == "inactive")
		c.Check(text, qt.Contains, quoted(tool))
		text, failed = search(client, "InLint", tool)
		c.Check(failed, qt.IsFalse)
		c.Check(text, qt.Contains, "InLint (function) lint.go:3")

		// Nobody registered the clone, but a call can ask about it. That does
		// not extend the edits of the session to it.
		text, failed = search(client, "InClone", filepath.Join(checkout, "clone"))
		c.Check(failed, qt.IsFalse)
		c.Check(text, qt.Contains, "InClone (function) clone.go:3")
		text, failed = rename(client, filepath.Join(checkout, "app", "app.go"), "clone.InClone")
		c.Check(failed, qt.IsTrue)
		c.Check(text, qt.Contains, "Git repository in `"+quoted(filepath.Join(checkout, "clone"))+"`")
		text, failed = rename(client, filepath.Join(checkout, "app", "other.go"), "InApp")
		c.Check(failed, qt.IsFalse)
		c.Check(text, qt.Contains, "+func Renamed() { clone.InClone() }")
		c.Check(text, qt.Not(qt.Contains), "Other")
		c.Assert(client.Close(), qt.IsNil)
		launcher.wait(t)
	}

	// A session in a repository inside the checkout does not edit the checkout.
	checkout := filepath.Join(home, "several-app")
	fork := filepath.Join(checkout, "fork")
	t.Chdir(fork)
	inside := startAutomaticCLI(t, ctx, runtimeDir, sdk)
	forked := inside.connect(t, ctx)
	text, failed := rename(forked, filepath.Join(fork, "fork.go"), "lint.InLint")
	c.Check(failed, qt.IsTrue)
	c.Check(text, qt.Contains, "outside this Go project")
	text, failed = rename(forked, filepath.Join(fork, "fork.go"), "InFork")
	c.Check(failed, qt.IsFalse, qt.Commentf("%s", text))
	c.Check(text, qt.Contains, "+func Renamed() { lint.InLint() }")
	c.Assert(forked.Close(), qt.IsNil)
	inside.wait(t)

	// With go.work, the clone is a part of the project.
	c.Assert(os.WriteFile(filepath.Join(checkout, "go.work"), []byte("go 1.26.11\n\nuse (\n\t./app\n\t./clone\n)\n"), 0o600), qt.IsNil)
	t.Chdir(checkout)
	launcher := startAutomaticCLI(t, ctx, runtimeDir, sdk)
	client := launcher.connect(t, ctx)
	text, failed = rename(client, filepath.Join(checkout, "app", "app.go"), "clone.InClone")
	c.Check(failed, qt.IsFalse, qt.Commentf("%s", text))
	c.Check(text, qt.Contains, "+func Renamed() {}")
	c.Assert(client.Close(), qt.IsNil)
	launcher.wait(t)
}

// This is the lookup in the Codex example in docs/ai-clients.md.
func checkNamedQuery(t *testing.T, ctx context.Context, client *mcp.ClientSession) {
	t.Helper()
	c := qt.New(t)
	result, err := client.CallTool(ctx, &mcp.CallToolParams{
		Name: "go_query",
		Arguments: map[string]any{"queries": []map[string]any{
			{"symbol": "Double", "show": []string{"source", "references"}},
		}},
	})
	c.Assert(err, qt.IsNil)
	c.Assert(result.Content, qt.HasLen, 1)
	content, ok := result.Content[0].(*mcp.TextContent)
	c.Assert(ok, qt.IsTrue)
	c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", content.Text))
	c.Check(content.Text, qt.Contains, "source of Double\n")
	c.Check(content.Text, qt.Contains, "func Double(n int) int { return n * 2 }")
	c.Check(content.Text, qt.Contains, "declaration: func Double")
	c.Check(content.Text, qt.Contains, "in Total:")
	c.Check(content.Text, qt.Not(qt.Contains), "PARTIAL ANSWER")
}

// The engine does not know a file that the build leaves out. The answers still
// lead to it.
func checkTaggedFile(t *testing.T, ctx context.Context, client *mcp.ClientSession, tagged string) {
	t.Helper()
	c := qt.New(t)
	for _, test := range []struct {
		tool      string
		arguments map[string]any
		want      string
	}{
		{"go_search", map[string]any{"query": "TaggedMarker"}, "TaggedMarker (function) pkg/tagged.go:5"},
		{"go_file_context", map[string]any{"file": tagged}, "PARTIAL ANSWER"},
		{"go_symbol_references", map[string]any{"file": filepath.Join(filepath.Dir(tagged), "pkg.go"), "symbol": "AutomaticMarker"}, "line 5 (selected with -tags="},
		{"go_symbol_references", map[string]any{"symbol": "pkg.automaticMarker"}, "line 5 (selected with -tags="},
		{"go_call_hierarchy", map[string]any{"symbol": "pkg.AutomaticMarker"}, "line 5 (selected with -tags="},
		{"go_symbol_source", map[string]any{"symbols": []string{"TaggedMarker"}}, "func TaggedMarker()"},
		{"go_symbol_source", map[string]any{"file": filepath.Dir(tagged)}, "5 func TaggedMarker()"},
		{"go_package_api", map[string]any{"packagePaths": []string{"example.test/second/pkg"}}, "leaves out these files"},
	} {
		answer, err := client.CallTool(ctx, &mcp.CallToolParams{Name: test.tool, Arguments: test.arguments})
		c.Assert(err, qt.IsNil)
		text, err := json.Marshal(answer.Content)
		c.Assert(err, qt.IsNil)
		c.Check(answer.IsError, qt.IsFalse, qt.Commentf("%s: %s", test.tool, text))
		c.Check(string(text), qt.Contains, test.want)
		c.Check(string(text), qt.Contains, "tagged.go")
	}
}

// The engine keeps to the deadline of a question for errors and says what is
// missing. Without a deadline, the answer is complete.
func checkErrorsInTime(t *testing.T, ctx context.Context, client *mcp.ClientSession, broken string) {
	t.Helper()
	c := qt.New(t)
	c.Assert(os.WriteFile(broken, []byte("package pkg\n\nvar broken string = 1\n"), 0o600), qt.IsNil)
	defer func() { c.Assert(os.Remove(broken), qt.IsNil) }()
	for _, test := range []struct {
		meta mcp.Meta
		want string
	}{
		{mcp.Meta{"go-extras.github.io/gopls/deadline": 1}, "INCOMPLETE: there was time for "},
		{nil, "cannot use 1 (untyped int constant) as string value"},
	} {
		answer, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Meta: test.meta, Arguments: map[string]any{"files": []string{broken}}})
		c.Assert(err, qt.IsNil)
		text, err := json.Marshal(answer.Content)
		c.Assert(err, qt.IsNil)
		c.Check(answer.IsError, qt.IsFalse, qt.Commentf("%s", text))
		c.Check(string(text), qt.Contains, test.want)
		c.Check(strings.Contains(string(text), "INCOMPLETE"), qt.Equals, test.meta != nil)
	}
}

// An agent has to learn from the answer how to correct a call.
func checkWrongCalls(t *testing.T, ctx context.Context, client *mcp.ClientSession) {
	t.Helper()
	c := qt.New(t)
	for _, test := range []struct {
		tool      string
		arguments map[string]any
		failed    bool
		want      string
	}{
		{"go_file_context", map[string]any{"file": "pkg/pkg.go"}, false, "example.test/second/pkg"},
		{"go_file_context", map[string]any{"file": "pkg.go"}, false, "example.test/second/pkg"},
		{"go_file_context", map[string]any{"file": "absent.go"}, true, "does not exist"},
		{"go_symbol_source", map[string]any{"file": "pkg/pkg.go"}, false, "func AutomaticMarker()"},
		{"go_symbol_source", map[string]any{"file": "pkg.go"}, false, "func AutomaticMarker()"},
		{"go_symbol_source", map[string]any{"symbols": []string{"pkg.go:2"}}, false, "func AutomaticMarker()"},
		{"go_symbol_references", map[string]any{"symbol": "pkg.go:2"}, false, "declaration: func AutomaticMarker()"},
		{"go_symbol_references", map[string]any{"file": "pkg.go", "symbol": "AutomaticMarker"}, false, "declaration: func AutomaticMarker()"},
		{"go_diagnostics", map[string]any{"files": []string{"pkg.go"}}, false, "No diagnostics"},
		{"go_query", map[string]any{"queries": []map[string]any{
			{"symbol": "pkg.go:2|AutomaticMarker", "show": []string{"source", "references", "callers", "callees"}}, {"file": "pkg", "show": []string{"outline"}},
			{"file": "pkg.go", "show": []string{"source", "diagnostics"}}, {"search": "automatic"}, {"package": "example.test/second/pkg"},
		}}, false, "declaration: func AutomaticMarker()"},
		{"go_query", map[string]any{"queries": []map[string]any{{"symbol": "Missing"}, {"symbol": "AutomaticMarker"}}}, false, "no symbol Missing"},
		{"go_query", map[string]any{"symbol": "Missing"}, true, "no symbol Missing"},
		{"go_query", map[string]any{"symbol": "pkg:AutomaticMarker"}, false, "func AutomaticMarker()"},
		{"go_query", map[string]any{"file": "pkg", "show": []string{"references"}}, false, `For references, name a symbol, such as one of these.\npkg/pkg.go`},
		{"go_query", map[string]any{"symbol": "./absent"}, true, "does not exist"},
		{"go_query", map[string]any{"symbol": "net/http"}, true, "If this is an import path, ask for it as a package."},
		{"go_symbol_source", map[string]any{"file": "../absent"}, true, "does not exist"},
		{"go_symbol_source", map[string]any{"file": "go.mod"}, true, "is not a Go file"},
		{"go_diagnostics", map[string]any{"files": []string{"pkg"}}, false, "No diagnostics"},
		{"go_query", map[string]any{"file": "pkg", "show": []string{"diagnostics"}}, false, `diagnostics of pkg\nNo diagnostics`},
		{"go_query", map[string]any{"show": []string{"diagnostics"}}, false, `diagnostics of the module\nNo diagnostics`},
		{"go_file_context", map[string]any{"file": "../pkg.go"}, true, "outside this Go project"},
		{"go_package_api", map[string]any{"packagePaths": []string{"./pkg"}}, false, "func AutomaticMarker()"},
		{"go_symbol_references", map[string]any{"file": "pkg/pkg.go", "symbol": "pkg.AutomaticMarker"}, false, "declaration: func AutomaticMarker()"},
		{"go_symbol_references", map[string]any{"symbol": "AutomaticMarker"}, false, "declaration: func AutomaticMarker()"},
		{"go_symbol_references", map[string]any{"symbol": "Missing"}, true, "no symbol Missing"},
		{"go_symbol_references", map[string]any{"symbol": "MarkerAuto"}, true, `Similar names:\n- pkg.AutomaticMarker pkg/pkg.go:`},
		{"go_symbol_source", map[string]any{"symbols": []string{"automatic"}}, false, `closest match is pkg.AutomaticMarker:\n\npkg/pkg.go:`},
		{"go_symbol_source", map[string]any{"symbols": []string{"pkg.automaticMarker"}}, false, `closest match is pkg.AutomaticMarker:\n\npkg/pkg.go:`},
		{"go_symbol_source", map[string]any{"file": "pkg", "symbols": []string{"MarkerAutomatic"}}, false, `closest match is pkg.AutomaticMarker:\n\npkg/pkg.go:`},
		{"go_symbol_references", map[string]any{"symbol": "pkg.automaticMarker"}, false, `closest match is pkg.AutomaticMarker:\nReferences: `},
		{"go_query", map[string]any{"symbol": "pkg.automaticMarker", "show": []string{"source", "references"}}, false, `closest match is pkg.AutomaticMarker:\nReferences: `},
		{"go_symbol_references", map[string]any{"symbol": "Missing|AutomaticMarker"}, false, `go_search finds similar names\nAutomaticMarker: References: `},
		{"go_rename_symbol", map[string]any{"file": "pkg/pkg.go", "symbol": "pkg.AutomaticMarker", "new_name": "Renamed"}, true, "the name of this symbol is"},
		{"go_symbol_source", map[string]any{"file": "pkg", "symbols": []string{"AutomaticMarkerOld"}}, true, `[{"type":"text","text":"In the build for `},
		{"go_symbol_source", map[string]any{"file": "pkg/pkg.go", "symbols": []string{"AutomaticMarkerOld"}}, true, `with a similar name.`},
		{"go_symbol_references", map[string]any{"file": "pkg", "symbol": "Missing.Method"}, true, `declares no symbol \"Missing.Method\"`},
		{"go_call_hierarchy", map[string]any{"symbol": "MarkerAuto"}, true, `Similar names:\n- pkg.AutomaticMarker pkg/pkg.go:`},
		{"go_call_hierarchy", map[string]any{"file": "pkg", "symbol": "MarkerAutomatic"}, true, `AutomaticMarker (function) pkg/pkg.go:`},
		{"go_vulncheck", map[string]any{}, true, "Run `govulncheck ./...` in a shell"},
		{"goplsd_dispatch", map[string]any{"contextId": "none", "tool": "go_workspace"}, true, "goplsd_contexts lists the available ones"},
	} {
		answer, err := client.CallTool(ctx, &mcp.CallToolParams{Name: test.tool, Arguments: test.arguments})
		c.Assert(err, qt.IsNil)
		text, err := json.Marshal(answer.Content)
		c.Assert(err, qt.IsNil)
		c.Check(answer.IsError, qt.Equals, test.failed, qt.Commentf("%s: %s", test.tool, text))
		c.Check(string(text), qt.Contains, test.want)
		if test.tool == "go_query" && !test.failed && !strings.Contains(test.want, "Missing") {
			c.Check(string(text), qt.Not(qt.Contains), "(failed)")
		}
		if strings.Contains(test.want, "closest match") {
			c.Check(string(text), qt.Not(qt.Contains), "declares no symbol")
		}
	}
	tools, err := client.ListTools(ctx, nil)
	c.Assert(err, qt.IsNil)
	c.Check(slices.ContainsFunc(tools.Tools, func(tool *mcp.Tool) bool { return tool.Name == "go_vulncheck" }), qt.IsFalse)
}

func checkAutomaticStatus(t *testing.T, ctx context.Context, client *mcp.ClientSession, expected ...string) {
	t.Helper()
	c := qt.New(t)
	var data []byte
	for {
		res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "goplsd_workspace_status", Arguments: map[string]any{}})
		c.Assert(err, qt.IsNil)
		c.Assert(res.IsError, qt.IsFalse)
		data, err = json.Marshal(res.Content)
		c.Assert(err, qt.IsNil)
		if !strings.Contains(string(data), "loading") {
			break
		}
		// The launcher and the first load work in the background.
		select {
		case <-ctx.Done():
			t.Fatalf("still loading: %s", data)
		case <-time.After(50 * time.Millisecond):
		}
	}
	for _, want := range expected {
		c.Check(string(data), qt.Contains, want)
	}
}

type automaticLauncher struct {
	pipe   *mcp.IOTransport
	done   <-chan int
	stderr *strings.Builder
}

func startAutomaticCLI(t *testing.T, ctx context.Context, runtimeDir, sdk string) automaticLauncher {
	t.Helper()
	in, write := io.Pipe()
	read, out := io.Pipe()
	t.Cleanup(func() {
		c := qt.New(t)
		c.Check(in.Close(), qt.IsNil)
		c.Check(read.Close(), qt.IsNil)
		c.Check(write.Close(), qt.IsNil)
	})
	done := make(chan int, 1)
	var stderr strings.Builder
	go func() {
		code := runNativeCLI(ctx, []string{"mcp", "--auto-project", "--multi", "--resilient", "--prepare-public", "--go", sdk, "--runtime-dir", runtimeDir}, in, out, &stderr, version.Info{})
		if err := out.Close(); err != nil {
			code = 1
		}
		done <- code
	}()
	return automaticLauncher{pipe: &mcp.IOTransport{Reader: read, Writer: write, MaxLineLength: 4 << 20}, done: done, stderr: &stderr}
}

func (a automaticLauncher) connect(t *testing.T, ctx context.Context) *mcp.ClientSession {
	t.Helper()
	return a.connectWith(t, ctx, nil)
}

func (a automaticLauncher) connectWith(t *testing.T, ctx context.Context, options *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "automatic-test", Version: "1"}, options)
	session, err := client.Connect(ctx, a.pipe, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		a.wait(t)
		t.Fatalf("connect: %v", err)
	}
	return session
}

func (a automaticLauncher) wait(t *testing.T) {
	t.Helper()
	select {
	case code := <-a.done:
		qt.New(t).Assert(code, qt.Equals, 0, qt.Commentf("%s", a.stderr.String()))
	case <-time.After(15 * time.Second):
		t.Fatal("automatic MCP client did not exit")
	}
}
