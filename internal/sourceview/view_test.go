package sourceview_test

import (
	"encoding/json"
	"fmt"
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
	header := "Symbols that contain the query, the best first. Paths are relative to " + filepath.ToSlash(root)
	c.Assert(lines[0], qt.Equals, header)
	c.Assert(lines[1], qt.Matches, `\tStore \(struct\) store/store\.go:[0-9]+`)
	// The file with this function does not parse completely.
	c.Assert(lines[2], qt.Contains, "\tStoreBroken (function) cmd/broken.go:5")
	for _, wanted := range []string{"\tStore.Add (method)", "\tBeforeStore (function)", "\tStoreChosen (function)", "\tStore.Items (field)", "\tStore.inner.Depth (field)"} {
		c.Assert(text, qt.Contains, wanted)
	}
	c.Assert(text, qt.Not(qt.Contains), "TestStore")
	c.Assert(strings.HasSuffix(text, "\nLeft out: _test.go files. Set include_tests to search them.\n"), qt.IsTrue)
	text, err = ask(t, view, "go_search", map[string]any{"query": "store", "include_tests": true})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "\tTestStoreOutside (function)")
	c.Assert(text, qt.Not(qt.Contains), "Left out")
	// Tests come after other declarations of the same quality.
	c.Assert(strings.Index(text, "StoreChosen") < strings.Index(text, "TestStore"), qt.IsTrue)
	// Without another match, the answer has the tests.
	text, err = ask(t, view, "go_search", map[string]any{"query": "assist"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Equals, header+"\n\tassist (function) store/assist_test.go:3\n")

	for query, wanted := range map[string]string{
		"store.New":                 "\tstore.New (function)",
		"Store.Add":                 "\tstore.Store.Add (method)",
		"example.com/app/store.New": "\texample.com/app/store.New (function)",
		"list push":                 "\tList.Push (method)",
		"Generic Get":               "\tGeneric.Get (method)",
		"'limit$":                   "\tLimit (constant)",
		"main.main":                 "\tmain.main (function)",
	} {
		text, err := ask(t, view, "go_search", map[string]any{"query": query})
		c.Assert(err, qt.IsNil)
		c.Assert(strings.HasPrefix(text, header+"\n"+wanted), qt.IsTrue, qt.Commentf("%s: %s", query, text))
	}
	text, err = ask(t, view, "go_search", map[string]any{"query": "nothing-like-this"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Equals, "No symbols found.\n")
	_, err = ask(t, view, "go_search", map[string]any{"query": " "})
	c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)
}

func TestPackageAPIShowsExportedDeclarations(t *testing.T) {
	c := qt.New(t)
	view, root := project(t)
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
	// The directory of a package also names it.
	for _, directory := range []string{"store", "./store/", filepath.Join(root, "store")} {
		same, err := ask(t, view, "go_package_api", map[string]any{"packagePaths": []string{directory, "example.com/other"}})
		c.Assert(err, qt.IsNil)
		c.Assert(same, qt.Equals, text, qt.Commentf("%s", directory))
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

	text, err = ask(t, view, "go_file_context", map[string]any{"file": "cmd/main.go"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "Referenced declarations from store/store.go (package \"example.com/app/store\")")
	c.Assert(text, qt.Contains, "func New() *Store\n")
	c.Assert(text, qt.Contains, "const Limit")
	c.Assert(text, qt.Contains, "Names used from packages outside the workspace:\n\tfmt: Println\n")

	text, err = ask(t, view, "go_file_context", map[string]any{"file": filepath.Join(root, "store", "external_test.go")})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "func assist()\n")

	for _, file := range []string{filepath.Join(root, "store", "store_windows.go"), filepath.Join(root, "missing.go"), filepath.Join(root, "go.mod"), "main.go"} {
		_, err = ask(t, view, "go_file_context", map[string]any{"file": file})
		c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer, qt.Commentf("%s", file))
	}
}

func TestOnlyHarmlessToolsHaveAPartialAnswer(t *testing.T) {
	c := qt.New(t)
	view, root := project(t)
	c.Assert(sourceview.Tools(), qt.DeepEquals, []string{
		"go_call_hierarchy", "go_file_context", "go_package_api", "go_search", "go_symbol_references", "go_symbol_source", "go_workspace",
	})
	text, err := ask(t, view, "go_workspace", nil)
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Equals, "The `"+root+"` directory uses Go modules, with the following main modules:\n\t"+filepath.Join(root, "go.mod")+" (module example.com/app)\n")
	for _, tool := range []string{"go_diagnostics", "go_rename_symbol", "go_vulncheck"} {
		_, err := ask(t, view, tool, map[string]any{"file": filepath.Join(root, "cmd", "main.go"), "symbol": "main"})
		c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)
	}
}

func TestAnswersFollowTheBuildAndTheImports(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		"go.mod":          "module example.com/app\n",
		"kit/native.go":   "package kit\n\n// #include <stdio.h>\nimport \"C\"\n\nfunc FromCgo() {}\n",
		"kit/fast.go":     "//go:build amd64.v3\n\npackage kit\n\nfunc FromFast() {}\n",
		"kit/kit.go":      "package kit\n\n// The text \"C\" is not an import.\nfunc Make() {}\n\nfunc hidden() {}\n",
		"kit/states.go":   "package kit\n\nconst (\n\t_ = iota\n\tready\n\trunning\n)\n",
		"kit/user.go":     "package kit\n\nvar state = running\n",
		"cmd/main.go":     "package main\n\nimport . \"example.com/app/kit\"\n\nfunc main() { Make(); hidden() }\n\nfunc hidden() {}\n",
		"other/go.mod":    "module example.com/other\n",
		"other/other.go":  "package other\n",
		"kit/skipped.txt": "",
	})
	exported := func() string {
		t.Helper()
		text, err := ask(t, view, "go_package_api", map[string]any{"packagePaths": []string{"example.com/app/kit"}})
		c.Assert(err, qt.IsNil)
		return text
	}
	view.Build.CgoEnabled, view.Build.ToolTags = false, []string{"amd64.v1"}
	c.Assert(exported(), qt.Contains, "func Make()")
	c.Assert(exported(), qt.Not(qt.Contains), "From")
	view.Build.CgoEnabled, view.Build.ToolTags = true, []string{"amd64.v1", "amd64.v2", "amd64.v3"}
	c.Assert(exported(), qt.Contains, "func FromCgo()")
	c.Assert(exported(), qt.Contains, "func FromFast()")

	text, err := ask(t, view, "go_file_context", map[string]any{"file": "cmd/main.go"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "func Make()\n")
	c.Assert(text, qt.Not(qt.Contains), "func hidden()")
	text, err = ask(t, view, "go_file_context", map[string]any{"file": "kit/user.go"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "const (\n\t_ = iota\n\tready\n\trunning\n)\n")

	for _, dir := range []string{root, ".", "kit/.."} {
		_, err = ask(t, view, "go_workspace", map[string]any{"dir": dir})
		c.Assert(err, qt.IsNil, qt.Commentf("%s", dir))
	}
	_, err = ask(t, view, "go_workspace", map[string]any{"dir": "other"})
	c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)
}

func TestLongSourcesAreNotLeftOutSilently(t *testing.T) {
	c := qt.New(t)
	long := strings.Repeat("x", 1<<20)
	view, _ := newView(t, map[string]string{
		"go.mod":       "module example.com/app\n",
		"big/a.go":     "package big\n\nfunc First() {}\n",
		"big/b.go":     "package big\n\nconst Text = `" + long + "`\n",
		"huge/huge.go": "package huge\n\nfunc Huge() {}\n\n//" + strings.Repeat(long, 16) + "\n",
	})
	answer, err := view.Call(t.Context(), "go_package_api", json.RawMessage(`{"packagePaths":["example.com/app/big"]}`))
	c.Assert(err, qt.IsNil)
	c.Assert(len(answer.Text) < 1<<20, qt.IsTrue)
	c.Assert(answer.Text, qt.Contains, "func First()")
	c.Assert(answer.Text, qt.Contains, "The rest is omitted")
	c.Assert(answer.CanMiss, qt.Not(qt.Contains), "cannot read")

	answer, err = view.Call(t.Context(), "go_search", json.RawMessage(`{"query":"Huge"}`))
	c.Assert(err, qt.IsNil)
	c.Assert(answer.Text, qt.Equals, "No symbols found.\n")
	c.Assert(answer.CanMiss, qt.Contains, "everything in files that goplsd cannot read or that are larger than 16 MiB")
}

func TestPackageAboveTheLimitIsNamed(t *testing.T) {
	c := qt.New(t)
	files := map[string]string{
		"go.mod":         "module example.com/app\n",
		"small/small.go": "package small\n\nfunc Small() {}\n",
		"main.go":        "package main\n\nimport \"example.com/app/huge\"\n\nfunc main() { huge.F0() }\n",
	}
	padding := strings.Repeat("//"+strings.Repeat("x", 1<<20)+"\n", 14)
	for i := range 5 {
		files[fmt.Sprintf("huge/f%d.go", i)] = fmt.Sprintf("package huge\n\nfunc F%d() {}\n\n%s", i, padding)
	}
	view, root := newView(t, files)
	text, err := ask(t, view, "go_package_api", map[string]any{"packagePaths": []string{"example.com/app/huge", "example.com/app/small"}})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "func Small()")
	c.Assert(text, qt.Contains, "Too large to show before the project is loaded: example.com/app/huge.")
	c.Assert(text, qt.Not(qt.Contains), "Not found")
	text, err = ask(t, view, "go_package_api", map[string]any{"packagePaths": []string{"./huge", "./small"}})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "Too large to show before the project is loaded: example.com/app/huge.")
	_, err = ask(t, view, "go_package_api", map[string]any{"packagePaths": []string{"example.com/app/huge"}})
	c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)

	data, err := json.Marshal(map[string]string{"file": filepath.Join(root, "main.go")})
	c.Assert(err, qt.IsNil)
	answer, err := view.Call(t.Context(), "go_file_context", data)
	c.Assert(err, qt.IsNil)
	c.Assert(answer.CanMiss, qt.Contains, "packages with more than 64 MiB of source files")
}
