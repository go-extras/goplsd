package sourceview_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

// The engine answers these calls with an error that does not name the reason,
// or with nothing.
func TestSupplementExplainsAWrongCall(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		"go.mod":              "module example.com/app\n",
		"README.md":           "# App\n",
		"store/store.go":      "package store\n\nimport (\n\t\"fmt\"\n\n\tlog \"example.com/app/internal/journal\"\n)\n\ntype Set struct{}\n\nfunc (Set) Encode() { fmt.Println(log.Name) }\n\nfunc Open() {}\n",
		"store/plan9.go":      "//go:build plan9\n\npackage store\n",
		"internal/journal.go": "package internal\n",
		"cache/store/a.go":    "package store\n",
		"cache/store.go":      "package cache\n",
		"testdata/a.go":       "package a\n",
	})
	tree := &savedTree{t: t}
	tree.scan(root)
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	refused := sourceview.Outcome{Failed: true}
	symbol := func(name string) map[string]any { return map[string]any{"file": "store/store.go", "symbol": name} }
	for _, test := range []struct {
		name      string
		tool      string
		arguments map[string]any
		outcome   sourceview.Outcome
		want      string
	}{{
		name: "missing file", tool: "go_file_context", arguments: map[string]any{"file": "store.go"}, outcome: refused,
		want: "`" + in("store.go") + "` does not exist.\nFiles of the project with this name:\n\t" + in("cache/store.go") + "\n\t" + in("store/store.go") + "\n",
	}, {
		name: "directory", tool: "go_diagnostics", arguments: map[string]any{"files": []string{"store/store.go", in("store")}}, outcome: refused,
		want: "`" + in("store") + "` is a directory, and this tool needs a Go file.\ngo_package_api describes the package \"example.com/app/store\".\n",
	}, {
		name: "directory without a package", tool: "go_diagnostics", arguments: map[string]any{"files": []string{"."}}, outcome: refused,
		want: "`" + root + "` is a directory, and this tool needs a Go file.\n",
	}, {
		name: "other file", tool: "go_file_context", arguments: map[string]any{"file": in("README.md")}, outcome: refused,
		want: "`" + in("README.md") + "` is not a Go file.\n",
	}, {
		name: "ignored file", tool: "go_file_context", arguments: map[string]any{"file": in("testdata/a.go")}, outcome: refused,
		want: "`" + in("testdata/a.go") + "` belongs to no package of this project. Go ignores directories named testdata and names that begin with a dot or an underscore, and a directory with a go.mod file is another module.\n",
	}, {
		name: "file with another problem", tool: "go_file_context", arguments: map[string]any{"file": in("store/store.go")}, outcome: refused,
	}, {
		name: "answered", tool: "go_file_context", arguments: map[string]any{"file": in("testdata/a.go")},
	}, {
		name: "directory as an import path", tool: "go_package_api", arguments: map[string]any{"packagePaths": []string{"./store", "fmt"}},
		outcome: sourceview.Outcome{Texts: []string{"\"fmt\" (package fmt)\n"}},
		want: "\tstore/plan9.go, selected with GOOS=plan9\n" +
			"\"./store\" is not an import path. The package in this directory is \"example.com/app/store\".\n",
	}, {
		name: "directory with an answer", tool: "go_package_api", arguments: map[string]any{"packagePaths": []string{"store", in("store")}},
		outcome: sourceview.Outcome{Texts: []string{"\"example.com/app/store\" (package store)\n"}},
		want:    "\tstore/plan9.go, selected with GOOS=plan9\n\tstore/plan9.go, selected with GOOS=plan9\n",
	}, {
		name: "unknown package", tool: "go_package_api", arguments: map[string]any{"packagePaths": []string{"example.com/lib/store", "example.com/none"}},
		want: "Neither the project nor its dependencies have a package \"example.com/lib/store\".\n" +
			"Packages of the project with a similar path:\n\t\"example.com/app/cache/store\"\n\t\"example.com/app/store\"\n" +
			"Neither the project nor its dependencies have a package \"example.com/none\".\n",
	}, {
		name: "method without its type", tool: "go_symbol_references", arguments: symbol("encode"), outcome: refused,
		want: "In the build for linux/amd64, the package \"example.com/app/store\" declares no symbol \"encode\".\nIt declares these symbols with a similar name. Paths are relative to " + filepath.ToSlash(root) + "\n\tSet.Encode (method) store/store.go:11\n",
	}, {
		name: "some of several symbols", tool: "go_symbol_references", arguments: symbol("encode|Elsewhere|Other|store.Open"),
		outcome: sourceview.Outcome{Texts: []string{"encode: failed to resolve name \"encode\"\nElsewhere: References: 1 in 1 files\nOther: The object has 1 references.\nstore.Open: failed to resolve name \"store\"\n"}},
		want: "encode: In the build for linux/amd64, the package \"example.com/app/store\" declares no symbol \"encode\".\nIt declares these symbols with a similar name. Paths are relative to " + filepath.ToSlash(root) + "\n\tSet.Encode (method) store/store.go:11\n" +
			"store.Open: In its own package, the name of this symbol is \"Open\".\n",
	}, {
		name: "several symbols without an answer for each", tool: "go_symbol_references", arguments: symbol("Open|store.Open"), outcome: refused,
		want: "store.Open: In its own package, the name of this symbol is \"Open\".\n",
	}, {
		name: "several symbols of a missing file", tool: "go_symbol_references", arguments: map[string]any{"file": "none.go", "symbol": "encode|Open"}, outcome: refused,
		want: "`" + in("none.go") + "` does not exist.\n",
	}, {
		name: "several symbols of a dependency", tool: "go_symbol_references", arguments: map[string]any{"file": in("testdata/a.go"), "symbol": "encode|Open"},
		outcome: sourceview.Outcome{Texts: []string{"encode: failed to resolve name \"encode\"\nOpen: References: 1 in 1 files\n"}},
	}, {
		name: "unknown symbol", tool: "go_rename_symbol", arguments: symbol("Close"), outcome: refused,
		want: "In the build for linux/amd64, the package \"example.com/app/store\" declares no symbol \"Close\".\ngo_search finds the symbols of all packages.\n",
	}, {
		name: "unknown symbol without a file", tool: "go_symbol_references", arguments: map[string]any{"symbol": "Close"}, outcome: refused,
	}, {
		name: "source of an unknown method", tool: "go_symbol_source", arguments: map[string]any{"file": "store/store.go", "symbols": []string{"example.com/app/store.Set.Close"}}, outcome: refused,
		want: "In the build for linux/amd64, the package \"example.com/app/store\" declares no symbol \"Set.Close\".\nSet declares these fields and methods. Paths are relative to " + filepath.ToSlash(root) + "\n\tSet.Encode (method) store/store.go:11\n",
	}, {
		name: "source of a similar name", tool: "go_symbol_source", arguments: map[string]any{"file": "store/store.go", "symbols": []string{"(*Set).EncodeAll", "Set.Encode"}}, outcome: refused,
		want: "In the build for linux/amd64, the package \"example.com/app/store\" declares no symbol \"Set.EncodeAll\".\nIt declares these symbols with a similar name. Paths are relative to " + filepath.ToSlash(root) + "\n\tSet.Encode (method) store/store.go:11\n",
	}, {
		name: "source of a known name", tool: "go_symbol_source", arguments: map[string]any{"file": "store/store.go", "symbols": []string{"Close"}},
	}, {
		name: "callers of an unknown function", tool: "go_call_hierarchy", arguments: symbol("Close"), outcome: refused,
		want: "In the build for linux/amd64, the package \"example.com/app/store\" declares no symbol \"Close\".\ngo_search finds the symbols of all packages.\n",
	}, {
		name: "own package name", tool: "go_symbol_references", arguments: symbol("store.Open"), outcome: refused,
		want: "In its own package, the name of this symbol is \"Open\".\n",
	}, {
		name: "own import path", tool: "go_symbol_references", arguments: symbol("example.com/app/store.Set.Encode"), outcome: refused,
		want: "In its own package, the name of this symbol is \"Set.Encode\".\n",
	}, {
		name: "other import path", tool: "go_symbol_references", arguments: symbol("example.com/app/cache.Get"), outcome: refused,
		want: "Name a symbol of another package as this file does, for example \"json.Decoder\", or give a file of the package that declares it.\n",
	}, {
		name: "symbol of an import", tool: "go_rename_symbol", arguments: symbol("log.Name"), outcome: refused,
	}, {
		name: "right symbol with another problem", tool: "go_rename_symbol", arguments: symbol("Set.Encode"), outcome: refused,
	}} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			arguments, err := json.Marshal(test.arguments)
			c.Assert(err, qt.IsNil)
			got, err := files.Supplement(t.Context(), tree.read, test.tool, arguments, test.outcome)
			c.Assert(err, qt.IsNil)
			text := got.Text
			if test.tool == "go_package_api" {
				// Files outside the build have tests of their own.
				if _, after, found := strings.Cut(text, "leaves out these files of the package. "); found {
					_, text, _ = strings.Cut(after, "\n")
				}
			}
			c.Assert(text, qt.Equals, test.want)
		})
	}
}

// The engine blames the form of a name that goplsd has completed itself.
func TestMissingNameReplacesTheErrorOfTheEngine(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	view, root := newView(t, map[string]string{"go.mod": "module example.com/app\n", "store/store.go": "package store\n\nfunc Open() {}\n"})
	tree := &savedTree{t: t}
	tree.scan(root)
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	missing := "The package \"example.com/app/store\" declares no symbol \"Shut\".\n"
	for _, test := range []struct {
		name, said, symbol, want string
		replaces                 bool
	}{
		{name: "hyphen in the import path", said: "\"symbol\" failed to parse: 1:12: expected operand, found 'go'", symbol: "Shut", want: missing + "go_search finds the symbols of all packages.\n", replaces: true},
		{name: "long import path", said: "invalid qualified symbol: expected a.b or a.b.c", symbol: "Shut", want: missing + "go_search finds the symbols of all packages.\n", replaces: true},
		{name: "similar names elsewhere", said: "failed to resolve name \"Shut\". Similar names:\n- door.Shut door/door.go:7", symbol: "Shut", want: missing + "Similar names:\n- door.Shut door/door.go:7\n", replaces: true},
		{name: "another error", said: "the project is gone", symbol: "Shut", want: missing + "go_search finds the symbols of all packages.\n"},
		{name: "wrong form", said: "\"symbol\" failed to parse: 1:6: expected ')', found 'EOF'", symbol: "Shut("},
		{name: "known name", said: "failed to resolve name \"Open\"", symbol: "Open"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			arguments, err := json.Marshal(map[string]any{"file": "store/store.go", "symbols": []string{test.symbol}})
			c.Assert(err, qt.IsNil)
			got, err := files.Supplement(t.Context(), tree.read, "go_symbol_source", arguments, sourceview.Outcome{Failed: true, Texts: []string{test.said}})
			c.Assert(err, qt.IsNil)
			c.Assert(got.Text, qt.Equals, test.want)
			c.Assert(got.Replaces, qt.Equals, test.replaces)
		})
	}
}
