package sourceview_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

func TestAnswersNameOtherModules(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		".git/HEAD":                   "",
		"app/go.mod":                  "module example.com/app\n",
		"app/app.go":                  "package app\n\nfunc Run() {}\n",
		"app/examples/go.mod":         "module example.com/app/examples\n",
		"app/private/go.mod":          "module example.com/private\n",
		"tools/go.mod":                "module example.com/tools\n",
		"app/node_modules/pkg/go.mod": "module example.com/ignored\n",
	})
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	view.Root, view.Modules[0].Directory, view.Modules[0].GoMod = in("app"), in("app"), in("app/go.mod")
	view.ExcludedRoots = []string{in("app/private")}
	tree := &savedTree{t: t}
	tree.scan(in("app"))
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	const title = "The project does not include these modules of the checkout. Set dir to ask about one of them:\n"
	others := title + "\t" + in("app/examples") + "\n\t" + in("tools") + "\n"

	for _, test := range []struct {
		name, tool, arguments, answer string
		failed, named                 bool
	}{
		{name: "workspace", tool: "go_workspace", answer: "The directory uses Go modules", named: true},
		{name: "empty search", tool: "go_search", arguments: `{"query":"Lint"}`, answer: "No symbols found.\n", named: true},
		{name: "one empty search", tool: "go_search", arguments: `{"query":"Run|Lint"}`, answer: "Run: Symbols\nLint: No symbols found.\n", named: true},
		{name: "search", tool: "go_search", arguments: `{"query":"Run"}`, answer: "Symbols that contain the query\n"},
		{name: "references", tool: "go_symbol_references", arguments: `{"symbol":"tools.Lint"}`, failed: true, named: true,
			answer: "no symbol tools.Lint in the workspace or in a package that it imports."},
		{name: "source", tool: "go_symbol_source", arguments: `{"symbols":["app.Run","tools.Lint"]}`, named: true,
			answer: "app.go:3\nno symbol tools.Lint in the workspace or in a package that it imports."},
		{name: "calls", tool: "go_call_hierarchy", arguments: `{"symbol":"tools.Lint"}`, failed: true, named: true,
			answer: "no function or method tools.Lint in the workspace."},
		{name: "other error", tool: "go_call_hierarchy", arguments: `{"symbol":"Run"}`, failed: true, answer: "Run is ambiguous."},
		{name: "code with similar words", tool: "go_symbol_source", arguments: `{"symbols":["app.Run"]}`, answer: "return errors.New(\"no symbol table\")"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			got, err := files.Supplement(t.Context(), tree.read, test.tool, json.RawMessage(test.arguments), sourceview.Outcome{Failed: test.failed, Texts: []string{test.answer}})
			c.Assert(err, qt.IsNil)
			want := ""
			if test.named {
				want = others
				switch test.tool {
				case "go_symbol_references", "go_symbol_source", "go_call_hierarchy":
					want += "Not found in their source files either: tools.Lint.\n"
				case "go_search":
					want += "Not found in their source files either: Lint.\n"
				}
			}
			c.Check(got.Text, qt.Equals, want)
		})
	}

	got, err := files.Supplement(t.Context(), tree.read, "go_package_api", json.RawMessage(`{"packagePaths":["example.com/tools"]}`), sourceview.Outcome{})
	c.Assert(err, qt.IsNil)
	c.Check(got.Text, qt.Equals, "Neither the project nor its dependencies have a package \"example.com/tools\".\n"+others+"Not found in their source files either: example.com/tools.\n")

	// An answer from the source files names them, too.
	text, err := ask(t, view, "go_search", map[string]any{"query": "Lint"})
	c.Assert(err, qt.IsNil)
	const nowhere = "Not found in their source files either: Lint.\n"
	c.Check(text, qt.Equals, "No symbols found.\n"+others+nowhere)
	text, err = ask(t, view, "go_search", map[string]any{"query": "Run"})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Not(qt.Contains), title)

	text, err = ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"Run", "Lint"}})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "Not found in the source files of the workspace: Lint.\n"+others+nowhere)

	// A call cannot select a module without a registration.
	view.Served = func(_ context.Context, modules []string) []string {
		return slices.DeleteFunc(slices.Clone(modules), func(directory string) bool { return directory == in("tools") })
	}
	text, err = ask(t, view, "go_search", map[string]any{"query": "Lint"})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Equals, "No symbols found.\n"+title+"\t"+in("app/examples")+"\n"+
		"The checkout has other modules that goplsd does not know. Start a session there or run `goplsd project add --root DIRECTORY` to ask about them:\n\t"+in("tools")+"\n"+nowhere)
	view.Served = nil

	// go.work decides which modules below it exist for the go command.
	view.Root, view.WorkspaceFile = in("app"), in("app/go.work")
	c.Assert(os.WriteFile(view.WorkspaceFile, []byte("go 1.26\nuse .\n"), 0o600), qt.IsNil)
	text, err = ask(t, view, "go_workspace", nil)
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, title+"\t"+in("tools")+"\n"+
		"The go.work file does not use these modules of the checkout, so no answer covers them:\n\t"+in("app/examples")+"\n")
}
