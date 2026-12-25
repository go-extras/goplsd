package cli

import (
	"fmt"
	"go/token"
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
		{"--changed main --tests", "--changed cannot be combined with --search.*"},
	} {
		_, err := parseQuery(strings.Fields(test.arguments))
		c.Check(err, qt.ErrorMatches, test.want, qt.Commentf(test.arguments))
	}
	opt, err := parseQuery(strings.Fields("--refs --changed main store --source --errors ./lease"))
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
	}}
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	queries, left := set.queries([]string{"references", "callers", "callees"})
	c.Assert(left, qt.Equals, "")
	c.Assert(queries, qt.DeepEquals, []queryQuestion{
		{Symbol: "Open|T.Close|x|y", File: in("store"), Show: []string{"references"}},
		{Symbol: "Open|T.Close", File: in("store"), Show: []string{"callers"}},
		{Symbol: "Open|T.Close", File: in("store"), Show: []string{"callees"}},
	})
	queries, left = set.queries([]string{"diagnostics"})
	c.Assert(left, qt.Equals, "")
	var files []string
	for _, query := range queries {
		files = append(files, query.File)
	}
	c.Assert(files, qt.DeepEquals, []string{in("store/a.go"), in("store/a_test.go"), in("store/a_windows.go"), in("store/b.go"), in("store/doc.go"), in("main.go")})

	var many []sourceview.Change
	for i := range 45 {
		many = append(many, change(sourceview.Added, token.FUNC, fmt.Sprintf("f%d.go", i), fmt.Sprintf("F%d", i)))
	}
	set.packages = []sourceview.PackageChange{{Directory: ".", Name: "main", Changes: many}}
	queries, left = set.queries([]string{"references"})
	c.Assert(queries, qt.HasLen, 5)
	c.Assert(strings.Count(queries[4].Symbol, "|"), qt.Equals, 4)
	c.Assert(left, qt.Equals, "")
	queries, left = set.queries([]string{"callers"})
	c.Assert(queries, qt.HasLen, 1)
	c.Assert(strings.Count(queries[0].Symbol, "|"), qt.Equals, maxChangedCalls-1)
	c.Assert(left, qt.Equals, "\nNot answered, because one command has a limit: callers of F40, callers of F41, callers of F42, callers of F43, callers of F44. Add a path to the command.\n")
	queries, left = set.queries([]string{"diagnostics"})
	c.Assert(queries, qt.HasLen, maxChangedAsked)
	c.Assert(left, qt.Contains, " and ")
}
