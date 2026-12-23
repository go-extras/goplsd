package sourceview_test

import (
	"encoding/json"
	"go/build"
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

func newView(t *testing.T, files map[string]string) (*sourceview.View, string) {
	t.Helper()
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
	target := build.Default
	target.GOOS, target.GOARCH, target.BuildTags = "linux", "amd64", []string{"chosen"}
	return &sourceview.View{Root: root, Build: target, MaxFiles: 1000,
		Modules: []sourceview.Module{{Path: "example.com/app", Directory: root, GoMod: filepath.Join(root, "go.mod")}}}, root
}

func ask(t *testing.T, view *sourceview.View, tool string, arguments map[string]any) (string, error) {
	t.Helper()
	c := qt.New(t)
	data, err := json.Marshal(arguments)
	c.Assert(err, qt.IsNil)
	answer, err := view.Call(t.Context(), tool, data)
	if err == nil {
		c.Assert(answer.CanMiss, qt.Not(qt.Equals), "")
	}
	return answer.Text, err
}

func project(t *testing.T) (*sourceview.View, string) {
	t.Helper()
	return newView(t, map[string]string{
		"go.mod": "module example.com/app\n",
		"store/store.go": `// Copyright 2026 Somebody.

// Package store keeps items.
package store

import "fmt"

// Limit bounds a store.
const Limit, hidden = 10, 5

type (
	// Store holds items.
	Store struct {
		Items []string
		inner struct{ Depth int }
	}
	private struct{}
)

// Add appends an item.
func (s *Store) Add(item string) error {
	return fmt.Errorf("body of Add")
}

func (private) Exposed() {}

type Generic[T any] interface{ Get() T }

func (g *List[T]) Push(T) {}

type List[T any] []T
`,
		"store/other.go":         "package store\n\nfunc New() *Store { return helper() }\n",
		"store/helper.go":        "package store\n\n// helper creates a store.\nfunc helper() *Store { return &Store{} }\n",
		"store/store_windows.go": "package store\n\nfunc StoreWindows() {}\n",
		"store/chosen.go":        "//go:build chosen\n\npackage store\n\nfunc StoreChosen() {}\n",
		"store/ignored.go":       "//go:build ignore\n\npackage main\n\nfunc StoreIgnored() {}\n",
		"store/store_test.go":    "package store\n\nfunc TestStore() {}\n",
		"store/external_test.go": "package store_test\n\nfunc TestStoreOutside() { assist() }\n",
		"store/assist_test.go":   "package store_test\n\nfunc assist() {}\n",
		"cmd/main.go":            "package main\n\nimport (\n\t\"fmt\"\n\n\tkeep \"example.com/app/store\"\n)\n\nfunc main() { fmt.Println(keep.New(), keep.Limit) }\n",
		"cmd/broken.go":          "package main\n\nfunc BeforeStore() {}\n\nfunc StoreBroken( {\n",
	})
}

func TestSearchOrdersDeclarations(t *testing.T) {
	c := qt.New(t)
	view, root := project(t)
	text, err := ask(t, view, "go_search", map[string]any{"query": "store"})
	c.Assert(err, qt.IsNil)
	for _, unwanted := range []string{"StoreWindows", "StoreIgnored"} {
		c.Assert(text, qt.Not(qt.Contains), unwanted)
	}
	lines := strings.Split(text, "\n")
	c.Assert(lines[0], qt.Equals, "Top symbol matches:")
	c.Assert(lines[1], qt.Equals, "\tStore (Struct in `"+filepath.Join(root, "store", "store.go")+"`)")
	// The file with this function does not parse completely.
	c.Assert(lines[2], qt.Contains, "\tStoreBroken (Function in ")
	for _, wanted := range []string{"\tStore.Add (Method", "\tBeforeStore (Function", "\tStoreChosen (Function", "\tStore.Items (Field", "\tStore.inner.Depth (Field", "\tTestStoreOutside (Function"} {
		c.Assert(text, qt.Contains, wanted)
	}
	// Tests come after other declarations of the same quality.
	c.Assert(strings.Index(text, "StoreChosen") < strings.Index(text, "TestStore"), qt.IsTrue)

	for query, wanted := range map[string]string{
		"store.New":                 "\tstore.New (Function",
		"Store.Add":                 "\tstore.Store.Add (Method",
		"example.com/app/store.New": "\texample.com/app/store.New (Function",
		"list push":                 "\tList.Push (Method",
		"Generic Get":               "\tGeneric.Get (Method",
		"'limit$":                   "\tLimit (Constant",
		"main.main":                 "\tmain.main (Function",
	} {
		text, err := ask(t, view, "go_search", map[string]any{"query": query})
		c.Assert(err, qt.IsNil)
		c.Assert(strings.HasPrefix(text, "Top symbol matches:\n"+wanted), qt.IsTrue, qt.Commentf("%s: %s", query, text))
	}
	text, err = ask(t, view, "go_search", map[string]any{"query": "nothing-like-this"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Equals, "No symbols found.\n")
	_, err = ask(t, view, "go_search", map[string]any{"query": " "})
	c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)
}

func TestPackageAPIShowsExportedDeclarations(t *testing.T) {
	c := qt.New(t)
	view, _ := project(t)
	text, err := ask(t, view, "go_package_api", map[string]any{"packagePaths": []string{"example.com/app/store", "example.com/other"}})
	c.Assert(err, qt.IsNil)
	for _, wanted := range []string{
		"\"example.com/app/store\" (package store)\n", "store.go:\n```go\n// Package store keeps items.\npackage store\n",
		"// Limit bounds a store.\nconst Limit, hidden = 10, 5\n", "// Store holds items.\n\tStore struct {", "// Add appends an item.\nfunc (s *Store) Add(item string) error\n",
		"func (g *List[T]) Push(T)\n", "func StoreChosen()\n", "Not found in the source files of the workspace: example.com/other.",
	} {
		c.Assert(text, qt.Contains, wanted)
	}
	for _, unwanted := range []string{"Copyright", "body of Add", "private", "Exposed", "helper creates", "StoreWindows", "TestStore", "StoreIgnored"} {
		c.Assert(text, qt.Not(qt.Contains), unwanted)
	}
	_, err = ask(t, view, "go_package_api", map[string]any{"packagePaths": []string{"fmt"}})
	c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)
}

func TestFileContextNamesUsedDeclarations(t *testing.T) {
	c := qt.New(t)
	view, root := project(t)
	text, err := ask(t, view, "go_file_context", map[string]any{"file": filepath.Join(root, "store", "other.go")})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "is in package \"example.com/app/store\".")
	c.Assert(text, qt.Contains, "// helper creates a store.\nfunc helper() *Store\n")
	c.Assert(text, qt.Contains, "Store struct {")
	c.Assert(text, qt.Not(qt.Contains), "StoreChosen")
	c.Assert(text, qt.Not(qt.Contains), "func New")

	text, err = ask(t, view, "go_file_context", map[string]any{"file": filepath.Join(root, "cmd", "main.go")})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "(package \"example.com/app/store\")")
	c.Assert(text, qt.Contains, "func New() *Store\n")
	c.Assert(text, qt.Contains, "const Limit")
	c.Assert(text, qt.Contains, "Names used from packages outside the workspace:\n\t\"fmt\": Println\n")

	text, err = ask(t, view, "go_file_context", map[string]any{"file": filepath.Join(root, "store", "external_test.go")})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "func assist()\n")

	for _, file := range []string{filepath.Join(root, "store", "store_windows.go"), filepath.Join(root, "missing.go"), filepath.Join(root, "go.mod"), "cmd/main.go"} {
		_, err = ask(t, view, "go_file_context", map[string]any{"file": file})
		c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer, qt.Commentf("%s", file))
	}
}

func TestOnlyHarmlessToolsHaveAPartialAnswer(t *testing.T) {
	c := qt.New(t)
	view, root := project(t)
	c.Assert(sourceview.Tools(), qt.DeepEquals, []string{"go_file_context", "go_package_api", "go_search", "go_workspace"})
	text, err := ask(t, view, "go_workspace", nil)
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Equals, "The `"+root+"` directory uses Go modules, with the following main modules:\n\t"+filepath.Join(root, "go.mod")+" (module example.com/app)\n")
	for _, tool := range []string{"go_diagnostics", "go_rename_symbol", "go_symbol_references", "go_vulncheck"} {
		_, err := ask(t, view, tool, map[string]any{"file": filepath.Join(root, "cmd", "main.go"), "symbol": "main"})
		c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)
	}
}
