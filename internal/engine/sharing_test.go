package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/lspwire"
)

// The prototype's worktrees hold one module at different absolute paths.
var sharedModule = map[string]string{
	"go.mod":         "module example.com/shared\n\ngo 1.26.11\n",
	"api/api.go":     "package api\n\n// Shape has an area.\ntype Shape interface{ Area() int }\n\n// Answer is defined here.\nfunc Answer() int { return 42 }\n",
	"model/model.go": "package model\n\nimport \"example.com/shared/api\"\n\n// Square is a Shape.\ntype Square struct{ Side int }\n\nfunc (s Square) Area() int { return s.Side * s.Side }\n\nvar _ api.Shape = Square{}\n",
	"use/use.go":     "package use\n\nimport \"example.com/shared/api\"\n\nvar Value = api.Answer()\n\nfunc Twice() int { return api.Answer() * 2 }\n",
}

// requestDeadline bounds every request. A stalled navigation fails the test
// instead of waiting for the test timeout.
const requestDeadline = 15 * time.Second

func writeWorktree(t *testing.T, files map[string]string) string {
	t.Helper()
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	for name, text := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
	}
	return root
}

// uniqueModule returns files whose Go sources carry a fresh comment, so
// their packages share nothing with packages checked earlier in the process.
func uniqueModule(files map[string]string) map[string]string {
	nonce := rand.Text()
	copied := make(map[string]string, len(files))
	for name, text := range files {
		if strings.HasSuffix(name, ".go") {
			text += "\n// run " + nonce + "\n"
		}
		copied[name] = text
	}
	return copied
}

func with(files map[string]string, name, text string) map[string]string {
	copied := make(map[string]string, len(files)+1)
	maps.Copy(copied, files)
	copied[name] = text
	return copied
}

// recorder keeps the frames a session's client reads, so the test can see
// the diagnostics that the server publishes.
type recorder struct {
	net.Conn
	mu       sync.Mutex
	received bytes.Buffer
}

func (r *recorder) Read(data []byte) (int, error) {
	n, err := r.Conn.Read(data)
	r.mu.Lock()
	r.received.Write(data[:n])
	r.mu.Unlock()
	return n, err
}

func (r *recorder) published() map[string][]string {
	r.mu.Lock()
	reader := bufio.NewReader(bytes.NewReader(bytes.Clone(r.received.Bytes())))
	r.mu.Unlock()
	latest := make(map[string][]string)
	for {
		body, err := lspwire.Read(reader)
		if err != nil {
			return latest
		}
		var message struct {
			Method string `json:"method"`
			Params struct {
				URI         string `json:"uri"`
				Diagnostics []struct {
					Message string `json:"message"`
				} `json:"diagnostics"`
			} `json:"params"`
		}
		if json.Unmarshal(body, &message) == nil && message.Method == "textDocument/publishDiagnostics" {
			var messages []string
			for _, diagnostic := range message.Params.Diagnostics {
				messages = append(messages, diagnostic.Message)
			}
			latest[message.Params.URI] = messages
		}
	}
}

type session struct {
	t      *testing.T
	root   string
	client *keeper.Client
	wire   *recorder
}

func openSession(t *testing.T, ctx context.Context, e *Engine, root string) *session {
	t.Helper()
	c := qt.New(t)
	server, conn := net.Pipe()
	served := make(chan error, 1)
	go func() { served <- e.ServeLSP(ctx, server) }()
	wire := &recorder{Conn: conn}
	client, err := keeper.New(wire, keeper.Options{Identity: contract.Identity{ContextID: "prototype", BackendEpoch: 1}, Root: root})
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() {
		client.Abort()
		select {
		case err := <-served:
			// A session ends with an error when its connection is aborted.
			_ = err
		case <-time.After(requestDeadline):
			t.Error("a session did not end")
		}
	})
	s := &session{t: t, root: root, client: client, wire: wire}
	s.call("initialize", map[string]any{
		"processId": os.Getpid(), "rootUri": keeper.FileURI(root),
		"workspaceFolders": []map[string]string{{"uri": keeper.FileURI(root), "name": filepath.Base(root)}},
		"capabilities": map[string]any{"textDocument": map[string]any{
			"publishDiagnostics": map[string]any{},
			"codeAction":         map[string]any{"codeActionLiteralSupport": map[string]any{"codeActionKind": map[string]any{"valueSet": []string{"quickfix"}}}},
		}, "workspace": map[string]any{"workspaceEdit": map[string]any{"documentChanges": true}}},
	})
	c.Assert(client.Notify(ctx, "initialized", map[string]any{}), qt.IsNil)
	// The first workspace/symbol also waits for cold workspace loading.
	// Keep the interactive request budget for the rest of the workload.
	s.callWithin(time.Minute, "workspace/symbol", map[string]any{"query": "Answer"})
	return s
}

func (s *session) uri(name string) string {
	return keeper.FileURI(filepath.Join(s.root, filepath.FromSlash(name)))
}

func (s *session) call(method string, params any) json.RawMessage {
	s.t.Helper()
	return s.callWithin(requestDeadline, method, params)
}

func (s *session) callWithin(timeout time.Duration, method string, params any) json.RawMessage {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), timeout)
	defer cancel()
	started := time.Now()
	var result json.RawMessage
	err := s.client.Call(ctx, method, params, &result)
	qt.New(s.t).Assert(err, qt.IsNil, qt.Commentf("%s after %s", method, time.Since(started)))
	return result
}

func (s *session) notify(method string, params any) {
	s.t.Helper()
	qt.New(s.t).Assert(s.client.Notify(s.t.Context(), method, params), qt.IsNil)
}

func (s *session) open(name, text string) {
	s.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": s.uri(name), "languageId": "go", "version": 1, "text": text}})
}

func (s *session) change(name string, version int, text string) {
	s.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": s.uri(name), "version": version},
		"contentChanges": []any{map[string]any{"text": text}}})
}

// at returns the position of the first occurrence of fragment in text plus
// offset. The fixtures are ASCII.
func at(text, fragment string, offset int) map[string]int {
	index := strings.Index(text, fragment) + offset
	line := strings.Count(text[:index], "\n")
	return map[string]int{"line": line, "character": index - strings.LastIndex(text[:index], "\n") - 1}
}

type location struct {
	URI string `json:"uri"`
}

func (s *session) definition(name, text, fragment string, offset int) []location {
	s.t.Helper()
	var locations []location
	result := s.call("textDocument/definition", map[string]any{"textDocument": map[string]string{"uri": s.uri(name)}, "position": at(text, fragment, offset)})
	qt.New(s.t).Assert(json.Unmarshal(result, &locations), qt.IsNil)
	return locations
}

func (s *session) pullDiagnostics(name string) string {
	return string(s.call("textDocument/diagnostic", map[string]any{"textDocument": map[string]string{"uri": s.uri(name)}}))
}

// workload exercises a worktree the way the prototype measures it: a
// definition across packages, diagnostics, references and a rename.
func (s *session) workload() {
	s.t.Helper()
	c := qt.New(s.t)
	// The buffer matches the saved file, as when an editor opens it.
	data, err := os.ReadFile(filepath.Join(s.root, "use", "use.go"))
	c.Assert(err, qt.IsNil)
	use := string(data)
	s.open("use/use.go", use)
	locations := s.definition("use/use.go", use, "api.Answer()", len("api."))
	c.Assert(locations, qt.HasLen, 1)
	c.Assert(locations[0].URI, qt.Equals, s.uri("api/api.go"))
	c.Assert(s.pullDiagnostics("use/use.go"), qt.Not(qt.Contains), "error")

	var references []location
	data, err = os.ReadFile(filepath.Join(s.root, "api", "api.go"))
	c.Assert(err, qt.IsNil)
	api := string(data)
	c.Assert(json.Unmarshal(s.call("textDocument/references", map[string]any{"textDocument": map[string]string{"uri": s.uri("api/api.go")},
		"position": at(api, "func Answer", len("func ")), "context": map[string]bool{"includeDeclaration": true}}), &references), qt.IsNil)
	c.Assert(references, qt.HasLen, 3)
	for _, reference := range references {
		c.Assert(strings.HasPrefix(reference.URI, keeper.FileURI(s.root)+"/"), qt.IsTrue, qt.Commentf("%s", reference.URI))
	}

	var edit struct {
		DocumentChanges []struct {
			TextDocument location `json:"textDocument"`
		} `json:"documentChanges"`
		Changes map[string]json.RawMessage `json:"changes"`
	}
	c.Assert(json.Unmarshal(s.call("textDocument/rename", map[string]any{"textDocument": map[string]string{"uri": s.uri("api/api.go")},
		"position": at(api, "func Answer", len("func ")), "newName": "Result"}), &edit), qt.IsNil)
	var edited []string
	for _, change := range edit.DocumentChanges {
		edited = append(edited, change.TextDocument.URI)
	}
	for uri := range edit.Changes {
		edited = append(edited, uri)
	}
	c.Assert(edited, qt.Not(qt.HasLen), 0)
	for _, uri := range edited {
		c.Assert(strings.HasPrefix(uri, keeper.FileURI(s.root)+"/"), qt.IsTrue, qt.Commentf("rename edits %s", uri))
	}
}

// settle waits until the background work of all sessions stops changing the
// counters, and returns them.
func settle(t *testing.T) Stats {
	t.Helper()
	previous := ReadStats()
	stable := 0
	deadline := time.Now().Add(time.Minute)
	for stable < 10 {
		time.Sleep(100 * time.Millisecond)
		current := ReadStats()
		if current.Parses == previous.Parses &&
			current.SyntaxChecks == previous.SyntaxChecks && current.ImportChecks == previous.ImportChecks &&
			current.SharedBinds == previous.SharedBinds && current.AnalysisRuns == previous.AnalysisRuns &&
			current.AnalysisHits == previous.AnalysisHits {
			stable++
		} else {
			stable = 0
		}
		previous = current
		if time.Now().After(deadline) {
			t.Fatal("type checking did not settle")
		}
	}
	return previous
}

func prototypeEngine(t *testing.T, sharing bool) *Engine {
	t.Helper()
	return prototypeEngineWith(t, Options{Sharing: sharing})
}

func prototypeEngineWith(t *testing.T, options Options) *Engine {
	t.Helper()
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv("GOWORK", "off")
	t.Cleanup(func() { New(Options{Log: io.Discard}) }) // restore the process default
	options.Log = io.Discard
	return New(options)
}

// Identical packages at different absolute paths are type-checked once, and
// the second worktree's definitions, references, diagnostics and rename
// edits name its own files. Without sharing, the same workload checks the
// packages again.
func TestSharingChecksIdenticalWorktreePackagesOnce(t *testing.T) {
	for _, sharing := range []bool{true, false} {
		name := map[bool]string{true: "sharing", false: "no sharing"}[sharing]
		t.Run(name, func(t *testing.T) {
			c := qt.New(t)
			e := prototypeEngine(t, sharing)
			// Results that earlier tests left in the process must not match.
			module := uniqueModule(sharedModule)
			// As in x/tools, a dependency mentions line directives in prose
			// and in a generator string. Its importers should still share.
			module["api/api.go"] += "\n// Prefix introduces a //line directive.\nconst Prefix = \"//line \"\n"
			first, second := writeWorktree(t, module), writeWorktree(t, module)

			before := settle(t)
			openSession(t, t.Context(), e, first).workload()
			afterFirst := settle(t)
			openSession(t, t.Context(), e, second).workload()
			afterSecond := settle(t)

			firstChecks := afterFirst.SyntaxChecks - before.SyntaxChecks
			secondChecks := afterSecond.SyntaxChecks - afterFirst.SyntaxChecks
			binds := afterSecond.SharedBinds - afterFirst.SharedBinds
			t.Logf("%s: first worktree %d syntax checks, %d import checks, %d analysis runs; second worktree %d syntax checks, %d binds, %d import checks, %d analysis runs",
				name, firstChecks, afterFirst.ImportChecks-before.ImportChecks, afterFirst.AnalysisRuns-before.AnalysisRuns,
				secondChecks, binds, afterSecond.ImportChecks-afterFirst.ImportChecks, afterSecond.AnalysisRuns-afterFirst.AnalysisRuns)
			c.Assert(firstChecks >= 3, qt.IsTrue, qt.Commentf("the first worktree checked %d packages", firstChecks))
			if sharing {
				c.Assert(secondChecks, qt.Equals, int64(0))
				c.Assert(binds >= 3, qt.IsTrue, qt.Commentf("%d binds", binds))
			} else {
				c.Assert(secondChecks >= 3, qt.IsTrue, qt.Commentf("%d checks", secondChecks))
				c.Assert(binds, qt.Equals, int64(0))
			}
		})
	}
}

// lintSource has an analyzer finding with a suggested fix.
const lintSource = "package lint\n\n// Tail drops the first element.\nfunc Tail(s []int) []int { return s[1:len(s)] }\n"

// A syntax check in an unrelated branch is extra work even when navigation
// stays correct. Two packages (model and use) import api. A fourth, quiet,
// imports nothing. Keep every session open and query saved files only.
func TestSharingBoundsSyntaxChecksAcrossWorktrees(t *testing.T) {
	c := qt.New(t)
	e := prototypeEngine(t, true)
	files := uniqueModule(with(sharedModule, "quiet/value.go", "package quiet\nconst Value = 7\n"))
	change := func(file, old, replacement string) map[string]string {
		c.Assert(files[file], qt.Contains, old)
		return with(files, file, strings.Replace(files[file], old, replacement, 1))
	}
	before := settle(t)
	for _, test := range []struct {
		name                 string
		module               map[string]string
		minChecks, maxChecks int64
	}{
		{"initial", files, 4, 4},
		{"identical", files, 0, 0},
		{"leaf body", change("use/use.go", "* 2", "* 3"), 1, 1},
		{"dependency body", change("api/api.go", "return 42", "return 43"), 1, 3},
		{"dependency API", change("api/api.go", "Answer()", "Answer(_ ...int)"), 1, 3},
		{"original after edits", files, 0, 0},
	} {
		s := openSession(t, t.Context(), e, writeWorktree(t, test.module))
		locations := s.definition("use/use.go", test.module["use/use.go"], "api.Answer()", len("api."))
		c.Assert(locations, qt.HasLen, 1)
		c.Assert(locations[0].URI, qt.Equals, s.uri("api/api.go"))
		for _, path := range []string{"use/use.go", "api/api.go", "model/model.go", "quiet/value.go"} {
			var report struct {
				Items []struct{ Severity int }
			}
			c.Assert(json.Unmarshal([]byte(s.pullDiagnostics(path)), &report), qt.IsNil)
			for _, diagnostic := range report.Items {
				c.Assert(diagnostic.Severity, qt.Not(qt.Equals), 1, qt.Commentf("%s: %s", test.name, path))
			}
		}

		after := settle(t)
		checks, parses := after.SyntaxChecks-before.SyntaxChecks, after.Parses-before.Parses
		t.Logf("%s: %d syntax checks, %d import checks, %d parses", test.name, checks, after.ImportChecks-before.ImportChecks, parses)
		c.Assert(test.minChecks <= checks && checks <= test.maxChecks, qt.IsTrue,
			qt.Commentf("%s: got %d checks, want %d..%d", test.name, checks, test.minChecks, test.maxChecks))
		if test.maxChecks == 0 {
			c.Assert(parses, qt.Equals, int64(0))
			c.Assert(after.ImportChecks, qt.Equals, before.ImportChecks)
		}
		before = after
	}
}

// analyze reports the analyzer diagnostics of lint/lint.go and the files
// that their quick fixes edit.
func (s *session) analyze() (messages string, edited []string) {
	s.t.Helper()
	c := qt.New(s.t)
	data, err := os.ReadFile(filepath.Join(s.root, "lint", "lint.go"))
	c.Assert(err, qt.IsNil)
	s.open("lint/lint.go", string(data))
	var report struct {
		Items []json.RawMessage `json:"items"`
	}
	c.Assert(json.Unmarshal(s.call("textDocument/diagnostic", map[string]any{"textDocument": map[string]string{"uri": s.uri("lint/lint.go")}}), &report), qt.IsNil)
	for _, item := range report.Items {
		messages += string(item) + "\n"
	}
	// Code actions match the diagnostics that the server published.
	deadline := time.Now().Add(requestDeadline)
	for !strings.Contains(strings.Join(s.wire.published()[s.uri("lint/lint.go")], "\n"), "unneeded: len(s)") {
		if time.Now().After(deadline) {
			s.t.Fatalf("no analyzer diagnostics published for %s", s.root)
		}
		time.Sleep(50 * time.Millisecond)
	}
	var actions []struct {
		Edit struct {
			DocumentChanges []struct {
				TextDocument location `json:"textDocument"`
			} `json:"documentChanges"`
		} `json:"edit"`
	}
	c.Assert(json.Unmarshal(s.call("textDocument/codeAction", map[string]any{
		"textDocument": map[string]string{"uri": s.uri("lint/lint.go")},
		"range":        map[string]any{"start": map[string]int{"line": 0, "character": 0}, "end": map[string]int{"line": 4, "character": 0}},
		"context":      map[string]any{"diagnostics": report.Items, "only": []string{"quickfix"}},
	}), &actions), qt.IsNil)
	for _, action := range actions {
		for _, change := range action.Edit.DocumentChanges {
			edited = append(edited, change.TextDocument.URI)
		}
	}
	return messages, edited
}

// The analyzers of identical packages run once: the second worktree reads
// the first worktree's results, and its analyzer diagnostics and fixes name
// its own files. Without sharing, the analyzers run again.
func TestSharingAnalyzesIdenticalWorktreePackagesOnce(t *testing.T) {
	for _, sharing := range []bool{true, false} {
		name := map[bool]string{true: "sharing", false: "no sharing"}[sharing]
		t.Run(name, func(t *testing.T) {
			c := qt.New(t)
			e := prototypeEngine(t, sharing)
			module := uniqueModule(with(sharedModule, "lint/lint.go", lintSource))
			first, second := writeWorktree(t, module), writeWorktree(t, module)

			before := settle(t)
			a := openSession(t, t.Context(), e, first)
			a.workload()
			a.analyze()
			afterFirst := settle(t)
			b := openSession(t, t.Context(), e, second)
			b.workload()
			messages, edited := b.analyze()
			afterSecond := settle(t)

			runs := afterSecond.AnalysisRuns - afterFirst.AnalysisRuns
			t.Logf("%s: first worktree %d analysis runs, %d hits; second worktree %d runs, %d hits", name,
				afterFirst.AnalysisRuns-before.AnalysisRuns, afterFirst.AnalysisHits-before.AnalysisHits,
				runs, afterSecond.AnalysisHits-afterFirst.AnalysisHits)
			c.Assert(afterFirst.AnalysisRuns-before.AnalysisRuns >= 3, qt.IsTrue)
			if sharing {
				c.Assert(runs, qt.Equals, int64(0))
			} else {
				c.Assert(runs >= 3, qt.IsTrue, qt.Commentf("%d runs", runs))
			}
			c.Assert(messages, qt.Contains, "unneeded: len(s)")
			c.Assert(messages, qt.Not(qt.Contains), keeper.FileURI(first))
			c.Assert(edited, qt.Not(qt.HasLen), 0)
			for _, uri := range edited {
				c.Assert(uri, qt.Equals, b.uri("lint/lint.go"))
			}
			published := b.wire.published()
			for uri := range published {
				c.Assert(strings.HasPrefix(uri, keeper.FileURI(second)+"/"), qt.IsTrue, qt.Commentf("published for %s", uri))
			}
		})
	}
}

// Published diagnostics of a shared broken package name the file of the
// worktree that receives them.
func TestSharedDiagnosticsNameTheirWorktree(t *testing.T) {
	c := qt.New(t)
	e := prototypeEngine(t, true)
	broken := with(sharedModule, "broken/broken.go", "package broken\n\nvar _ = missingName\n")
	first, second := writeWorktree(t, broken), writeWorktree(t, broken)
	sessions := []*session{openSession(t, t.Context(), e, first), openSession(t, t.Context(), e, second)}
	for _, s := range sessions {
		s.open("broken/broken.go", broken["broken/broken.go"])
		c.Assert(s.pullDiagnostics("broken/broken.go"), qt.Contains, "missingName")
	}
	for _, s := range sessions {
		deadline := time.Now().Add(requestDeadline)
		for {
			published := s.wire.published()
			if messages := published[s.uri("broken/broken.go")]; len(messages) > 0 && strings.Contains(strings.Join(messages, "\n"), "missingName") {
				for uri := range published {
					c.Assert(strings.HasPrefix(uri, keeper.FileURI(s.root)+"/"), qt.IsTrue, qt.Commentf("published for %s", uri))
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no published diagnostics for %s: %v", s.root, published)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	c.Assert(ReadStats().SharedBinds > 0, qt.IsTrue)
}

// Unsaved buffers stay with their editor: two editors of one worktree with
// different buffers for the same file, a saved-file client of that worktree
// and an editor of a sibling worktree each see only their own content.
func TestSharingKeepsUnsavedBuffersIsolated(t *testing.T) {
	c := qt.New(t)
	e := prototypeEngine(t, true)
	root, sibling := writeWorktree(t, sharedModule), writeWorktree(t, sharedModule)
	editorA, editorB := openSession(t, t.Context(), e, root), openSession(t, t.Context(), e, root)
	saved, siblingEditor := openSession(t, t.Context(), e, root), openSession(t, t.Context(), e, sibling)
	before := ReadStats()
	// The nonce keeps the buffers from matching results of earlier runs.
	nonce := "\n// run " + rand.Text() + "\n"
	bufferA := strings.Replace(sharedModule["api/api.go"], "func Answer()", "func AnswerFromA()", 1) + nonce
	bufferB := strings.Replace(sharedModule["api/api.go"], "func Answer()", "func AnswerFromB()", 1) + nonce
	editorA.open("api/api.go", bufferA)
	editorB.open("api/api.go", bufferB)
	siblingEditor.open("api/api.go", sharedModule["api/api.go"])

	symbols := func(s *session) string {
		return string(s.call("workspace/symbol", map[string]any{"query": "Answer"}))
	}
	cases := []struct {
		session       *session
		sees, notSees []string
	}{
		{editorA, []string{"AnswerFromA"}, []string{"AnswerFromB"}},
		{editorB, []string{"AnswerFromB"}, []string{"AnswerFromA"}},
		{saved, []string{`"Answer"`}, []string{"AnswerFromA", "AnswerFromB"}},
		{siblingEditor, []string{`"Answer"`}, []string{"AnswerFromA", "AnswerFromB"}},
	}
	for _, test := range cases {
		result := symbols(test.session)
		for _, want := range test.sees {
			c.Assert(result, qt.Contains, want, qt.Commentf("%s", test.session.root))
		}
		for _, unwanted := range test.notSees {
			c.Assert(result, qt.Not(qt.Contains), unwanted, qt.Commentf("%s", test.session.root))
		}
	}

	// A use of the renamed function is an error only where the buffer
	// renamed it.
	use := sharedModule["use/use.go"]
	for _, s := range []*session{editorA, editorB, saved, siblingEditor} {
		s.open("use/use.go", use)
	}
	c.Assert(editorA.pullDiagnostics("use/use.go"), qt.Contains, "Answer")
	c.Assert(editorB.pullDiagnostics("use/use.go"), qt.Contains, "Answer")
	c.Assert(saved.pullDiagnostics("use/use.go"), qt.Not(qt.Contains), "undefined")
	c.Assert(siblingEditor.pullDiagnostics("use/use.go"), qt.Not(qt.Contains), "undefined")
	locations := siblingEditor.definition("use/use.go", use, "api.Answer()", len("api."))
	c.Assert(locations, qt.HasLen, 1)
	c.Assert(locations[0].URI, qt.Equals, siblingEditor.uri("api/api.go"))

	// Each editor's buffer of api.go is a package of its own.
	overlayChecks := ReadStats().OverlayChecks - before.OverlayChecks
	c.Assert(overlayChecks >= 2, qt.IsTrue, qt.Commentf("%d checks of packages with unsaved buffers", overlayChecks))
}

// A session attaches to a worktree that is already broken, and a valid
// worktree goes from valid to invalid and back, in buffers and on disk.
// Navigation answers within the request deadline at every step.
func TestSharingRecoversFromBrokenCode(t *testing.T) {
	c := qt.New(t)
	e := prototypeEngine(t, true)
	use := sharedModule["use/use.go"]
	brokenUse := strings.Replace(use, "api.Answer() * 2", "api.Answer() * missingFactor", 1)

	t.Run("cold attach to broken code", func(t *testing.T) {
		s := openSession(t, t.Context(), e, writeWorktree(t, with(sharedModule, "use/use.go", brokenUse)))
		s.open("use/use.go", brokenUse)
		c.Assert(s.pullDiagnostics("use/use.go"), qt.Contains, "missingFactor")
		locations := s.definition("use/use.go", brokenUse, "api.Answer()", len("api."))
		c.Assert(locations, qt.HasLen, 1)
		c.Assert(locations[0].URI, qt.Equals, s.uri("api/api.go"))
	})

	root := writeWorktree(t, sharedModule)
	// A second valid worktree shares the packages the first one changes.
	openSession(t, t.Context(), e, writeWorktree(t, sharedModule)).workload()
	s := openSession(t, t.Context(), e, root)
	s.open("use/use.go", use)
	checkValid := func(text string) {
		t.Helper()
		c.Assert(s.pullDiagnostics("use/use.go"), qt.Not(qt.Contains), "missingFactor")
		locations := s.definition("use/use.go", text, "api.Answer()", len("api."))
		c.Assert(locations, qt.HasLen, 1)
		c.Assert(locations[0].URI, qt.Equals, s.uri("api/api.go"))
	}
	checkBroken := func(text string) {
		t.Helper()
		c.Assert(s.pullDiagnostics("use/use.go"), qt.Contains, "missingFactor")
		locations := s.definition("use/use.go", text, "api.Answer()", len("api."))
		c.Assert(locations, qt.HasLen, 1)
		c.Assert(locations[0].URI, qt.Equals, s.uri("api/api.go"))
	}
	checkValid(use)

	t.Run("unsaved buffer", func(t *testing.T) {
		s.change("use/use.go", 2, brokenUse)
		checkBroken(brokenUse)
		s.change("use/use.go", 3, use)
		checkValid(use)
	})

	t.Run("saved file", func(t *testing.T) {
		s.notify("textDocument/didClose", map[string]any{"textDocument": map[string]string{"uri": s.uri("use/use.go")}})
		path := filepath.Join(root, "use", "use.go")
		save := func(text string) {
			c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
			s.notify("workspace/didChangeWatchedFiles", map[string]any{"changes": []any{map[string]any{"uri": s.uri("use/use.go"), "type": 2}}})
		}
		save(brokenUse)
		checkBroken(brokenUse)
		save(use)
		checkValid(use)
	})
}

// Shared results live only while a session or the retention limits hold
// them. Once the sessions that used them end and retention keeps none, the
// process holds no shared result.
func TestSharedStateIsReleasedWithItsSessions(t *testing.T) {
	c := qt.New(t)
	e := prototypeEngineWith(t, Options{Sharing: true, RetentionBytes: -1})
	module := uniqueModule(sharedModule)
	before := ReadStats()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sessions := []*session{openSession(t, ctx, e, writeWorktree(t, module)), openSession(t, ctx, e, writeWorktree(t, module))}
	for _, s := range sessions {
		s.workload()
	}
	during := settle(t)
	c.Assert(during.SharedBinds > before.SharedBinds, qt.IsTrue, qt.Commentf("%+v", during))
	c.Assert(during.SharedCores > 0, qt.IsTrue)
	c.Assert(during.Retained, qt.Equals, int64(0))

	for _, s := range sessions {
		s.client.Abort()
	}
	cancel()
	deadline := time.Now().Add(time.Minute)
	for {
		runtime.GC()
		stats := ReadStats()
		if stats.SharedCores == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d shared results are still alive after their sessions ended", stats.SharedCores)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
