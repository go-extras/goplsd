package workspace

import (
	"cmp"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/project"
)

// A workspace file that has no module of a directory must not answer for it.
func TestWorkspaceForADirectory(t *testing.T) {
	c := qt.New(t)
	base := canonical(t, t.TempDir())
	in := func(name string) string { return filepath.Join(base, filepath.FromSlash(name)) }
	for name, text := range map[string]string{
		"repo/.git/HEAD":        "ref: refs/heads/main\n",
		"repo/go/go.mod":        "module example.com/go\n",
		"repo/go/pkg/a.go":      "package pkg\n",
		"repo/tools/go.mod":     "module example.com/tools\n",
		"repo/docs/index.md":    "",
		"work/go.work":          "go 1.26\n\nuse " + strconv.Quote(filepath.ToSlash(in("repo/go"))) + "\n",
		"work/broken.work":      "use (\n",
		"grouped/.git/HEAD":     "ref: refs/heads/main\n",
		"grouped/go.work":       "go 1.26\n\nuse ./a\n",
		"grouped/go.mod":        "module example.com/grouped\n",
		"grouped/a/go.mod":      "module example.com/a\n",
		"grouped/b/go.mod":      "module example.com/b\n",
		"grouped/inner/go.mod":  "module example.com/inner\n",
		"grouped/inner/go.work": "go 1.26\n\nuse .\n",
	} {
		c.Assert(os.MkdirAll(filepath.Dir(in(name)), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(in(name), []byte(text), 0o600), qt.IsNil)
	}
	external, broken := in("work/go.work"), in("work/broken.work")
	for _, test := range []struct{ root, named, want string }{
		{"repo", external, external},
		{"repo/go", external, external},
		{"repo/go/pkg", external, external},
		{"repo/docs", external, external}, // no module that could stand alone
		{"repo/tools", external, "off"},
		{"repo/tools", "off", "off"},
		{"repo/tools", "", ""},
		{"repo/tools", broken, broken}, // the resolver reports it
		{"repo/tools", in("missing/go.work"), in("missing/go.work")},
		{"grouped", "", ""},
		{"grouped/a", "", ""},
		{"grouped/a", external, in("grouped/go.work")},
		{"grouped/b", "", "off"},
		{"grouped/inner", external, in("grouped/inner/go.work")},
	} {
		for _, configured := range []project.Profile{{GOWORK: test.named}, {Env: map[string]string{"GOWORK": test.named}}} {
			got, unused := testResolver(t).workspaceFor(t.Context(), configured, in(test.root))
			if got.GOWORK == "" {
				got.GOWORK = got.Env["GOWORK"]
			}
			c.Check(got.GOWORK, qt.Equals, test.want, qt.Commentf("%s with %s", test.root, test.named))
			want := ""
			if test.want != test.named {
				want = cmp.Or(test.named, in("grouped/go.work"))
			}
			c.Check(unused, qt.Equals, want, qt.Commentf("%s with %s", test.root, test.named))
		}
	}
}
