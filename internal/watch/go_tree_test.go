package watch

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

// One directory has the same files as in the whole list. The limit does not
// count the others.
func TestListPackageFiles(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	writeTree(t, root,
		"go.mod", "main.go", "pkg/a.go", "pkg/a_test.go", "pkg/notes.md", "pkg/_draft.go", "pkg/sub/b.go", "pkgs/c.go",
		"testdata/a.go", "nested/go.mod", "nested/a.go", "member/go.mod", "member/b.go", "hidden/a.go", "excluded/a.go")
	options := Options{Roots: []string{root, filepath.Join(root, "member")}, FilterRoot: root, Filters: []string{"-hidden"},
		ExcludedRoots: []string{filepath.Join(root, "excluded")}, MaxFiles: 2}
	for directory, want := range map[string][]string{
		".":        {"main.go"},
		"pkg":      {"pkg/a.go", "pkg/a_test.go"},
		"pkg/sub":  {"pkg/sub/b.go"},
		"member":   {"member/b.go"},
		"nested":   nil,
		"testdata": nil,
		"hidden":   nil,
		"excluded": nil,
		"absent":   nil,
		"..":       nil,
	} {
		tree, err := ListPackageFiles(t.Context(), options, filepath.Join(root, directory))
		c.Assert(err, qt.IsNil)
		var names []string
		for _, file := range tree.Files {
			name, err := filepath.Rel(root, file.Path)
			c.Assert(err, qt.IsNil)
			names = append(names, filepath.ToSlash(name))
		}
		c.Check(names, qt.DeepEquals, want, qt.Commentf("%s", directory))
		c.Assert(tree.Close(), qt.IsNil)
	}
}

func TestListGoFilesFollowsTheGoCommand(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	writeTree(t, root,
		"go.mod", "main.go", "README.md", "_draft.go", "pkg/a.go", "pkg/a_test.go",
		".claude/worktrees/agent/main.go", "_old/a.go", "testdata/a.go", "vendor/example.com/a/a.go",
		"node_modules/tool/a.go", "excluded/a.go", "checkout/.git/HEAD", "checkout/a.go",
		"nested/go.mod", "nested/a.go", "member/go.mod", "member/b.go")
	options := Options{Roots: []string{root, filepath.Join(root, "member")}, FilterRoot: root, Filters: []string{"-**/node_modules"},
		ExcludedRoots: []string{filepath.Join(root, "excluded")}, MaxFiles: 4}
	tree, err := ListGoFiles(t.Context(), options)
	c.Assert(err, qt.IsNil)
	var names []string
	for _, file := range tree.Files {
		name, err := filepath.Rel(root, file.Path)
		c.Assert(err, qt.IsNil)
		names = append(names, filepath.ToSlash(name))
	}
	c.Assert(names, qt.DeepEquals, []string{"main.go", "member/b.go", "pkg/a.go", "pkg/a_test.go"})

	c.Assert(os.WriteFile(filepath.Join(root, "main.go"), []byte("package changed\n"), 0o600), qt.IsNil)
	content, err := tree.Files[0].Read(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(string(content), qt.Equals, "package changed\n")
	c.Assert(tree.Close(), qt.IsNil)

	options.MaxFiles = 3
	_, err = ListGoFiles(t.Context(), options)
	refused, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(refused.Data().Code, qt.Equals, contract.CodeResourceExhausted)
}
