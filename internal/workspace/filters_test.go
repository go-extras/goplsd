package workspace

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/project"
)

func TestFiltersBelowTheProjectDirectory(t *testing.T) {
	c := qt.New(t)
	for _, test := range []struct {
		directory     string
		filters, want []string
	}{
		{"go", []string{"-", "+go", "+frontend", "-**/node_modules", "-.claude/worktrees"}, []string{"-**/node_modules"}},
		{"go", []string{"-", "+frontend"}, []string{"-"}},
		{"go", []string{"-", "+go/api", "+go/cmd/"}, []string{"-", "+api", "+cmd"}},
		{"go", []string{"-go/generated", "-gopher"}, []string{"-generated"}},
		{"go", []string{"-bin", "-go"}, []string{"-"}},
		{"services/api", []string{"-services", "+services/api/v1"}, []string{"-", "+v1"}},
		{"services/api", []string{"-services/**/gen", "-**/testdata", "-**/api/docs"}, []string{"-**/gen", "-**/testdata", "-**/api/docs", "-docs"}},
		{"go", []string{"-g*/generated", "-g?"}, []string{}}, // only ** is special in gopls
		{"go", []string{"+**/.github", "-docs", "-go/docs", "+go"}, []string{"+**/.github"}},
		{"go", []string{"+**/.github", "-go", "+go/pkg"}, []string{"+**/.github", "-", "+pkg"}},
		{"go", []string{"-go//generated", "-go/./docs/"}, []string{"-generated", "-docs"}},
		{"services/api", []string{"-**/api"}, []string{"-"}},
		{"services/api", []string{"-services/**"}, []string{"-"}},
		{"go", nil, []string{}},
	} {
		c.Check(filtersBelow(test.filters, test.directory), qt.DeepEquals, test.want, qt.Commentf("%s %q", test.directory, test.filters))
	}
}

func TestDirectoryBelowItsProject(t *testing.T) {
	c := qt.New(t)
	base := canonical(t, t.TempDir())
	in := func(name string) string { return filepath.Join(base, filepath.FromSlash(name)) }
	for name, text := range map[string]string{
		"app/.git/HEAD":                   "ref: refs/heads/main\n",
		"app/.worktrees/fix/.git":         "gitdir: " + in("app/.git/worktrees/fix") + "\n",
		"app/.worktrees/fix/go/x":         "",
		"app/go/tool/x":                   "",
		"app/other/.git/HEAD":             "ref: refs/heads/main\n",
		"app/other/module/x":              "",
		"beside/.git":                     "gitdir: " + in("app/.git/worktrees/beside") + "\n",
		"app/submodule/.git":              "gitdir: ../.git/modules/submodule\n",
		"app/submodule/go/x":              "",
		"app/.git/modules/submodule/HEAD": "ref: refs/heads/main\n",
		"beside/go/tool/x":                "",
		"plain/a/b/x":                     "",
	} {
		c.Assert(os.MkdirAll(filepath.Dir(in(name)), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(in(name), []byte(text), 0o600), qt.IsNil)
	}
	for _, test := range []struct{ project, root, want string }{
		{"app", "app", "."},
		{"app", "app/go", "go"},
		{"app", "app/.worktrees/fix", "."},
		{"app", "app/.worktrees/fix/go", "go"},
		{"app", "app/other/module", "other/module"},
		{"app", "app/submodule/go", "submodule/go"},
		{"app", "beside/go", "go"},
		{"app/go", "beside/go/tool", "tool"},
		{"app/go", "beside", "."},
		{"plain/a", "plain/a/b", "b"},
	} {
		c.Check(belowProject(project.Project{ResolvedRoot: in(test.project)}, in(test.root)), qt.Equals, test.want, qt.Commentf("%s in %s", test.root, test.project))
	}
}

// The main checkout can keep its Git directory elsewhere.
func TestRepositoryWithASeparateGitDirectory(t *testing.T) {
	c := qt.New(t)
	base := canonical(t, t.TempDir())
	main, beside := filepath.Join(base, "main"), filepath.Join(base, "beside")
	gitCommand(t, base, "init", "-q", "--separate-git-dir", filepath.Join(base, "the store.git"), main)
	gitCommand(t, main, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "--allow-empty", "-qm", "initial")
	gitCommand(t, main, "worktree", "add", "-q", "--detach", beside)
	for _, checkout := range []string{main, beside} {
		repository, err := RepositoryOf(checkout)
		c.Assert(err, qt.IsNil)
		c.Assert(repository, qt.Equals, filepath.Join(base, "the store.git"))
	}
	c.Assert(belowProject(project.Project{ResolvedRoot: main}, filepath.Join(beside, "go")), qt.Equals, "go")
}
