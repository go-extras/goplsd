package editor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestMapLSPURIsPreservesOpaquePayloadsAndIDs(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	short := "file:///C:/RUNNER~1/api.go"
	long := "file:///C:/runneradmin/api.go"
	raw := []byte(`{"id":9007199254740993,"params":{"textDocument":{"uri":"` + short + `","text":"` + short + `"},"data":{"uri":"` + short + `"},"changes":[{"uri":"` + short + `"}]}}`)
	rewrite := func(uri string) string { return strings.Replace(uri, short, long, 1) }
	mapped, err := mapLSPURIs(raw, rewrite)
	c.Assert(err, qt.IsNil)
	c.Assert(string(mapped), qt.Contains, `"id":9007199254740993`)
	c.Assert(string(mapped), qt.Contains, `"text":"`+short+`"`)
	c.Assert(string(mapped), qt.Contains, `"data":{"uri":"`+short+`"}`)
	c.Assert(strings.Count(string(mapped), long), qt.Equals, 2)
	raw = []byte(`{"result":{"changes":{"` + short + `":[]}}}`)
	mapped, err = mapLSPURIs(raw, rewrite)
	c.Assert(err, qt.IsNil)
	c.Assert(string(mapped), qt.Contains, `"changes":{"`+long+`":[]}`)
}

func TestMapLSPURIsPreservesExactStringIDEncoding(t *testing.T) {
	for _, test := range []struct {
		name string
		id   string
	}{
		{name: "escaped unicode and control", id: `"request\u0031\u000a"`},
		{name: "literal HTML characters", id: `"request<>&"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			raw := []byte(`{"jsonrpc":"2.0","id":` + test.id + `,"result":{"uri":"file:///C:/SHORT~1/api.go"}}`)
			mapped, err := mapLSPURIs(raw, func(uri string) string { return strings.ReplaceAll(uri, "SHORT~1", "Long Directory") })
			c.Assert(err, qt.IsNil)
			var message struct{ ID json.RawMessage }
			c.Assert(json.Unmarshal(mapped, &message), qt.IsNil)
			c.Assert(string(message.ID), qt.Equals, test.id)
			c.Assert(string(mapped), qt.Contains, "Long Directory")
		})
	}
}

func TestMapLSPURIsIncludesAuditedNativeCommandArguments(t *testing.T) {
	for _, command := range []string{"gopls.add_import", "gopls.modify_tags", "gopls.list_imports"} {
		t.Run(command, func(t *testing.T) {
			c := qt.New(t)
			short := "file:///C:/SHORT~1/api.go"
			long := "file:///C:/long/api.go"
			raw := encoded(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "workspace/executeCommand", "params": map[string]any{"command": command, "arguments": []any{map[string]any{"URI": short}}}})
			mapped, err := mapLSPURIs(raw, func(uri string) string { return strings.ReplaceAll(uri, short, long) })
			c.Assert(err, qt.IsNil)
			c.Assert(string(mapped), qt.Contains, `"URI":"`+long+`"`)
		})
	}
}

func TestMapLSPURIsLeavesConfigurationAndUnknownNativeFieldsOpaque(t *testing.T) {
	c := qt.New(t)
	short := "file:///C:/SHORT~1/api.go"
	long := "file:///C:/long/api.go"
	raw := encoded(t, map[string]any{"params": map[string]any{
		"textDocument":          map[string]any{"uri": short},
		"initializationOptions": map[string]any{"uri": short},
		"settings":              map[string]any{"uri": short},
		"data":                  map[string]any{"URI": short},
		"custom":                map[string]any{"URI": short},
		"command":               "custom.command", "arguments": []any{map[string]any{"URI": short}},
	}})
	mapped, err := mapLSPURIs(raw, func(uri string) string { return strings.ReplaceAll(uri, short, long) })
	c.Assert(err, qt.IsNil)
	c.Assert(strings.Count(string(mapped), long), qt.Equals, 1)
	c.Assert(strings.Count(string(mapped), short), qt.Equals, 5)
}

func TestNativeURIKeepsTheNameOfALinkedFile(t *testing.T) {
	c := qt.New(t)
	f, link, target := linkedProxy(t)
	s := f.session
	c.Assert(s.nativeURI(watch.PathURI(link)), qt.Equals, watch.PathURI(link))

	// Aliases of the directory and links inside the module are still resolved.
	alias := filepath.Join(t.TempDir(), "alias")
	c.Assert(os.Symlink(filepath.Dir(link), alias), qt.IsNil)
	aliased := watch.PathURI(filepath.Join(alias, filepath.Base(link)))
	c.Assert(s.nativeURI(aliased), qt.Equals, watch.PathURI(link))
	c.Assert(s.clientURIs[watch.PathURI(link)], qt.Equals, aliased)
	own, inside := filepath.Join(filepath.Dir(link), "own.go"), filepath.Join(filepath.Dir(link), "inside.go")
	c.Assert(os.WriteFile(own, []byte("package source\n"), 0o600), qt.IsNil)
	c.Assert(os.Symlink("own.go", inside), qt.IsNil)
	snapshot, err := watch.Scan(t.Context(), s.watchOptions)
	c.Assert(err, qt.IsNil)
	s.inventory = snapshot
	c.Assert(s.nativeURI(watch.PathURI(inside)), qt.Equals, watch.PathURI(own))
	c.Assert(s.nativeURI(watch.PathURI(target)), qt.Equals, watch.PathURI(target))
}

func TestWindowsWorkspaceFoldersCallbackReturnsNativePath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows URI adapter requires the native filesystem")
	}
	c := qt.New(t)
	f := proxy(t)
	root := f.session.spec.Root
	alias := strings.ToUpper(root)
	actual, err := os.Stat(root)
	c.Assert(err, qt.IsNil)
	other, err := os.Stat(alias)
	if err != nil || !os.SameFile(actual, other) || root == alias {
		t.Skip("native filesystem has no case alias for this temporary root")
	}
	id := json.RawMessage(`"folders\u0031<>&"`)
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": id, "method": "workspace/workspaceFolders"})
	callback := receive(t, f.editor, f.editorReader)
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": callback.ID, "result": []any{map[string]any{"uri": watch.PathURI(alias), "name": "workspace"}}})
	response := receive(t, f.backend, f.backendReader)
	var folders []struct{ URI string }
	c.Assert(json.Unmarshal(response.Result, &folders), qt.IsNil)
	c.Assert(folders, qt.HasLen, 1)
	c.Assert(folders[0].URI, qt.Equals, watch.PathURI(root))
}
