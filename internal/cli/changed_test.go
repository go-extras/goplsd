package cli

import (
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

func TestQueryChangedUsage(t *testing.T) {
	c := qt.New(t)
	for _, test := range []struct{ arguments, want string }{
		{"--changed", "flag needs an argument.*"},
		{"--changed= store", "--changed needs a revision.*"},
		{"--changed main --search Open", "--changed cannot be combined with --search.*"},
		{"--changed main --package net/http", "--changed cannot be combined with --search.*"},
	} {
		_, err := parseQuery(strings.Fields(test.arguments))
		c.Check(err, qt.ErrorMatches, test.want, qt.Commentf(test.arguments))
	}
	opt, err := parseQuery(strings.Fields("--refs --changed main store --source --outline --errors ./lease --tests"))
	c.Assert(err, qt.IsNil)
	c.Assert(opt.changed, qt.Equals, "main")
	c.Assert(opt.paths, qt.DeepEquals, []string{"store", "./lease"})
	c.Assert(opt.shows, qt.DeepEquals, []string{"source", "references", "diagnostics"})
}

func TestQuestionsAboutChanges(t *testing.T) {
	c := qt.New(t)
	change := func(kind sourceview.ChangeKind, what token.Token, file string, names ...string) sourceview.Change {
		return sourceview.Change{Kind: kind, Token: what, File: file, Names: names}
	}
	root := t.TempDir()
	set := changedSet{root: root, packages: []sourceview.PackageChange{
		{Directory: "store", Name: "store", Rest: []string{"store/doc.go"}, Changes: []sourceview.Change{
			change(sourceview.Added, token.FUNC, "store/a.go", "Open"), change(sourceview.Changed, token.FUNC, "store/a.go", "T.Close"),
			change(sourceview.Changed, token.VAR, "store/a.go", "x", "y"), change(sourceview.Commented, token.TYPE, "store/b.go", "T"),
			change(sourceview.Added, token.FUNC, "store/a_windows.go", "Open"), change(sourceview.Added, token.FUNC, "store/a.go", "init"),
			change(sourceview.Added, token.FUNC, "store/a_test.go", "TestOpen"), change(sourceview.Removed, token.FUNC, "store/gone.go", "Gone"),
		}},
		{Directory: ".", Name: "main", Changes: []sourceview.Change{change(sourceview.Changed, token.FUNC, "main.go", "main")}},
		{Directory: "tool", Name: "tool", Changes: []sourceview.Change{change(sourceview.Changed, token.FUNC, "tool/a.go", "main")}},
	}}
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	queries, left := set.queries([]string{"references", "callers", "callees"}, false)
	c.Assert(left, qt.Equals, "")
	c.Assert(queries, qt.DeepEquals, []queryQuestion{
		{Symbol: "Open|T.Close|x|y", File: in("store"), Show: []string{"references"}},
		{Symbol: "Open|T.Close", File: in("store"), Show: []string{"callers"}},
		{Symbol: "Open|T.Close", File: in("store"), Show: []string{"callees"}},
		{Symbol: "main", File: root, Show: []string{"callees"}}, // Nothing calls it.
		{Symbol: "main", File: in("tool"), Show: []string{"references"}},
		{Symbol: "main", File: in("tool"), Show: []string{"callers"}},
		{Symbol: "main", File: in("tool"), Show: []string{"callees"}},
	})
	queries, _ = set.queries([]string{"references", "callers", "callees", "diagnostics"}, true)
	for _, query := range queries {
		show := query.Show[0]
		c.Check(query.Tests, qt.Equals, show == "callers" || show == "callees", qt.Commentf(show))
	}
	queries, left = set.queries([]string{"diagnostics"}, false)
	c.Assert(left, qt.Equals, "")
	var files []string
	for _, query := range queries {
		files = append(files, query.File)
	}
	c.Assert(files, qt.DeepEquals, []string{in("store/a.go"), in("store/a_test.go"), in("store/a_windows.go"), in("store/b.go"), in("store/doc.go"), in("main.go"), in("tool/a.go")})

	var many []sourceview.Change
	for i := range 45 {
		many = append(many, change(sourceview.Added, token.FUNC, fmt.Sprintf("f%d.go", i), fmt.Sprintf("F%d", i)))
	}
	set.packages = []sourceview.PackageChange{{Directory: ".", Name: "main", Changes: many}}
	queries, left = set.queries([]string{"references"}, false)
	c.Assert(queries, qt.HasLen, 5)
	c.Assert(strings.Count(queries[4].Symbol, "|"), qt.Equals, 4)
	c.Assert(left, qt.Equals, "")
	queries, left = set.queries([]string{"callers"}, false)
	c.Assert(queries, qt.HasLen, 1)
	c.Assert(strings.Count(queries[0].Symbol, "|"), qt.Equals, maxChangedCalls-1)
	c.Assert(left, qt.Equals, "\nNot answered, because one command has a limit: callers of F40, callers of F41, callers of F42, callers of F43, callers of F44. Add a path to the command.\n")
	queries, left = set.queries([]string{"diagnostics"}, false)
	c.Assert(queries, qt.HasLen, maxChangedAsked)
	c.Assert(left, qt.Contains, " and ")
}

func TestPackageChangesCountsDeclarations(t *testing.T) {
	c := qt.New(t)
	pkg := sourceview.PackageChange{Directory: "a", Name: "a", Changes: []sourceview.Change{
		{Kind: sourceview.Changed, Token: token.FUNC, File: "a/a.go", First: 1, Last: 2, Head: "func F()"},
	}}
	for i := range 3 {
		pkg.Changes = append(pkg.Changes, sourceview.Change{Token: token.CONST, File: "a/a.go", First: 4 + i, Last: 4 + i, Names: []string{fmt.Sprintf("Name%d", i)}})
	}
	list, complete := packageChanges(pkg, 1000)
	c.Assert(complete, qt.IsTrue)
	c.Assert(list, qt.Equals, "a (package a)\n\tchanged a.go:1-2 func F()\n\tnew a.go:4-6 const Name0, Name1, Name2\n")
	list, complete = packageChanges(pkg, 110)
	c.Assert(complete, qt.IsFalse)
	c.Assert(list, qt.Equals, "a (package a)\n\tchanged a.go:1-2 func F()\n\t... and 3 new\n")
}

func TestListWithOnlyImportsIsShort(t *testing.T) {
	c := qt.New(t)
	var set changedSet
	for i := range 1000 {
		directory := fmt.Sprintf("some/directory%d", i)
		set.packages = append(set.packages, sourceview.PackageChange{Directory: directory, Name: "p", Rest: []string{directory + "/file.go"}})
	}
	text, cut := set.list(queryOptions{changed: "HEAD"}, maxChangedText)
	c.Assert(cut, qt.IsTrue)
	c.Assert(len(text) < maxChangedText+100, qt.IsTrue, qt.Commentf("%d", len(text)))
	c.Assert(text, qt.Matches, `(?s).*\nPackages left out, because the answer is long: \d+\n`)
}

func TestEditDuringTheCommand(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	set := changedSet{root: root}
	for _, name := range []string{"a.go", "b.go", "c.go"} {
		c.Assert(os.WriteFile(filepath.Join(root, name), []byte("package a\n"), 0o600), qt.IsNil)
		set.after = append(set.after, sourceview.FileVersion{Path: name, Content: []byte("package a\n")})
	}
	c.Assert(set.editedSince(c.Context()), qt.Equals, "")
	c.Assert(os.WriteFile(filepath.Join(root, "b.go"), []byte("package b\n"), 0o600), qt.IsNil)
	c.Assert(os.Remove(filepath.Join(root, "c.go")), qt.IsNil)
	c.Assert(set.editedSince(c.Context()), qt.Contains, "than the other answers: b.go, c.go. Repeat the command.")
	set.end = "a commit"
	c.Assert(set.editedSince(c.Context()), qt.Equals, "")
}
