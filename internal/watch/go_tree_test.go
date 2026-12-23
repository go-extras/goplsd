package watch

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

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
