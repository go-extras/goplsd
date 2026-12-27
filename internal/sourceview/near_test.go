package sourceview_test

import (
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

const (
	noSymbol = " in the workspace, as far as the source files show. The closest "
	inEngine = " in the workspace or in a package that it imports. The closest "
)

func nearView(t *testing.T) (*sourceview.View, string) {
	t.Helper()
	return newView(t, map[string]string{
		"go.mod":             "module example.com/app\n",
		"rows/rows.go":       "package rows\n\nimport \"example.com/lib/parts\"\n\ntype Reader struct{ part parts.Part }\n\nfunc (Reader) readRow() {}\n\nfunc sameRow() {}\n\nfunc use() { sameRow() }\n",
		"rows/rows_test.go":  "package rows\n\nfunc addRow() {}\n",
		"rows/w_windows.go":  "package rows\n\nfunc useOnWindows() { sameRow() }\n",
		"changes/changes.go": "package changes\n\ntype Change struct{}\n\ntype Set struct{ Change Change }\n\nfunc SAMEROW() {}\n\nfunc Do() {}\n",
		"tools/go.mod":       "module example.com/tools\n",
		"tools/tools.go":     "package tools\n",
		"parts/parts.go":     "package parts\n\nfunc Wrap() {}\n",
		"rows/more.go":       "package rows\n\nfunc Both() {}\n",
		"rows/out_test.go":   "package rows_test\n\nfunc Both() {}\n\nfunc outside() { Both() }\n",
		"a/store/store.go":   "package store\n\nfunc Open() {}\n",
		"b/store/store.go":   "package store\n\nfunc Open() {}\n\nfunc use() { Open() }\n",
		"one/one.go":         "package one\n\nfunc Twice() {}\n",
		"two/two.go":         "package two\n\nfunc Twice() {}\n",
		"four/four.go":       "package four\n\ntype A struct{ id_a int }\n\ntype B struct{ id_a int }\n\ntype C struct{ id_a int }\n\ntype D struct{ id_a int }\n",
	})
}

// An agent often knows a name almost exactly.
func TestSourceOfAnAlmostRightName(t *testing.T) {
	view, root := nearView(t)
	paths := "Paths are relative to " + filepath.ToSlash(root) + "\n\n"
	sameRow := codeAt("rows/rows.go:9", "func sameRow() {}\n") + "\n"
	otherRow := codeAt("changes/changes.go:7", "func SAMEROW() {}\n") + "\n"
	change := codeAt("changes/changes.go:3", "type Change struct{}\n") + "\n"
	twice := codeAt("one/one.go:3", "func Twice() {}\n") + "\n" + codeAt("two/two.go:3", "func Twice() {}\n") + "\n"
	for _, test := range []struct{ name, symbol, file, want string }{
		{"another case", "rows.SameRow", "", "match is rows.sameRow:\n\n" + sameRow},
		{"an import path", "example.com/app/rows.SameRow", "", "match is rows.sameRow:\n\n" + sameRow},
		{"another case in two packages", "SameRow", "", "matches are changes.SAMEROW, rows.sameRow:\n\n" + otherRow + sameRow},
		{"another case in the package of a file", "SameRow", "rows/rows.go", "match is rows.sameRow:\n\n" + sameRow},
		{"a method without its type", "rows.readRow", "", "match is rows.Reader.readRow:\n\n" + codeAt("rows/rows.go:7", "func (Reader) readRow() {}\n") + "\n"},
		{"a method in another case", "Reader.ReadRow", "", "match is rows.Reader.readRow:\n\n" + codeAt("rows/rows.go:7", "func (Reader) readRow() {}\n") + "\n"},
		{"a type before a field", "changes.change", "", "match is changes.Change:\n\n" + change},
		{"another package", "rows.Change", "", "match is changes.Change:\n\n" + change},
		{"two other packages", "rows.Twice", "", "matches are one.Twice, two.Twice:\n\n" + twice},
	} {
		t.Run(test.name, func(t *testing.T) {
			text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{test.symbol}, "file": test.file})
			c := qt.New(t)
			c.Assert(err, qt.IsNil)
			c.Assert(text, qt.Equals, paths+"There is no symbol "+test.symbol+noSymbol+test.want)
		})
	}
	c := qt.New(t)
	// These mean nothing, or too much.
	for _, symbol := range []string{"rows.Row", "Reader.Change", "one.addRow", "four.ID_A", "changes.do"} {
		text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{symbol}})
		c.Assert(err, qt.IsNil)
		c.Assert(text, qt.Contains, "Not found in the source files of the workspace: "+symbol+".\n")
		c.Assert(text, qt.Not(qt.Contains), "closest")
	}
	// The name can belong to a dependency, or to a package that is not loaded.
	for _, symbol := range []string{"parts.wrap", "unknown.Change", "reader.readRow"} {
		_, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{symbol}})
		c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)
	}
	// Every name has its part.
	text, err := ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"rows.SameRow", "nowhere", "one.Twice", "unknown.Change"}})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Equals, paths+codeAt("one/one.go:3", "func Twice() {}\n")+"\nThere is no symbol rows.SameRow"+noSymbol+"match is rows.sameRow:\n\n"+sameRow+
		"Not found in the source files of the workspace: nowhere, unknown.Change.\nNo other module of the checkout has rows.SameRow or nowhere or unknown.Change.\n")
}

func TestReferencesOfAnAlmostRightName(t *testing.T) {
	view, _ := nearView(t)
	const uses = "rows.sameRow: 2 lines in 1 Go file, with the declaration.\nrows/rows.go\n\t9 declaration: func sameRow() {}\n\t11 in use: func use() { sameRow() }\n"
	for symbol, want := range map[string]string{
		"rows.SameRow": "match is rows.sameRow:\n" + uses,
		"rows.Twice":   "matches are one.Twice, two.Twice:\n\tone.Twice (function) one/one.go:3\n\ttwo.Twice (function) two/two.go:3\n",
	} {
		t.Run(symbol, func(t *testing.T) {
			c := qt.New(t)
			text, err := ask(t, view, "go_symbol_references", map[string]any{"symbol": symbol})
			c.Assert(err, qt.IsNil)
			_, text, _ = strings.Cut(text, "\n")
			c.Assert(text, qt.Equals, "There is no symbol "+symbol+noSymbol+want)
		})
	}
	c := qt.New(t)
	// Two matches can have the same short name.
	text, err := ask(t, view, "go_symbol_references", map[string]any{"symbol": "a/store.open|b/store.open"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "There is no symbol a/store.open"+noSymbol+"match is store.Open:\nstore.Open: 1 line in 1 Go file, with the declaration.\na/store/store.go\n")
	c.Assert(text, qt.Contains, "There is no symbol b/store.open"+noSymbol+"match is store.Open:\nstore.Open: 2 lines in 1 Go file, with the declaration.\nb/store/store.go\n")
	// A test outside the package can declare the same name.
	text, err = ask(t, view, "go_symbol_references", map[string]any{"symbol": "rows_test.both"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "match is rows_test.Both:\nrows_test.Both: 2 lines in 1 Go file, with the declaration.\nrows/out_test.go\n\t3 declaration: func Both() {}\n")
	// Calls need the right function.
	text, err = ask(t, view, "go_call_hierarchy", map[string]any{"symbol": "rows.SameRow"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "match is rows.sameRow:\n\trows.sameRow (function) rows/rows.go:9\n")
}

// The engine answers with the closest match, too. A list of similar names adds
// nothing then.
func TestSupplementOfAnAlmostRightName(t *testing.T) {
	view, root := nearView(t)
	left := savedLeftOut(t, view, root)
	c := qt.New(t)
	const none = "There is no symbol rows.SameRow" + inEngine + "match is rows.sameRow:\n"
	c.Assert(left("go_symbol_source", map[string]any{"symbols": []string{"rows.SameRow"}}, none), qt.Equals, "")
	// The files of other builds can use what the answer is about.
	const windows = "They mention `sameRow`, found by name only. "
	c.Assert(left("go_symbol_references", map[string]any{"symbol": "rows.SameRow"}, none+"References: 2 in 1 files"), qt.Contains, windows)
	text := left("go_symbol_references", map[string]any{"symbol": "rows.SameRow|rows.Nothing"}, "rows.SameRow: "+none+"References: 2 in 1 files\nrows.Nothing: no symbol rows.Nothing in the workspace or in a package that it imports. ")
	c.Assert(text, qt.Contains, windows)
	c.Assert(text, qt.Contains, "declares no symbol \"Nothing\"")
	c.Assert(text, qt.Not(qt.Contains), "declares no symbol \"SameRow\"")
	text = left("go_symbol_references", map[string]any{"symbol": "SameRow|Nothing", "file": filepath.Join(root, "rows", "rows.go")}, strings.ReplaceAll("SameRow: "+none, "rows.SameRow", "SameRow")+"References: 2 in 1 files\nNothing: failed to resolve name \"Nothing\"")
	c.Assert(text, qt.Contains, "declares no symbol \"Nothing\"")
	c.Assert(text, qt.Not(qt.Contains), "declares no symbol \"SameRow\"")
}
