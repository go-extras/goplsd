package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
)

// recordingConnection keeps the bytes the editor reads, so a test can inspect
// server requests that the keeper answers on its own.
type recordingConnection struct {
	net.Conn
	mu       sync.Mutex
	received bytes.Buffer
}

func (c *recordingConnection) Read(data []byte) (int, error) {
	n, err := c.Conn.Read(data)
	c.mu.Lock()
	c.received.Write(data[:n])
	c.mu.Unlock()
	return n, err
}

// applyEdits returns the edit of every workspace/applyEdit request that
// reached the editor. The keeper declines each of them.
func (c *recordingConnection) applyEdits(t *testing.T) []extractEdit {
	t.Helper()
	c.mu.Lock()
	reader := bufio.NewReader(bytes.NewReader(bytes.Clone(c.received.Bytes())))
	c.mu.Unlock()
	var edits []extractEdit
	for {
		// The recorded stream may end inside a frame the keeper is still reading.
		body, err := lspwire.Read(reader)
		if err != nil {
			return edits
		}
		var message struct {
			Method string `json:"method"`
			Params struct {
				Edit extractEdit `json:"edit"`
			} `json:"params"`
		}
		qt.New(t).Assert(json.Unmarshal(body, &message), qt.IsNil)
		if message.Method == "workspace/applyEdit" {
			edits = append(edits, message.Params.Edit)
		}
	}
}

type extractEdit struct {
	DocumentChanges []struct {
		Kind         string `json:"kind"`
		URI          string `json:"uri"`
		TextDocument struct {
			URI     string `json:"uri"`
			Version *int32 `json:"version"`
		} `json:"textDocument"`
		Edits []signatureTextEdit `json:"edits"`
	} `json:"documentChanges"`
}

// check verifies the native sequence: edit the source, create a new file,
// then fill it. It returns the edited source, the new file's name and content,
// and the source version precondition.
func (e extractEdit) check(t *testing.T, sourceName, source string) (string, string, string, int32) {
	t.Helper()
	c := qt.New(t)
	c.Assert(e.DocumentChanges, qt.HasLen, 3)
	edit, create, fill := e.DocumentChanges[0], e.DocumentChanges[1], e.DocumentChanges[2]
	c.Assert(path.Base(edit.TextDocument.URI), qt.Equals, sourceName)
	c.Assert(edit.TextDocument.Version, qt.IsNotNil)
	c.Assert(create.Kind, qt.Equals, "create")
	c.Assert(fill.Kind, qt.Equals, "")
	c.Assert(fill.TextDocument.URI, qt.Equals, create.URI)
	// gopls marks the new file as a disk file without an editor buffer.
	c.Assert(fill.TextDocument.Version, qt.IsNotNil)
	c.Assert(*fill.TextDocument.Version, qt.Equals, int32(0))
	name := path.Base(create.URI)
	textEdit := func(change any) signatureEdit {
		raw, err := json.Marshal(map[string]any{"documentChanges": []any{change}})
		c.Assert(err, qt.IsNil)
		var result signatureEdit
		c.Assert(json.Unmarshal(raw, &result), qt.IsNil)
		return result
	}
	edited, _ := textEdit(edit).apply(t, map[string]string{sourceName: source})
	created, _ := textEdit(fill).apply(t, map[string]string{name: ""})
	return edited[sourceName], name, created[name], *edit.TextDocument.Version
}

func TestNativeEditorExtractToNewFile(t *testing.T) {
	runEditorExtractToNewFile(t, editorFixtureSetup{})
}

// The embedded engine with package sharing applies the same edits under the
// same guards.
func TestEngineEditorExtractToNewFile(t *testing.T) {
	runEditorExtractToNewFile(t, editorFixtureSetup{embedded: true, sharing: true})
}

func runEditorExtractToNewFile(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), setup)
	// The replaced dependency is outside the edit roots. See the signature test
	// for why its path must be canonical.
	dependency, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	const sourceName = "decls.go"
	files := map[string]string{
		filepath.Join(dependency, "go.mod"): "module example.com/dependency\n\ngo 1.26.11\n",
		filepath.Join(dependency, "dep.go"): "package dependency\n\nfunc Helper() int { return 1 }\n\nfunc Other() int { return 2 }\n",
		filepath.Join(f.root, "go.mod"): "module example.com/editorfixture\n\ngo 1.26.11\n\nrequire example.com/dependency v0.0.0\n\n" +
			"replace example.com/dependency => " + filepath.ToSlash(dependency) + "\n",
		filepath.Join(f.root, "uses.go"): "package fixture\n\nimport \"example.com/dependency\"\n\nvar _ = dependency.Helper\n",
		filepath.Join(f.root, sourceName): "package fixture\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\n" +
			"func ExtractKeep() string { return fmt.Sprint(1) }\n\n" +
			"func ExtractMoved(s string) string {\n\treturn strings.ToUpper(s)\n}\n",
	}
	for file, text := range files {
		c.Assert(os.WriteFile(file, []byte(text), 0o600), qt.IsNil)
	}
	var recording *recordingConnection
	client, initialized := openLazyEditor(t, ctx, f, "extract editor", func(conn net.Conn) net.Conn {
		recording = &recordingConnection{Conn: conn}
		return recording
	})
	c.Assert(string(initialized), qt.Contains, `"gopls.extract_to_new_file"`)
	source := keeper.FileURI(filepath.Join(f.root, sourceName))
	unsaved := files[filepath.Join(f.root, sourceName)] + "\nfunc ExtractUnsaved() string { return ExtractMoved(\"x\") }\n"
	c.Assert(client.Notify(ctx, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": source, "languageId": "go", "version": 2, "text": unsaved}}), qt.IsNil)
	moved := map[string]any{"start": map[string]int{"line": 9, "character": 0}, "end": map[string]int{"line": 11, "character": 1}}

	// The editor offers the action, and running it reaches the editor as one
	// validated applyEdit request. This scripted editor declines it.
	var actions []struct {
		Command struct {
			Command   string `json:"command"`
			Arguments []any  `json:"arguments"`
		} `json:"command"`
	}
	c.Assert(client.Call(ctx, "textDocument/codeAction", map[string]any{"textDocument": map[string]any{"uri": source}, "range": moved,
		"context": map[string]any{"diagnostics": []any{}, "only": []string{"refactor.extract.toNewFile"}}}, &actions), qt.IsNil)
	c.Assert(actions, qt.HasLen, 1)
	c.Assert(actions[0].Command.Command, qt.Equals, "gopls.extract_to_new_file")
	declined := func(name string, arguments []any) {
		t.Helper()
		err := client.Call(ctx, "workspace/executeCommand", map[string]any{"command": "gopls.extract_to_new_file", "arguments": arguments}, new(json.RawMessage))
		c.Assert(err, qt.IsNotNil, qt.Commentf("%s", name))
		c.Assert(errors.Unwrap(err), qt.IsNotNil, qt.Commentf("%s: %v", name, err))
		c.Assert(errors.Unwrap(err).Error(), qt.Contains, "does not apply edits", qt.Commentf("%s", name))
	}
	declined("from the unsaved buffer", actions[0].Command.Arguments)
	edits := recording.applyEdits(t)
	c.Assert(edits, qt.HasLen, 1)
	edited, newName, created, version := edits[0].check(t, sourceName, unsaved)
	c.Assert(version, qt.Equals, int32(2))
	c.Assert(newName, qt.Equals, "extractmoved.go")
	// gopls removes the import spec and leaves formatting to the editor.
	c.Assert(edited, qt.Equals, "package fixture\n\nimport (\n\t\"fmt\"\n\t\n)\n\n"+
		"func ExtractKeep() string { return fmt.Sprint(1) }\n\n"+
		"func ExtractUnsaved() string { return ExtractMoved(\"x\") }\n")
	c.Assert(created, qt.Equals, "package fixture\n\nimport (\n\t\"strings\"\n)\n\n"+
		"func ExtractMoved(s string) string {\n\treturn strings.ToUpper(s)\n}\n")

	// A later buffer change moves the version precondition with it.
	changed := unsaved + "\nfunc ExtractLater() int { return 3 }\n"
	c.Assert(client.Notify(ctx, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": source, "version": 3},
		"contentChanges": []map[string]string{{"text": changed}}}), qt.IsNil)
	declined("after a buffer change", actions[0].Command.Arguments)
	edits = recording.applyEdits(t)
	c.Assert(edits, qt.HasLen, 2)
	edited, newName, _, version = edits[1].check(t, sourceName, changed)
	c.Assert(version, qt.Equals, int32(3))
	c.Assert(newName, qt.Equals, "extractmoved.go")
	c.Assert(edited, qt.Contains, "func ExtractLater() int { return 3 }")
	c.Assert(edited, qt.Not(qt.Contains), "func ExtractMoved")

	// Extracting from the replaced dependency would create a file outside the
	// edit roots. The broker refuses the whole proposal, and the editor never
	// receives it.
	other := map[string]any{"uri": keeper.FileURI(filepath.Join(dependency, "dep.go")), "range": map[string]any{
		"start": map[string]int{"line": 4, "character": 0}, "end": map[string]int{"line": 4, "character": 29}}}
	err = client.Call(ctx, "workspace/executeCommand", map[string]any{"command": "gopls.extract_to_new_file", "arguments": []any{other}}, new(json.RawMessage))
	c.Assert(err, qt.IsNotNil)
	c.Assert(errors.Unwrap(err), qt.IsNotNil, qt.Commentf("%v", err))
	c.Assert(errors.Unwrap(err).Error(), qt.Contains, "workspace/version validation")
	c.Assert(recording.applyEdits(t), qt.HasLen, 2)

	// The broker proposes; it never applies or saves.
	for file, text := range files {
		// #nosec G304 -- file is a fixture inside this test's owned temporary directories.
		data, err := os.ReadFile(file)
		c.Assert(err, qt.IsNil)
		c.Assert(string(data), qt.Equals, text, qt.Commentf("%s", file))
	}
	for _, name := range []string{filepath.Join(f.root, "extractmoved.go"), filepath.Join(dependency, "other.go")} {
		_, err := os.Lstat(name)
		c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	}
	closeRefactoringEditor(t, ctx, client)
}
