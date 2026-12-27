package sourceview_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

func codeAt(position, code string) string { return position + "\n```go\n" + code + "```\n" }

func TestSourceShowsDeclarationsByName(t *testing.T) {
	view, root := project(t)
	const store = "\t// Store holds items.\n\tStore struct {\n\t\tItems []string\n\t\tinner struct{ Depth int }\n\t}\n"
	const methods = "Methods in store.go: Add:21\n"
	add := codeAt("store/store.go:20-23", "// Add appends an item.\nfunc (s *Store) Add(item string) error {\n\treturn fmt.Errorf(\"body of Add\")\n}\n")
	for _, test := range []struct {
		name, file string
		symbols    []string
		want       string
	}{
		{name: "method", symbols: []string{"Store.Add"}, want: add + "\n"},
		{name: "printed method", symbols: []string{"(*store.Store).Add"}, want: add + "\n"},
		{name: "method without its type", symbols: []string{"Add"}, want: add + "\n"},
		{name: "import path", symbols: []string{"example.com/app/store.Store.Add"}, want: add + "\n"},
		{name: "end of the import path", symbols: []string{"app/store.Store.Add"}, want: add + "\n"},
		{name: "type in a group", symbols: []string{"Store"}, want: codeAt("store/store.go:12-16", store) + methods + "\n"},
		{name: "field", symbols: []string{"Store.Items"}, want: codeAt("store/store.go:12-16", store) + "\n"},
		{name: "field and its type", symbols: []string{"Store.Items", "Store", "store.Store"}, want: codeAt("store/store.go:12-16", store) + "\nstore/store.go:12-16\n" + methods + "\n"},
		{name: "constant", symbols: []string{"Limit"}, want: codeAt("store/store.go:8-9", "// Limit bounds a store.\nconst Limit, hidden = 10, 5\n") + "\n"},
		{
			name: "several", symbols: []string{"New", "store.New", "helper", "Println"},
			want: codeAt("store/other.go:3", "func New() *Store { return helper() }\n") + "\n" +
				codeAt("store/helper.go:3-4", "// helper creates a store.\nfunc helper() *Store { return &Store{} }\n") + "\n" +
				"Not found in the source files of the workspace: Println.\n",
		},
		{name: "file with a syntax error", symbols: []string{"BeforeStore"}, want: codeAt("cmd/broken.go:3", "func BeforeStore() {}\n") + "\n"},
		{name: "selected file", symbols: []string{"StoreChosen", "StoreWindows"}, want: codeAt("store/chosen.go:5", "func StoreChosen() {}\n") + "\nNot found in the source files of the workspace: StoreWindows.\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": test.symbols, "file": test.file})
			c.Assert(err, qt.IsNil)
			c.Assert(text, qt.Equals, "Paths are relative to "+filepath.ToSlash(root)+"\n\n"+test.want)
		})
	}
	for _, symbols := range [][]string{{"fmt.Println"}, {}, {" "}, make([]string, 21)} {
		_, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": symbols})
		qt.New(t).Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)
	}
}

func TestSourceOfAnAmbiguousName(t *testing.T) {
	c := qt.New(t)
	files := map[string]string{"go.mod": "module example.com/app\n", "a/run_test.go": "package a\n\nfunc Run() {}\n"}
	for _, pkg := range []string{"a", "b", "c", "d"} {
		files[pkg+"/"+pkg+".go"] = fmt.Sprintf("package %[1]s\n\ntype T struct{}\n\nfunc (T) Close() {}\n\nfunc Only%[1]s() {}\n", pkg)
	}
	files["a/more.go"] = "package a\n\ntype Close int\n\nfunc Same() {}\n"
	files["b/more.go"] = "package b\n\nfunc Same() {}\n"
	lots, listed := "package lots\n", ""
	for i := range 11 {
		lots += fmt.Sprintf("\ntype t%02d struct{ Lots int }\n", i)
		listed += fmt.Sprintf("\tlots.t%02d.Lots (field) lots/lots.go:%d\n", i, 2*i+3)
	}
	files["lots/lots.go"] = lots
	for _, pkg := range []string{"a", "b", "c", "d"} {
		files[pkg+"/huge.go"] = "package " + pkg + "\n\nconst Huge = \"" + strings.Repeat("x", 64<<10) + "\"\n"
		files[pkg+"/long.go"] = "package " + pkg + "\n\nfunc Long() {\n" + strings.Repeat("\t// "+strings.Repeat("x", 100)+"\n", 20) + "}\n"
	}
	view, _ := newView(t, files)
	source := func(arguments map[string]any) string {
		t.Helper()
		text, err := ask(t, view, "go_symbol_source", arguments)
		c.Assert(err, qt.IsNil)
		_, text, _ = strings.Cut(text, "\n\n")
		return text
	}
	c.Assert(source(map[string]any{"symbols": []string{"Lots"}}), qt.Equals, "Lots is ambiguous. Qualify it with the package path and the type:\n"+listed+"\n")
	c.Assert(source(map[string]any{"symbols": []string{"Long"}}), qt.Equals, "Long is ambiguous. Qualify it with the package path and the type:\n"+
		"\ta.Long (function) a/long.go:3\n\tb.Long (function) b/long.go:3\n\tc.Long (function) c/long.go:3\n\td.Long (function) d/long.go:3\n\n")
	c.Assert(source(map[string]any{"symbols": []string{"Huge"}}), qt.Equals, "Huge is ambiguous. Qualify it with the package path and the type:\n"+
		"\ta.Huge (constant) a/huge.go:3\n\tb.Huge (constant) b/huge.go:3\n\tc.Huge (constant) c/huge.go:3\n\td.Huge (constant) d/huge.go:3\n\n")
	// More of them are shown if they are small.
	structs := ""
	for _, pkg := range []string{"a", "b", "c", "d"} {
		structs += codeAt(pkg+"/"+pkg+".go:3", "type T struct{}\n") + "Methods in " + pkg + ".go: Close:5\n\n"
	}
	c.Assert(source(map[string]any{"symbols": []string{"T"}}), qt.Equals, structs)
	// A few declarations are shorter than another call.
	c.Assert(source(map[string]any{"symbols": []string{"Same"}}), qt.Equals, codeAt("a/more.go:5", "func Same() {}\n")+"\n"+codeAt("b/more.go:3", "func Same() {}\n")+"\n")
	// A type goes before methods with its name.
	c.Assert(source(map[string]any{"symbols": []string{"Close"}}), qt.Equals, codeAt("a/more.go:3", "type Close int\n")+"\n"+
		"Other symbols have the name Close:\n\ta.T.Close (method) a/a.go:5\n\tb.T.Close (method) b/b.go:5\n\tc.T.Close (method) c/c.go:5\n\td.T.Close (method) d/d.go:5\n\n")
	c.Assert(source(map[string]any{"symbols": []string{"T"}, "file": "c/c.go"}), qt.Equals, codeAt("c/c.go:3", "type T struct{}\n")+"Methods in c.go: Close:5\n\n")
	c.Assert(source(map[string]any{"symbols": []string{"d.T"}, "file": "c/c.go"}), qt.Equals, codeAt("d/d.go:3", "type T struct{}\n")+"Methods in d.go: Close:5\n\n")
}

// The imports of a file decide which package a name means.
func TestSourceOfAnImport(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		"go.mod":               "module example.com/app\n",
		"a/store/store.go":     "package store\n\nfunc New() {}\n",
		"b/store/store.go":     "package store\n\nfunc New() {}\n",
		"b/store/w_windows.go": "package store\n\nfunc Win() {}\n",
		"a/store/w_windows.go": "package store\n\nfunc Win() {}\n",
		"cmd/plain.go":         "package main\n\nimport \"example.com/app/b/store\"\n\nvar _ = store.New\n",
		"cmd/main.go":          "package main\n\nimport (\n\t_ \"example.com/app/a/store\"\n\tkeep \"example.com/app/b/store\"\n)\n\nfunc main() { keep.New() }\n",
	})
	source := codeAt("b/store/store.go:3", "func New() {}\n") + "\n"
	for file, name := range map[string]string{"cmd/main.go": "keep", "cmd/plain.go": "store"} {
		text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{name + ".New"}, "file": file})
		c.Assert(err, qt.IsNil)
		_, text, _ = strings.Cut(text, "\n\n")
		c.Check(text, qt.Equals, source)
	}
	// Without the file, the name can mean both.
	text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"store.New"}})
	c.Assert(err, qt.IsNil)
	c.Check(strings.Count(text, "func New() {}"), qt.Equals, 2)
	// The name means nothing in other files.
	for _, file := range []string{"", "a/store/store.go"} {
		_, err = ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"keep.New"}, "file": file})
		c.Check(err, qt.ErrorIs, sourceview.ErrNoAnswer)
	}

	tree := &savedTree{t: t}
	tree.scan(root)
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	for file, name := range map[string]string{"cmd/main.go": "keep.Win", "cmd/plain.go": "store.Win"} {
		arguments, err := json.Marshal(map[string]any{"symbols": []string{name}, "file": file})
		c.Assert(err, qt.IsNil)
		got, err := files.Supplement(t.Context(), tree.read, "go_symbol_source", arguments, sourceview.Outcome{Failed: true, Texts: []string{"no symbol " + name + " in the workspace"}})
		c.Assert(err, qt.IsNil)
		c.Assert(got.Partial, qt.IsNotNil)
		c.Check(got.Partial.Text, qt.Contains, codeAt("b/store/w_windows.go:3, selected with GOOS=windows", "func Win() {}\n"))
		c.Check(got.Partial.Text, qt.Not(qt.Contains), "a/store")
	}
}

// The name of a package can differ from its directory, and can also be the
// name of a type or of the tests beside it.
func TestSourceOfAQualifiedName(t *testing.T) {
	files := map[string]string{
		"go.mod":           "module example.com/app\n",
		"go-lib/lib.go":    "package lib\n\ntype T struct{}\n\nfunc (T) Run() {}\n\nfunc Open() {}",
		"go-lib/a_test.go": "package lib_test\n\ntype T struct{}\n\nfunc (T) TestRun() {}\n\nfunc Open() {}\n",
		"other/other.go":   "package other\n\ntype lib struct{}\n\nfunc (lib) Open() {}\n",
	}
	for i := range 45 {
		files[fmt.Sprintf("many/p%02d/p.go", i)] = "package p\n\nfunc Many() {}\n"
	}
	view, _ := newView(t, files)
	for _, test := range []struct {
		name    string
		symbols []string
		want    string
	}{
		{"package name", []string{"lib.T"}, codeAt("go-lib/lib.go:3", "type T struct{}\n") + "Methods in lib.go: Run:5\n\n"},
		{"function and method", []string{"lib.Open"}, codeAt("go-lib/lib.go:7", "func Open() {}\n") + "\n"},
		{
			"tests last", []string{"T"},
			codeAt("go-lib/lib.go:3", "type T struct{}\n") + "Methods in lib.go: Run:5\n\n" +
				codeAt("go-lib/a_test.go:3", "type T struct{}\n") + "Methods in a_test.go: TestRun:5\n\n",
		},
		{
			"repeated", []string{"T.Run", "absent", " absent", ""},
			codeAt("go-lib/lib.go:5", "func (T) Run() {}\n") + "\nNot found in the source files of the workspace: absent.\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": test.symbols})
			c.Assert(err, qt.IsNil)
			_, text, _ = strings.Cut(text, "\n\n")
			c.Assert(text, qt.Equals, test.want)
		})
	}
	c := qt.New(t)
	text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"Many"}})
	c.Assert(err, qt.IsNil)
	c.Assert(strings.Count(text, "\tp.Many (function)"), qt.Equals, 40)
	c.Assert(text, qt.Contains, "\n\t... and 5 more\n")
}

func TestSourceOfLongDeclarations(t *testing.T) {
	c := qt.New(t)
	constants := func(prefix string, count int) string {
		var text strings.Builder
		text.WriteString("const (\n")
		for i := range count {
			fmt.Fprintf(&text, "\t// %[1]s%[2]d is one.\n\t%[1]s%[2]d = %[2]d\n", prefix, i)
		}
		return text.String() + ")\n"
	}
	view, _ := newView(t, map[string]string{
		"go.mod":   "module example.com/app\n",
		"a/few.go": "package a\n\n" + constants("Few", 3),
		"a/a.go":   "package a\n\n" + constants("Many", 50) + "\nfunc Long() {\n" + strings.Repeat("\twork()\n", 500) + "}\n",
		"a/b.go":   "package a\n\nfunc Wide() {\n" + strings.Repeat("\t//"+strings.Repeat("x", 1000)+"\n", 50) + "}\n",
		"a/c.go":   "package a\n\nfunc Wider() {\n" + strings.Repeat("\t//"+strings.Repeat("x", 1000)+"\n", 50) + "}\n",
	})
	text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"Few1"}})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, codeAt("a/few.go:3-10", constants("Few", 3)))
	text, err = ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"Many1"}})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, codeAt("a/a.go:6-7", "\t// Many1 is one.\n\tMany1 = 1\n"))
	text, err = ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"Long"}})
	c.Assert(err, qt.IsNil)
	c.Assert(strings.Count(text, "work()"), qt.Equals, 399)
	c.Assert(text, qt.Contains, "```\nCut. The rest is in the lines 506-607 of the file.\n")
	text, err = ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"Wide", "Wider", "Few1"}})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "a/c.go:3-54\nLeft out, because the answer is long. Ask for it in another call.\n")
	c.Assert(text, qt.Contains, "a/few.go:3-10\n```go\n")
}

func TestSourceListsKeepTheLimits(t *testing.T) {
	c := qt.New(t)
	methods := func(typ string, count, length int) string {
		var text strings.Builder
		text.WriteString("type " + typ + " struct{}\n")
		for i := range count {
			fmt.Fprintf(&text, "\nfunc (%s) M%0*d() {}\n", typ, length, i)
		}
		return text.String()
	}
	files := map[string]string{
		"go.mod":    "module example.com/app\n",
		"a/many.go": "package a\n\n" + methods("Many", 101, 3),
	}
	names := make([]string, 0, 10)
	for i := range 10 {
		name := fmt.Sprintf("T%d", i)
		names = append(names, name)
		files["a/"+name+".go"] = "package a\n\n" + methods(name, 90, 100)
	}
	view, _ := newView(t, files)
	text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"Many"}})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "Methods in many.go: 101\n")

	text, err = ask(t, view, "go_symbol_source", map[string]any{"symbols": names})
	c.Assert(err, qt.IsNil)
	c.Check(len(text) < 61<<10, qt.IsTrue)
	c.Check(text, qt.Contains, "Methods in T4.go: M")
	c.Check(text, qt.Not(qt.Contains), "Methods in T9.go")
	c.Check(text, qt.Contains, "type T9 struct{}")
	c.Check(strings.Count(text, "Some lists are left out, because the answer is long."), qt.Equals, 1)
}

func TestSourceListsOfOtherBuildsKeepTheLimit(t *testing.T) {
	c := qt.New(t)
	files := map[string]string{"go.mod": "module example.com/app\n"}
	names := make([]string, 0, 20)
	for i := range 20 {
		names = append(names, fmt.Sprintf("Name%d", i))
	}
	declarations := "func " + strings.Join(names, "() {}\nfunc ") + "() {}\n"
	for i := range 40 {
		pkg := fmt.Sprintf("p%s%d", strings.Repeat("x", 100), i)
		files[pkg+"/a_windows.go"] = "package " + pkg + "\n\n" + declarations
	}
	view, root := newView(t, files)
	tree := &savedTree{t: t}
	tree.scan(root)
	leftOut, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	arguments, err := json.Marshal(map[string]any{"symbols": names})
	c.Assert(err, qt.IsNil)
	got, err := leftOut.Supplement(t.Context(), tree.read, "go_symbol_source", arguments, sourceview.Outcome{})
	c.Assert(err, qt.IsNil)
	c.Check(len(got.Text) < 61<<10, qt.IsTrue, qt.Commentf("%d", len(got.Text)))
	c.Check(got.Text, qt.Contains, ".Name0 (function)")
	c.Check(got.Text, qt.Not(qt.Contains), ".Name19 (function)")
	c.Check(strings.Count(got.Text, "Some lists are left out, because the answer is long."), qt.Equals, 1)
}

func TestSourceOfATypeInAnotherBuild(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		"go.mod":                "module example.com/app\n",
		"win/win_windows.go":    "package win\n\ntype Win struct{}\n\nfunc (Win) Close() {}\n",
		"win/more.go":           "package win\n\nfunc (*Win) Open() {}\n",
		"win/other_darwin.go":   "package win\n\nfunc (Other) Close() {}\n",
		"win/a_windows_test.go": "package win\n\nfunc (Win) inTest() {}\n",
	})
	tree := &savedTree{t: t}
	tree.scan(root)
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	got, err := files.Supplement(t.Context(), tree.read, "go_symbol_source", json.RawMessage(`{"symbols":["Win"]}`),
		sourceview.Outcome{Failed: true, Texts: []string{"no symbol Win in the workspace"}})
	c.Assert(err, qt.IsNil)
	c.Assert(got.Partial, qt.IsNotNil)
	c.Check(got.Partial.Text, qt.Contains, codeAt("win/win_windows.go:3, selected with GOOS=windows", "type Win struct{}\n")+
		"Methods in more.go: Open:3\nMethods in win_windows.go, selected with GOOS=windows: Close:5\n")
	c.Check(got.Partial.Text, qt.Not(qt.Contains), "inTest")
}

func TestSourceOfOtherBuilds(t *testing.T) {
	view, tree, root := builds(t)
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	qt.New(t).Assert(err, qt.IsNil)
	paths := "Paths are relative to " + filepath.ToSlash(root) + "\n"
	code := "The build for linux/amd64 leaves out the files with these declarations. " + paths + "\n" +
		codeAt("watch/watch_darwin.go:3, selected with GOOS=darwin", "type darwinSource struct{ Source }\n") + "\n"
	const nowhere = "No other module of the checkout has absent.\n"
	for _, test := range []struct {
		name          string
		symbols       []string
		outcome       sourceview.Outcome
		text, partial string
	}{
		{name: "only there", symbols: []string{"darwinSource"}, outcome: sourceview.Outcome{Failed: true}, partial: code},
		{
			name: "one of two", symbols: []string{"watch.Source", "darwinSource"}, text: code,
			outcome: sourceview.Outcome{Texts: []string{"watch/watch.go:3-4\n```go\n...\nNot shown: no symbol darwinSource in the workspace or in a package that it imports."}},
		},
		{
			name: "variants", symbols: []string{"open"},
			text: "Files that the build for linux/amd64 leaves out also declare these names. " + paths +
				"\twatch.open (function) watch/watch_darwin.go:5, selected with GOOS=darwin\n\twatch.open (function) watch/watch_windows.go:3, selected with GOOS=windows\n",
		},
		{
			name: "missing beside it", symbols: []string{"darwinSource", "absent"},
			outcome: sourceview.Outcome{Failed: true, Texts: []string{"no symbol darwinSource in the workspace\nno symbol absent in the workspace"}},
			partial: code + "Not found in this module: absent.\n" + nowhere,
		},
		{
			name: "one of two in no build", symbols: []string{"watch.Source", "absent"}, text: nowhere,
			outcome: sourceview.Outcome{Texts: []string{"watch/watch.go:3-4\nNot shown: no symbol absent in the workspace"}},
		},
		{name: "in no build", symbols: []string{"nowhere"}, outcome: sourceview.Outcome{Failed: true}},
		{name: "complete", symbols: []string{"watch.Source"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			arguments, err := json.Marshal(map[string]any{"symbols": test.symbols})
			c.Assert(err, qt.IsNil)
			got, err := files.Supplement(t.Context(), tree.read, "go_symbol_source", arguments, test.outcome)
			c.Assert(err, qt.IsNil)
			c.Assert(got.Text, qt.Equals, test.text)
			partial := ""
			if got.Partial != nil {
				partial = got.Partial.Text
			}
			c.Assert(partial, qt.Equals, test.partial)
		})
	}
}

func TestSearchNamesWhatItLeavesOut(t *testing.T) {
	c := qt.New(t)
	view, _ := project(t)
	text, err := ask(t, view, "go_search", map[string]any{"query": "a0|a1|a2|a3|a4|a5|a6|a7|a8|a9|helper|a9|helper|New"})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "a9: No symbols found.\nNot searched, because one call takes 10 names: helper, New\n")
}

func TestSearchForSeveralNames(t *testing.T) {
	c := qt.New(t)
	view, root := project(t)
	for _, query := range []string{"Store.Add|helper|nowhere", `Store.Add\|helper \| nowhere|helper|`} {
		text, err := ask(t, view, "go_search", map[string]any{"query": query})
		c.Assert(err, qt.IsNil)
		c.Assert(text, qt.Equals, "Store.Add: Symbols that contain the query, the best first. Paths are relative to "+filepath.ToSlash(root)+"\n\tstore.Store.Add (method) store/store.go:21\n"+
			"helper: Symbols that contain the query, the best first.\n\thelper (function) store/helper.go:4\nnowhere: No symbols found.\n")
	}

	other, tree, _ := builds(t)
	files, err := other.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	got, err := files.Supplement(t.Context(), tree.read, "go_search", json.RawMessage(`{"query":"darwinSource|absent|Open"}`),
		sourceview.Outcome{Texts: []string{"darwinSource: No symbols found.\nabsent: No symbols found.\nOpen: Symbols that contain the query"}})
	c.Assert(err, qt.IsNil)
	c.Assert(got.Text, qt.Contains, "darwinSource: Matches in files that the build for linux/amd64 leaves out")
	c.Assert(got.Text, qt.Contains, "\nabsent: The 7 Go files that the build for linux/amd64 leaves out have no match either.\n")
	c.Assert(got.Text, qt.Contains, "\nOpen: Matches in files")
}
