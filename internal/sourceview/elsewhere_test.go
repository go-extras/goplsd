package sourceview_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

// An answer that does not find something says which module has it.
func TestAnswersNameTheModuleWithTheSymbol(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		".git/HEAD":            "",
		"app/go.mod":           "module example.com/app\n",
		"app/app.go":           "package app\n\nfunc Run() {}\n",
		"app/zeta/go.mod":      "module example.com/app/zeta\n",
		"app/zeta/z_test.go":   "package zeta\n\nfunc Lint() {}\n",
		"app/zeta/z_plan9.go":  "package zeta\n\ntype Checker struct{}\n\nfunc (*Checker) Lint() {}\n\nfunc LintAll() {}\n",
		"empty/go.mod":         "module example.com/empty\n",
		"empty/lint/doc.go":    "// Package lint has only a comment about Checker.\npackage lint\n",
		"works/go.work":        "go 1.26\nuse ../tools\n",
		"tools/go.mod":         "module example.com/tools\n",
		"tools/lint/lint.go":   "package lint\n\n// Lint checks.\nfunc Lint() {}\n",
		"tools/testdata/no.go": "package no\n\nfunc OnlyInTestdata() {}\n",
	})
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	view.Root, view.Modules[0].Directory, view.Modules[0].GoMod = in("app"), in("app"), in("app/go.mod")
	tree := &savedTree{t: t}
	tree.scan(in("app"))
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	const title = "The project does not include these modules of the checkout. Set dir to ask about one of them:\n"
	zeta, empty, tools, works := "\t"+in("app/zeta")+"\n", "\t"+in("empty")+"\n", "\t"+in("tools")+"\n", "\t"+in("works")+"\n"
	const nowhere = "Not found in their source files either: "

	for _, test := range []struct{ name, tool, arguments, answer, want string }{
		{name: "search", tool: "go_search", arguments: `{"query":"lint"}`, answer: "No symbols found.\n",
			want: zeta + "\t\thas Checker.Lint (method) z_plan9.go:5, and 2 more\n" + tools + "\t\thas Lint (function) lint/lint.go:4\n" + empty + works},
		{name: "several searches", tool: "go_search", arguments: `{"query":"Run|Checker|Nothing"}`, answer: "Run: Symbols\nChecker: No symbols found.\nNothing: No symbols found.\n",
			want: zeta + "\t\thas Checker (struct) z_plan9.go:3\n" + empty + tools + works + nowhere + "Nothing.\n"},
		{name: "similar names", tool: "go_search", arguments: `{"query":"Checker"}`, answer: "No symbol contains the query. These match it roughly, the best first.\n\tCheck (function) app.go:9\n",
			want: zeta + "\t\thas Checker (struct) z_plan9.go:3\n"},
		{name: "similar names only", tool: "go_search", arguments: `{"query":"Nothing"}`, answer: "No symbol contains the query. These match it roughly, the best first.\n\tCheck (function) app.go:9\n"},
		{name: "one with similar names", tool: "go_search", arguments: `{"query":"Checker|Run"}`, answer: "Checker: No symbol contains the query. These match it roughly, the best first.\n\tCheck (function) app.go:9\nRun: Symbols\n",
			want: zeta + "\t\thas Checker (struct) z_plan9.go:3\n"},
		{name: "one of two similar names", tool: "go_search", arguments: `{"query":"Checker|Nothing"}`,
			answer: "Checker: No symbol contains the query. These match it roughly, the best first.\nNothing: No symbol contains the query. These match it roughly, the best first.\n",
			want:   zeta + "\t\thas Checker (struct) z_plan9.go:3\n"},
		{name: "another spelling in the answer", tool: "go_symbol_references", arguments: `{"symbol":"Checker"}`, answer: "no symbol app.Checker in the workspace or in a package that it imports.",
			want: zeta + empty + tools + works},
		{name: "references", tool: "go_symbol_references", arguments: `{"symbol":"(*Checker).Lint"}`, answer: "no symbol Checker.Lint in the workspace or in a package that it imports.",
			want: zeta + "\t\thas Checker.Lint (method) z_plan9.go:5\n" + empty + tools + works},
		{name: "references of several symbols", tool: "go_symbol_references", arguments: `{"symbol":"Run|(*Checker).Lint|Nothing"}`,
			answer: "Run: References: 1 in 1 files\n(*Checker).Lint: no symbol Checker.Lint in the workspace\nNothing: no symbol Nothing in the workspace\n",
			want:   zeta + "\t\thas Checker.Lint (method) z_plan9.go:5\n" + empty + tools + works + nowhere + "Nothing.\n"},
		{name: "package name", tool: "go_symbol_source", arguments: `{"symbols":["app.Run","lint.Lint"]}`, answer: "app.go:3\nno symbol lint.Lint in the workspace or in a package that it imports.",
			want: tools + "\t\thas Lint (function) lint/lint.go:4\n" + zeta + empty + works},
		{name: "start of a path", tool: "go_call_hierarchy", arguments: `{"from":"Checker.Lint","symbol":"Run"}`, answer: "no function or method Checker.Lint in the workspace.",
			want: zeta + "\t\thas Checker.Lint (method) z_plan9.go:5\n" + empty + tools + works},
		{name: "package", tool: "go_package_api", arguments: `{"packagePaths":["example.com/tools/lint","example.com/tools"]}`,
			want: tools + "\t\thas package \"example.com/tools/lint\"\n" + zeta + empty + works + nowhere + "example.com/tools.\n"},
		{name: "testdata", tool: "go_search", arguments: `{"query":"OnlyInTestdata"}`, answer: "No symbols found.\n",
			want: zeta + empty + tools + works + nowhere + "OnlyInTestdata.\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			got, err := files.Supplement(t.Context(), tree.read, test.tool, json.RawMessage(test.arguments), sourceview.Outcome{Texts: []string{test.answer}})
			c.Assert(err, qt.IsNil)
			_, text, _ := strings.Cut(got.Text, title)
			c.Check(text, qt.Equals, test.want)
		})
	}

	// An answer during the load says the same.
	text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"Run", "lint.Lint", "Nothing"}})
	c.Assert(err, qt.IsNil)
	_, text, _ = strings.Cut(text, title)
	c.Check(text, qt.Equals, tools+"\t\thas Lint (function) lint/lint.go:4\n"+zeta+empty+works+nowhere+"Nothing.\n")

	// A module that cannot be searched can have the name, and one that the
	// session cannot select is searched, too.
	c.Assert(os.WriteFile(in("empty/go.mod"), []byte("go 1.26\n"), 0o600), qt.IsNil)
	view.Served = func(_ context.Context, modules []string) []string {
		return slices.DeleteFunc(slices.Clone(modules), func(directory string) bool { return directory == in("tools") })
	}
	text, err = ask(t, view, "go_search", map[string]any{"query": "Nothing|lint.Lint"})
	c.Assert(err, qt.IsNil)
	_, text, _ = strings.Cut(text, title)
	c.Check(text, qt.Equals, zeta+empty+works+
		"The checkout has other modules that goplsd does not know. Start a session there or run `goplsd project add --root DIRECTORY` to ask about them:\n"+
		tools+"\t\thas Lint (function) lint/lint.go:4\n"+
		"goplsd could not search the whole checkout for Nothing.\n")
}

// The file of a call gives a name its meaning in other modules, too.
func TestImportsDecideInOtherModules(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		".git/HEAD":           "",
		"app/go.mod":          "module example.com/app\n",
		"app/app.go":          "package app\n\nimport other \"example.com/tools/lint\"\n\nfunc Run() { other.Lint() }\n",
		"app/app_windows.go":  "package app\n\nimport other \"example.com/tools/lint\"\n\nfunc run() { other.Lint() }\n",
		"tools/go.mod":        "module example.com/tools\n",
		"tools/lint/lint.go":  "package lint\n\nfunc Lint() {}\n",
		"tools/other/lint.go": "package other\n\nfunc Lint() {}\n",
	})
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	view.Root, view.Modules[0].Directory, view.Modules[0].GoMod = in("app"), in("app"), in("app/go.mod")
	tree := &savedTree{t: t}
	tree.scan(in("app"))
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	const refused = "no symbol other.Lint in the workspace or in a package that it imports."
	for _, test := range []struct{ name, tool, arguments, answer, place string }{
		{name: "source", tool: "go_symbol_source", arguments: `{"symbols":["Run","other.Lint"],"file":"app.go"}`, answer: refused, place: "lint/lint.go:3"},
		{name: "source without a file", tool: "go_symbol_source", arguments: `{"symbols":["Run","other.Lint"]}`, answer: refused, place: "other/lint.go:3"},
		{name: "references", tool: "go_symbol_references", arguments: `{"symbol":"other.Lint","file":"app.go"}`, answer: refused, place: "lint/lint.go:3"},
		{name: "start of a path", tool: "go_call_hierarchy", arguments: `{"symbol":"Run","from":"other.Lint","from_file":"app.go"}`,
			answer: "no function or method other.Lint in the workspace.", place: "lint/lint.go:3"},
		// The file outside the build uses the name and does not declare it.
		{name: "several references", tool: "go_symbol_references", arguments: `{"symbol":"Run|other.Lint","file":"app.go"}`, answer: refused, place: "lint/lint.go:3"},
		{name: "mention in another build", tool: "go_symbol_references", arguments: `{"symbol":"other.Lint","file":"app_windows.go"}`, answer: refused, place: "lint/lint.go:3"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			got, err := files.Supplement(t.Context(), tree.read, test.tool, json.RawMessage(test.arguments), sourceview.Outcome{Failed: test.tool != "go_symbol_source", Texts: []string{test.answer}})
			c.Assert(err, qt.IsNil)
			c.Check(got.Text, qt.Contains, "\t"+in("tools")+"\n\t\thas Lint (function) "+test.place+"\n")
			c.Check(got.Text, qt.Not(qt.Contains), "Not found in their")
		})
	}
	// Another build declares the first name.
	got, err := files.Supplement(t.Context(), tree.read, "go_symbol_source", json.RawMessage(`{"symbols":["run","other.Lint"],"file":"app.go"}`),
		sourceview.Outcome{Failed: true, Texts: []string{"no symbol run in the workspace\n" + refused}})
	c.Assert(err, qt.IsNil)
	c.Assert(got.Partial, qt.IsNotNil)
	c.Check(got.Partial.Text, qt.Contains, "\t\thas Lint (function) lint/lint.go:3\n")

	text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"Run", "other.Lint"}, "file": "app.go"})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "\t\thas Lint (function) lint/lint.go:3\n")
}

// Several modules can have a package with the same name. The file of a call says
// which one it means, if goplsd can read it.
func TestFileChoosesTheModule(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		".git/HEAD":             "",
		"app/go.mod":            "module example.com/app\n",
		"app/app.go":            "package app\n\nimport \"example.com/b/store\"\n\nvar _ = store.New\n",
		"app/first.go":          "package app\n\nimport db \"example.com/a/store\"\n\nvar _ = db.New\n",
		"app/second.go":         "package app\n\nimport db \"example.com/b/store\"\n\nvar _ = db.New\n",
		"app/broken.go":         "import db \"example.com/b/store\"\n",
		"app/private/hidden.go": "package private\n\nimport db \"example.com/b/store\"\n\nvar _ = db.New\n",
		"app/use_windows.go":    "package app\n\nimport \"example.com/b/store\"\n\nvar _, _ = store.New, db.Close\n",
		// Another build has a package with the same name.
		"app/store/store_windows.go": "package store\n\ntype DB struct{}\n\nfunc New() {}\n\nfunc (DB) Close() {}\n",
		"app/own.go":                 "package app\n\nimport \"example.com/app/store\"\n\nvar _ = store.New\n",
		"app/renamed.go":             "package app\n\nimport local \"example.com/app/store\"\n\nvar _ = local.New\n",
		"a/go.mod":                   "module example.com/a\n",
		"a/store/store.go":           "package store\n\nfunc New() {}\n",
		"b/go.mod":                   "module example.com/b\n",
		"b/store/store.go":           "package store\n\n// New is here.\nfunc New() {}\n",
	})
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	view.Root, view.Modules[0].Directory, view.Modules[0].GoMod = in("app"), in("app"), in("app/go.mod")
	view.Filters = []string{"-private"}
	tree := &savedTree{t: t}
	tree.scan(in("app"))
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	const (
		inA     = "\t\thas New (function) store/store.go:3\n"
		inB     = "\t\thas New (function) store/store.go:4\n"
		unclear = "goplsd could not search the whole checkout for db.New.\n"
	)
	a, b := "\t"+in("a")+"\n", "\t"+in("b")+"\n"
	for _, test := range []struct{ name, tool, arguments, symbol, want string }{
		{name: "import", tool: "go_symbol_references", arguments: `{"symbol":"store.New","file":"app.go"}`, symbol: "store.New", want: b + inB + a},
		{name: "no file", tool: "go_call_hierarchy", arguments: `{"symbol":"Run","from":"store.New"}`, symbol: "store.New", want: a + inA + b + inB},
		{name: "own declaration", tool: "go_call_hierarchy", arguments: `{"symbol":"store.New"}`, symbol: "store.New"},
		{name: "other build", tool: "go_symbol_references", arguments: `{"symbol":"store.New","file":"use_windows.go"}`, symbol: "store.New", want: b + inB + a},
		{name: "source", tool: "go_symbol_source", arguments: `{"symbols":["store.New"],"file":"app.go"}`, symbol: "store.New", want: b + inB + a},
		{name: "own import", tool: "go_symbol_source", arguments: `{"symbols":["store.New"],"file":"own.go"}`, symbol: "store.New"},
		{name: "own renamed import", tool: "go_symbol_source", arguments: `{"symbols":["local.New"],"file":"renamed.go"}`, symbol: "local.New"},
		{name: "own path", tool: "go_symbol_source", arguments: `{"symbols":["example.com/app/store.New"],"file":"app.go"}`, symbol: "example.com/app/store.New"},
		{name: "own name", tool: "go_symbol_source", arguments: `{"symbols":["New"],"file":"app.go"}`, symbol: "New"},
		{name: "source without a file", tool: "go_symbol_source", arguments: `{"symbols":["store.New"]}`, symbol: "store.New"},
		{name: "method of another package", tool: "go_symbol_references", arguments: `{"symbol":"Close","file":"use_windows.go"}`, symbol: "Close",
			want: a + b + "Not found in their source files either: Close.\n"},
		{name: "both ends", tool: "go_call_hierarchy", arguments: `{"symbol":"db.New","file":"second.go","from":"db.New","from_file":"first.go"}`, symbol: "db.New", want: a + inA + b + inB},
		{name: "end", tool: "go_call_hierarchy", arguments: `{"symbol":"db.New","file":"second.go","from":"Run","from_file":"first.go"}`, symbol: "db.New", want: b + inB + a},
		// The imports of these files are not known, so the name can mean more.
		{name: "filtered file", tool: "go_symbol_references", arguments: `{"symbol":"db.New","file":"private/hidden.go"}`, symbol: "db.New", want: a + b + unclear},
		{name: "no package clause", tool: "go_symbol_references", arguments: `{"symbol":"db.New","file":"broken.go"}`, symbol: "db.New", want: a + b + unclear},
		{name: "plain name", tool: "go_symbol_references", arguments: `{"symbol":"Absent","file":"broken.go"}`, symbol: "Absent", want: a + b + "Not found in their source files either: Absent.\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			got, err := files.Supplement(t.Context(), tree.read, test.tool, json.RawMessage(test.arguments),
				sourceview.Outcome{Failed: test.tool != "go_symbol_source", Texts: []string{"no symbol " + test.symbol + " in the workspace or in a package that it imports."}})
			c.Assert(err, qt.IsNil)
			_, text, _ := strings.Cut(got.Text, "Set dir to ask about one of them:\n")
			c.Check(text, qt.Equals, test.want)
		})
	}

	// The code of another build does not hide the module that the file means.
	for _, test := range []struct{ name, file, symbols, want string }{
		{name: "another import", file: "app.go", symbols: `"store.New"`, want: b + inB},
		{name: "another import and an absent name", file: "app.go", symbols: `"store.New","Absent"`, want: b + inB + a + "Not found in their source files either: Absent.\n"},
		{name: "its import", file: "own.go", symbols: `"store.New"`},
		{name: "no module has it", file: "app.go", symbols: `"store.DB"`},
		{name: "a name that the engine knows", file: "own.go", symbols: `"store.New","Known"`},
	} {
		t.Run("only another build: "+test.name, func(t *testing.T) {
			c := qt.New(t)
			got, err := files.Supplement(t.Context(), tree.read, "go_symbol_source", json.RawMessage(`{"symbols":[`+test.symbols+`],"file":"`+test.file+`"}`),
				sourceview.Outcome{Failed: true, Texts: []string{"no symbol store.New in the workspace\nno symbol store.DB in the workspace\nno symbol Absent in the workspace"}})
			c.Assert(err, qt.IsNil)
			c.Assert(got.Partial, qt.IsNotNil)
			c.Check(got.Partial.Text, qt.Contains, "store/store_windows.go:")
			_, text, _ := strings.Cut(got.Partial.Text, "Set dir to ask about one of them:\n")
			c.Check(text, qt.Equals, test.want)
		})
	}
}

func TestSearchInOtherModulesKeepsItsLimits(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		".git/HEAD":                   "",
		"app/go.mod":                  "module example.com/app\n",
		"app/app.go":                  "package app\n",
		"app/examples/go.mod":         "module example.com/app/examples\n",
		"app/examples/private/a.go":   "package private\n\nfunc Secret() {}\n",
		"app/examples/shown/a.go":     "package shown\n\nfunc Shown() {}\n",
		"tools/go.mod":                "module example.com/tools\n",
		"tools/node_modules/pkg/a.go": "package pkg\n\nfunc Installed() {}\n",
		"tools/examples/private/a.go": "package private\n\nfunc Elsewhere() {}\n",
	})
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	view.Root, view.Modules[0].Directory, view.Modules[0].GoMod = in("app"), in("app"), in("app/go.mod")
	// The filters are relative to the project of the session, and in a module
	// outside of it to that module, as in a session there.
	view.Filters = []string{"-examples/private", "-**/node_modules"}
	text, err := ask(t, view, "go_search", map[string]any{"query": "Secret|Shown|Installed|Elsewhere"})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "\t"+in("app/examples")+"\n\t\thas Shown (function) shown/a.go:3\n\t"+in("tools")+"\nNot found in their source files either: Secret, Installed, Elsewhere.\n")

	// The time ends during the search.
	ctx, cancel := context.WithCancel(t.Context())
	view.Served = func(_ context.Context, modules []string) []string {
		cancel()
		return modules
	}
	answer, err := view.Call(ctx, "go_search", json.RawMessage(`{"query":"Shown"}`))
	c.Assert(err, qt.IsNil)
	c.Check(answer.Text, qt.Contains, "\t"+in("app/examples")+"\n\t"+in("tools")+"\ngoplsd could not search the whole checkout for Shown.\n")
	view.Served = nil

	// One module has the name, and another cannot be searched.
	c.Assert(os.WriteFile(in("tools/go.mod"), []byte("go 1.26\n"), 0o600), qt.IsNil)
	text, err = ask(t, view, "go_search", map[string]any{"query": "Shown"})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "\t"+in("tools")+"\ngoplsd could not search the whole checkout.\n")
}

// A module with many of the names does not fill the answer.
func TestModuleWithManyNamesIsShort(t *testing.T) {
	c := qt.New(t)
	code, names := "package b\n", []string{}
	for i := range 7 {
		names = append(names, fmt.Sprintf("Name%d", i))
		code += "\nvar " + names[i] + " int\n"
	}
	view, root := newView(t, map[string]string{".git/HEAD": "", "a/go.mod": "module example.com/a\n", "a/a.go": "package a\n", "b/go.mod": "module example.com/b\n", "b/b.go": code, "b/more.go": "package b\n"})
	view.Root = filepath.Join(root, "a")
	view.Modules[0].Directory, view.Modules[0].GoMod = view.Root, filepath.Join(view.Root, "go.mod")
	text, err := ask(t, view, "go_search", map[string]any{"query": strings.Join(names, "|")})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "\t\thas Name4 (variable) b.go:11\n\t\t... and 2 more\n")
	c.Check(text, qt.Not(qt.Contains), "Not found in their")

	// A module above the limit for files is not searched.
	view.MaxFiles = 1
	text, err = ask(t, view, "go_search", map[string]any{"query": "Name0"})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "\t"+filepath.Join(root, "b")+"\ngoplsd could not search the whole checkout for Name0.\n")
}
