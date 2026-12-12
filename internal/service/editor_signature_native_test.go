package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
)

type signatureTextEdit struct {
	Range struct {
		Start struct{ Line, Character int } `json:"start"`
		End   struct{ Line, Character int } `json:"end"`
	} `json:"range"`
	NewText string `json:"newText"`
}

type signatureEdit struct {
	DocumentChanges []struct {
		TextDocument struct {
			URI     string `json:"uri"`
			Version *int32 `json:"version"`
		} `json:"textDocument"`
		Edits []signatureTextEdit `json:"edits"`
	} `json:"documentChanges"`
}

// apply returns each changed document and its version, keyed by file name: on
// Windows, gopls may spell a closed file's directory differently from the
// fixture's short temporary path. The fixture is ASCII, so UTF-16 columns are
// byte columns.
func (e signatureEdit) apply(t *testing.T, before map[string]string) (map[string]string, map[string]int32) {
	t.Helper()
	after, versions := make(map[string]string), make(map[string]int32)
	for _, change := range e.DocumentChanges {
		name := path.Base(change.TextDocument.URI)
		text, ok := before[name]
		if !ok {
			t.Fatalf("edit for unexpected document %s", change.TextDocument.URI)
		}
		offset := func(line, character int) int {
			start := 0
			for range line {
				start += strings.IndexByte(text[start:], '\n') + 1
			}
			return start + character
		}
		edits := slices.Clone(change.Edits)
		slices.SortStableFunc(edits, func(a, b signatureTextEdit) int {
			return offset(b.Range.Start.Line, b.Range.Start.Character) - offset(a.Range.Start.Line, a.Range.Start.Character)
		})
		for _, edit := range edits {
			start, end := offset(edit.Range.Start.Line, edit.Range.Start.Character), offset(edit.Range.End.Line, edit.Range.End.Character)
			text = text[:start] + edit.NewText + text[end:]
		}
		after[name] = text
		if change.TextDocument.Version != nil {
			versions[name] = *change.TextDocument.Version
		}
	}
	return after, versions
}

// openSignatureEditor is an editor that resolves code-action edits lazily.
func openSignatureEditor(t *testing.T, ctx context.Context, f *editorFixture, name string) *keeper.Client {
	t.Helper()
	client, initialized := openLazyEditor(t, ctx, f, name, func(conn net.Conn) net.Conn { return conn })
	// Both refactorings are advertised only because the backend's import step
	// stays inside the managed environment.
	qt.New(t).Assert(string(initialized), qt.Contains, `"gopls.change_signature"`)
	return client
}

// openLazyEditor opens an initialized editor whose connection passes through
// wrap. It returns the initialize result.
func openLazyEditor(t *testing.T, ctx context.Context, f *editorFixture, name string, wrap func(net.Conn) net.Conn) (*keeper.Client, json.RawMessage) {
	t.Helper()
	c := qt.New(t)
	conn, err := Dial(ctx, f.runtimeDir)
	c.Assert(err, qt.IsNil)
	c.Assert(conn.SetDeadline(time.Now().Add(60*time.Second)), qt.IsNil)
	c.Assert(json.NewEncoder(conn).Encode(Request{Version: 1, Operation: "lsp", Selection: bridge.Selection{Root: f.root}, ClientName: name}), qt.IsNil)
	reader := bufio.NewReaderSize(conn, bridge.MaxFrame+1)
	line, err := reader.ReadBytes('\n')
	c.Assert(err, qt.IsNil)
	var ack Response
	c.Assert(json.Unmarshal(line, &ack), qt.IsNil)
	c.Assert(ack.Error, qt.IsNil)
	c.Assert(conn.SetDeadline(time.Time{}), qt.IsNil)
	client, err := keeper.New(wrap(&bufferedConnection{Conn: conn, reader: reader}), keeper.Options{Identity: contract.Identity{ContextID: "signature-editor", BackendEpoch: 1}, Root: f.root})
	c.Assert(err, qt.IsNil)
	ownFixtureCleanup(t, client.Abort)
	var initialized json.RawMessage
	err = client.Call(ctx, "initialize", map[string]any{
		"processId": os.Getpid(), "clientInfo": map[string]any{"name": name},
		"rootUri": keeper.FileURI(f.root), "workspaceFolders": []map[string]string{{"uri": keeper.FileURI(f.root), "name": name}},
		"capabilities": map[string]any{
			"window":    map[string]any{"workDoneProgress": true},
			"workspace": map[string]any{"configuration": true, "workspaceFolders": true, "applyEdit": true, "workspaceEdit": map[string]any{"documentChanges": true}},
			"textDocument": map[string]any{"codeAction": map[string]any{"dataSupport": true, "resolveSupport": map[string]any{"properties": []string{"edit"}},
				"codeActionLiteralSupport": map[string]any{"codeActionKind": map[string]any{"valueSet": []string{"quickfix", "refactor", "refactor.rewrite", "source"}}}}},
		},
		"initializationOptions": map[string]any{"verboseWorkDoneProgress": true},
	}, &initialized)
	// The public keeper error combines RPC, transport, and context failures.
	// Log only error types and flags because backend messages may contain paths.
	cause := err
	for next := errors.Unwrap(cause); next != nil; next = errors.Unwrap(cause) {
		cause = next
	}
	var transport *net.OpError
	c.Assert(err, qt.IsNil, qt.Commentf("initialize cause=%T eof=%t closed=%t deadline=%t network=%t",
		cause, errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed),
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded), errors.As(err, &transport)))
	c.Assert(client.Notify(ctx, "initialized", map[string]any{}), qt.IsNil)
	c.Assert(client.AwaitInitialLoad(ctx), qt.IsNil)
	waitEditor(t, ctx, f.s, name)
	return client, initialized
}

func TestNativeEditorSignatureRefactorings(t *testing.T) {
	runEditorSignatureRefactorings(t, editorFixtureSetup{})
}

// The embedded engine with package sharing applies the same edits under the
// same guards.
func TestEngineEditorSignatureRefactorings(t *testing.T) {
	runEditorSignatureRefactorings(t, editorFixtureSetup{embedded: true, sharing: true})
}

func runEditorSignatureRefactorings(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), setup)
	// The proxy sends gopls canonical long paths. The replace directive must
	// name the dependency the same way, or gopls knows dep.go under a Windows
	// short path that no request can reach.
	dependency, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	files := map[string]string{
		filepath.Join(dependency, "go.mod"): "module example.com/dependency\n\ngo 1.26.11\n",
		filepath.Join(dependency, "dep.go"): "package dependency\n\nfunc Helper(unused, kept int) int {\n\treturn kept\n}\n",
		filepath.Join(f.root, "go.mod"): "module example.com/editorfixture\n\ngo 1.26.11\n\nrequire example.com/dependency v0.0.0\n\n" +
			"replace example.com/dependency => " + filepath.ToSlash(dependency) + "\n",
		filepath.Join(f.root, "signature.go"): "package fixture\n\nimport \"bytes\"\n\nfunc Target(unused *bytes.Buffer, kept int) int {\n\treturn kept\n}\n",
		filepath.Join(f.root, "caller.go"): "package fixture\n\nimport \"example.com/dependency\"\n\n" +
			"func Caller() int {\n\treturn Target(nil, 1) + dependency.Helper(2, 3)\n}\n",
	}
	for file, text := range files {
		c.Assert(os.WriteFile(file, []byte(text), 0o600), qt.IsNil)
	}
	client := openSignatureEditor(t, ctx, f, "signature editor")
	const declaringName, callerName = "signature.go", "caller.go"
	declaring := keeper.FileURI(filepath.Join(f.root, declaringName))
	unsaved := files[filepath.Join(f.root, declaringName)] + "\nfunc local() int {\n\treturn Target(nil, 2)\n}\n"
	c.Assert(client.Notify(ctx, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": declaring, "languageId": "go", "version": 2, "text": unsaved}}), qt.IsNil)
	before := map[string]string{declaringName: unsaved, callerName: files[filepath.Join(f.root, callerName)]}
	want := map[string]string{
		declaringName: "package fixture\n\nfunc Target(kept int) int {\n\treturn kept\n}\n\nfunc local() int {\n\treturn Target(2)\n}\n",
		callerName:    "package fixture\n\nimport \"example.com/dependency\"\n\nfunc Caller() int {\n\treturn Target(1) + dependency.Helper(2, 3)\n}\n",
	}
	unused := map[string]any{"start": map[string]int{"line": 4, "character": 12}, "end": map[string]int{"line": 4, "character": 18}}
	location := map[string]any{"uri": declaring, "range": unused}
	execute := func(command string, args map[string]any) func() (json.RawMessage, error) {
		return func() (json.RawMessage, error) {
			var result json.RawMessage
			err := client.Call(ctx, "workspace/executeCommand", map[string]any{"command": command, "arguments": []any{args}}, &result)
			return result, err
		}
	}
	lazy := func(kind string) func() (json.RawMessage, error) {
		return func() (json.RawMessage, error) {
			var actions []json.RawMessage
			if err := client.Call(ctx, "textDocument/codeAction", map[string]any{"textDocument": map[string]any{"uri": declaring}, "range": unused,
				"context": map[string]any{"diagnostics": []any{}, "only": []string{kind}}}, &actions); err != nil {
				return nil, err
			}
			c.Assert(actions, qt.HasLen, 1, qt.Commentf("%s", kind))
			c.Assert(string(actions[0]), qt.Contains, `"data"`)
			c.Assert(string(actions[0]), qt.Not(qt.Contains), `"edit"`)
			var resolved struct {
				Edit json.RawMessage `json:"edit"`
			}
			if err := client.Call(ctx, "codeAction/resolve", actions[0], &resolved); err != nil {
				return nil, err
			}
			return resolved.Edit, nil
		}
	}
	// Moving a parameter keeps the import, which the step must not drop.
	moved := map[string]string{
		declaringName: "package fixture\n\nimport \"bytes\"\n\nfunc Target(kept int, unused *bytes.Buffer) int {\n\treturn kept\n}\n\nfunc local() int {\n\treturn Target(2, nil)\n}\n",
		callerName:    "package fixture\n\nimport \"example.com/dependency\"\n\nfunc Caller() int {\n\treturn Target(1, nil) + dependency.Helper(2, 3)\n}\n",
	}
	for _, entry := range []struct {
		name string
		run  func() (json.RawMessage, error)
		want map[string]string
	}{
		{"change_signature", execute("gopls.change_signature", map[string]any{"Location": location, "NewParams": []any{1}, "ResolveEdits": true}), want},
		{"unusedparams fix", execute("gopls.apply_fix", map[string]any{"Fix": "unusedparams", "Location": location, "ResolveEdits": true}), want},
		{"lazy remove action", lazy("refactor.rewrite.removeUnusedParam"), want},
		{"lazy move action", lazy("refactor.rewrite.moveParamRight"), moved},
		{"signature rename", func() (json.RawMessage, error) {
			var result json.RawMessage
			err := client.Call(ctx, "textDocument/rename", map[string]any{"textDocument": map[string]any{"uri": declaring},
				"position": map[string]int{"line": 4, "character": 0}, "newName": "func(kept int) int"}, &result)
			return result, err
		}, want},
	} {
		raw, err := entry.run()
		c.Assert(err, qt.IsNil, qt.Commentf("%s: %v", entry.name, errors.Unwrap(err)))
		var edit signatureEdit
		c.Assert(json.Unmarshal(raw, &edit), qt.IsNil, qt.Commentf("%s: %s", entry.name, raw))
		after, versions := edit.apply(t, before)
		c.Assert(after, qt.DeepEquals, entry.want, qt.Commentf("%s", entry.name))
		// The unsaved buffer keeps its version precondition for the initiating editor.
		c.Assert(versions[declaringName], qt.Equals, int32(2), qt.Commentf("%s", entry.name))
	}

	// gopls marks the unopened caller with version 0. An ordinary rename takes the
	// same path, so it is checked here as well.
	var renamed json.RawMessage
	c.Assert(client.Call(ctx, "textDocument/rename", map[string]any{"textDocument": map[string]any{"uri": declaring},
		"position": map[string]int{"line": 4, "character": 6}, "newName": "Renamed"}, &renamed), qt.IsNil)
	var rename signatureEdit
	c.Assert(json.Unmarshal(renamed, &rename), qt.IsNil)
	after, _ := rename.apply(t, before)
	c.Assert(after[callerName], qt.Contains, "return Renamed(nil, 1)")

	refused := func(name, method string, params any, cause string) {
		t.Helper()
		err := client.Call(ctx, method, params, new(json.RawMessage))
		c.Assert(err, qt.IsNotNil, qt.Commentf("%s", name))
		c.Assert(errors.Unwrap(err), qt.IsNotNil, qt.Commentf("%s: %v", name, err))
		c.Assert(errors.Unwrap(err).Error(), qt.Contains, cause, qt.Commentf("%s", name))
	}
	// Without ResolveEdits the backend asks the initiating editor to apply the
	// validated edit. This scripted editor declines, and nothing is written.
	refused("applyEdit callback", "workspace/executeCommand", map[string]any{"command": "gopls.change_signature",
		"arguments": []any{map[string]any{"Location": location, "NewParams": []any{1}}}}, "does not apply edits")
	// A signature in a replaced dependency would edit a file outside the
	// registered edit roots. The whole proposal is refused.
	dependencyURI := keeper.FileURI(filepath.Join(dependency, "dep.go"))
	refused("dependency edit", "workspace/executeCommand", map[string]any{"command": "gopls.change_signature",
		"arguments": []any{map[string]any{"Location": map[string]any{"uri": dependencyURI, "range": map[string]any{
			"start": map[string]int{"line": 2, "character": 12}, "end": map[string]int{"line": 2, "character": 18}}}, "NewParams": []any{1}, "ResolveEdits": true}}},
		"workspace/version validation")
	refused("new parameter", "workspace/executeCommand", map[string]any{"command": "gopls.change_signature",
		"arguments": []any{map[string]any{"Location": location, "NewParams": []any{0, 1, "extra int"}, "ResolveEdits": true}}}, "adding new parameters")
	c.Assert(client.Notify(ctx, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": declaring, "version": 3},
		"contentChanges": []map[string]string{{"text": unsaved + "\nvar broken = missing\n"}}}), qt.IsNil)
	refused("type error", "workspace/executeCommand", map[string]any{"command": "gopls.apply_fix",
		"arguments": []any{map[string]any{"Fix": "unusedparams", "Location": location, "ResolveEdits": true}}}, "type errors")
	c.Assert(client.Notify(ctx, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": declaring, "version": 4},
		"contentChanges": []map[string]string{{"text": unsaved}}}), qt.IsNil)

	// After the failures the session still proposes, with the current version.
	raw, err := execute("gopls.change_signature", map[string]any{"Location": location, "NewParams": []any{1}, "ResolveEdits": true})()
	c.Assert(err, qt.IsNil, qt.Commentf("%v", errors.Unwrap(err)))
	var edit signatureEdit
	c.Assert(json.Unmarshal(raw, &edit), qt.IsNil)
	after, versions := edit.apply(t, before)
	c.Assert(after, qt.DeepEquals, want)
	c.Assert(versions[declaringName], qt.Equals, int32(4))

	// The broker proposes; it never applies or saves.
	for file, text := range files {
		// #nosec G304 -- file is a fixture inside this test's owned temporary directories.
		data, err := os.ReadFile(file)
		c.Assert(err, qt.IsNil)
		c.Assert(string(data), qt.Equals, text, qt.Commentf("%s", file))
	}
	closeRefactoringEditor(t, ctx, client)
}

// Refactoring can leave compiler or analyzer work to join during shutdown.
// Use the editor protocol with its own deadline after exercising the edits.
func closeRefactoringEditor(t *testing.T, parent context.Context, client *keeper.Client) {
	t.Helper()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	c.Assert(client.Call(ctx, "shutdown", nil, nil), qt.IsNil)
	c.Assert(client.Notify(ctx, "exit", nil), qt.IsNil)
}
