package sourceview_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

// An agent often knows the package or the type, but not the exact name in it.
func TestWrongNameInAKnownPackage(t *testing.T) {
	var many strings.Builder
	for i := range 45 {
		fmt.Fprintf(&many, "func F%02d() {}\n", i)
	}
	files := map[string]string{
		"go.mod":              "module example.com/app\n",
		"grants/grants.go":    "package grants\n\nimport \"example.com/lib/errors\"\n\ntype Set struct{ Items []string }\n\nfunc MissingDrops() error { return errors.New() }\n\nfunc parse() {}\n",
		"grants/more.go":      "package grants\n\nfunc (s *Set) Close() {}\n\nfunc CheckCleanup() {}\n",
		"grants/more_test.go": "package grants\n\nfunc TestGrants() {}\n",
		"errors/errors.go":    "package errors\n\nfunc Wrap() {}\n",
		"many/many.go":        "package many\n\n" + many.String(),
		"cmd/main.go":         "package main\n\nimport many \"example.com/app/errors\"\n\nfunc main() { many.Wrap() }\n",
		"go-dir/named.go":     "package other\n\ntype Empty struct{}\n",
		"one/store/a.go":      "package store\n\ntype View int\n\nfunc (View) Call() {}\n",
		"two/store/a.go":      "package store\n\nfunc Open() {}\n",
	}
	for _, name := range []string{"a", "b", "c", "d"} {
		files[name+"/same/same.go"] = "package same\n\ntype Shared struct{}\n"
	}
	view, root := newView(t, files)
	paths := "Paths are relative to " + filepath.ToSlash(root) + "\n"
	const grants = `The package "example.com/app/grants" declares no symbol `
	for _, test := range []struct{ name, symbol, want string }{
		{"function", "grants.ParseGrants", grants + "\"ParseGrants\".\nIt declares these symbols with a similar name. " + paths + "\tparse (function) grants/grants.go:9\nIt also declares: CheckCleanup, MissingDrops, Set.\n"},
		{"import path", "example.com/app/grants.Unknown", grants + "\"Unknown\".\nIt declares: CheckCleanup, MissingDrops, Set, parse.\n"},
		{"end of the import path", "app/grants.Unknown", grants + "\"Unknown\".\nIt declares: CheckCleanup, MissingDrops, Set, parse.\n"},
		{"method", "grants.Set.Release", grants + "\"Set.Release\".\nSet declares: Close, Items.\n"},
		{"method without the package", "Set.Release", grants + "\"Set.Release\".\nSet declares: Close, Items.\n"},
		{"similar method", "Set.CloseAll", grants + "\"Set.CloseAll\".\nSet declares these symbols with a similar name. " + paths + "\tSet.Close (method) grants/more.go:3\nSet also declares: Items.\n"},
		{"printed method", "(*Set).Release", grants + "\"Set.Release\".\nSet declares: Close, Items.\n"},
		{"type that does not exist", "grants.Group.Release", grants + "\"Group.Release\".\nIt declares: CheckCleanup, MissingDrops, Set, parse.\n"},
		{"type without members", "Empty.Release", "The package \"example.com/app/go-dir\" declares no symbol \"Empty.Release\".\n"},
		{"package in a directory with another name", "other.Release", "The package \"example.com/app/go-dir\" declares no symbol \"Release\".\nIt declares: Empty.\n"},
		{"long list", "many.Unknown", "The package \"example.com/app/many\" declares no symbol \"Unknown\".\nIt declares: " + firstNames(40) + " and 5 more.\n"},
		{"two packages", "store.Unknown", "The package \"example.com/app/one/store\" declares no symbol \"Unknown\".\nIt declares: View.\nThe package \"example.com/app/two/store\" declares no symbol \"Unknown\".\nIt declares: Open.\n"},
		{"many packages", "same.Unknown", "4 packages are named same, but none declares Unknown:\n\t\"example.com/app/a/same\"\n\t\"example.com/app/b/same\"\n\t\"example.com/app/c/same\"\n\t\"example.com/app/d/same\"\n"},
		{"many types", "Shared.Unknown", "4 packages declare Shared, but none declares Shared.Unknown:\n\t\"example.com/app/a/same\"\n\t\"example.com/app/b/same\"\n\t\"example.com/app/c/same\"\n\t\"example.com/app/d/same\"\n"},
		{"name alone", "Unknown", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			// While the project loads, the source files are all that there is.
			plain := strings.NewReplacer("(*", "", ")", "").Replace(test.symbol)
			for tool, arguments := range map[string]map[string]any{
				"go_symbol_source":     {"symbols": []string{test.symbol}},
				"go_symbol_references": {"symbol": test.symbol},
				"go_call_hierarchy":    {"symbol": test.symbol},
			} {
				text, err := ask(t, view, tool, arguments)
				c.Assert(err, qt.IsNil, qt.Commentf(tool))
				c.Check(text, qt.Equals, "Not found in the source files of the workspace: "+plain+".\n"+test.want, qt.Commentf(tool))
			}

			// The loaded project has an error of the engine.
			left := savedLeftOut(t, view, root)
			for tool, said := range map[string]string{
				"go_symbol_source":     "no symbol " + plain + " in the workspace or in a package that it imports. ",
				"go_symbol_references": "no symbol " + plain + " in the workspace or in a package that it imports. ",
				"go_call_hierarchy":    "no function or method " + plain + " in the workspace. ",
			} {
				arguments := map[string]any{"symbol": test.symbol, "symbols": []string{test.symbol}}
				c.Check(left(tool, arguments, said), qt.Equals, test.want, qt.Commentf(tool))
			}
		})
	}
	c := qt.New(t)
	// A dependency has a package with the same name, so the project has to load.
	_, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"errors.New"}})
	c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)
	// A file can give the package the name of another one.
	left := savedLeftOut(t, view, root)
	const wrap = "The package \"example.com/app/errors\" declares no symbol \"Close\".\nIt declares: Wrap.\n"
	asked := map[string]any{"symbols": []string{"many.Close"}, "file": "cmd/main.go"}
	text, err := ask(t, view, "go_symbol_source", asked)
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Equals, "Not found in the source files of the workspace: many.Close.\n"+wrap)
	text, err = ask(t, view, "go_symbol_references", map[string]any{"symbol": "many.Close", "file": "cmd/main.go"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Equals, "Not found in the source files of the workspace: many.Close.\n"+wrap)
	c.Assert(left("go_symbol_source", asked, "no symbol many.Close in the workspace or in a package that it imports. "), qt.Equals, wrap)
	// The others do have an answer.
	text, err = ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"CheckCleanup", "errors.New", "Set.Release"}})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "Not found in the source files of the workspace: errors.New, Set.Release.\nerrors.New: The package \"example.com/app/errors\" declares no symbol \"New\".\nIt declares: Wrap.\nSet.Release: "+grants)
}

// savedLeftOut returns what goplsd adds to an error of the engine, or to its
// answer about another name.
func savedLeftOut(t *testing.T, view *sourceview.View, root string) func(tool string, arguments map[string]any, said string) string {
	t.Helper()
	c := qt.New(t)
	tree := &savedTree{t: t}
	tree.scan(root)
	left, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	return func(tool string, arguments map[string]any, said string) string {
		data, err := json.Marshal(arguments)
		c.Assert(err, qt.IsNil)
		got, err := left.Supplement(t.Context(), tree.read, tool, data, sourceview.Outcome{Failed: !strings.Contains(said, "The closest match"), Texts: []string{said}})
		c.Assert(err, qt.IsNil)
		c.Check(got.Replaces, qt.IsFalse)
		return got.Text
	}
}

func firstNames(count int) string {
	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprintf("F%02d", i)
	}
	return strings.Join(names, ", ")
}

// A hint must not cost the answer its other notes.
func TestWrongNameWithoutTimeForTheFiles(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{"go.mod": "module example.com/app\n", "a/a.go": "package a\n"})
	tree := &savedTree{t: t}
	tree.scan(root)
	left, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	slow := func(ctx context.Context, _ []string, _ func(string, []byte)) error {
		<-ctx.Done()
		return ctx.Err()
	}
	engine := sourceview.Outcome{Failed: true, Texts: []string{"no symbol a.B in the workspace or in a package that it imports. "}}
	got, err := left.Supplement(t.Context(), slow, "go_symbol_references", json.RawMessage(`{"symbol":"a.B"}`), engine)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Text, qt.Equals, "")
}
