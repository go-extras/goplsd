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
		"goplsd could not search all files of these modules for Nothing.\n")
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
	c.Check(text, qt.Contains, "\t"+filepath.Join(root, "b")+"\ngoplsd could not search all files of these modules for Name0.\n")
}
