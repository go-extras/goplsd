package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/workspace"
)

func tree(t *testing.T, names ...string) string {
	t.Helper()
	c := qt.New(t)
	root, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	for _, name := range names {
		file := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(file), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(file, nil, 0o600), qt.IsNil)
	}
	return root
}

func TestModulesOfCheckout(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := tree(t, ".git", "z/go.mod", "a/deep/go.mod", "a/deep/examples/go.mod", "work/go.work",
		"vendor/go.mod", "node_modules/go.mod", "testdata/go.mod", ".cache/go.mod", "_old/go.mod",
		"other/.git", "other/go.mod", "other/below/go.mod", "plain/main.go")
	c.Assert(os.MkdirAll(filepath.Join(root, "odd", "go.mod"), 0o700), qt.IsNil)
	if err := os.Symlink(filepath.Join(root, "z", "go.mod"), filepath.Join(root, "plain", "go.mod")); err != nil {
		t.Logf("no symbolic links here: %v", err)
	}
	modules, complete := workspace.Modules(t.Context(), root)
	c.Check(complete, qt.IsTrue)
	want := []string{"work", "z", "a/deep", "a/deep/examples"}
	for i, name := range want {
		want[i] = filepath.Join(root, filepath.FromSlash(name))
	}
	c.Check(modules, qt.DeepEquals, want)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, complete = workspace.Modules(ctx, root)
	c.Check(complete, qt.IsFalse)
	modules, complete = workspace.Modules(t.Context(), filepath.Join(root, "absent"))
	c.Check(modules, qt.HasLen, 0)
	c.Check(complete, qt.IsTrue)
	// Nobody can find a module in a directory without permission.
	c.Assert(os.Chmod(filepath.Join(root, "z"), 0), qt.IsNil)
	t.Cleanup(func() {
		// #nosec G302 -- a directory needs the permission to enter it.
		c.Check(os.Chmod(filepath.Join(root, "z"), 0o700), qt.IsNil)
	})
	_, complete = workspace.Modules(t.Context(), root)
	c.Check(complete, qt.IsTrue)
	// The reason for this error is neither the absence nor the permissions.
	_, complete = workspace.Modules(t.Context(), root+"\x00")
	c.Check(complete, qt.IsFalse)
}

func TestModuleOfPath(t *testing.T) {
	t.Parallel()
	root := tree(t, "go.mod", "repo/.git", "repo/web/a.js", "repo/app/go.mod", "repo/app/pkg/a.go", "repo/work/go.work", "repo/work/b/b.go")
	for _, tc := range []struct{ path, want string }{
		{path: "repo/app/pkg/a.go", want: "repo/app"},
		{path: "repo/app", want: "repo/app"},
		{path: "repo/work/b", want: "repo/work"},
		{path: "repo/web"},
		{path: "repo"},
		{path: ".", want: "."},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			want := tc.want
			if want != "" {
				want = filepath.Join(root, filepath.FromSlash(want))
			}
			qt.New(t).Check(workspace.ModuleOf(filepath.Join(root, filepath.FromSlash(tc.path))), qt.Equals, want)
		})
	}
}

func TestImportPathOfDirectory(t *testing.T) {
	t.Parallel()
	root := tree(t, "a/main.go", "a/lib/deep/x.go", "a/empty/x.go", "sdk/src/net/http/x.go", "sdk/src/cmd/go/x.go", "outside/x.go")
	for name, content := range map[string]string{
		"a": "module example.com/a // the first\n", "a/empty": "", "sdk/src": "module std\n", "sdk/src/cmd": "module cmd\n",
	} {
		qt.New(t).Assert(os.WriteFile(filepath.Join(root, filepath.FromSlash(name), "go.mod"), []byte(content), 0o600), qt.IsNil)
	}
	for _, test := range []struct{ directory, want string }{
		{"a", "example.com/a"},
		{"a/lib/deep", "example.com/a/lib/deep"},
		{"a/empty", ""},
		{"sdk/src/net/http", "net/http"},
		{"sdk/src/cmd/go", "cmd/go"},
		{"outside", ""},
	} {
		t.Run(test.directory, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			c.Assert(workspace.ImportPath(filepath.Join(root, filepath.FromSlash(test.directory))), qt.Equals, test.want)
		})
	}
}

func TestCheckoutAroundDirectory(t *testing.T) {
	c := qt.New(t)
	root := tree(t, ".git", "home/.git", "home/repo/.git", "home/repo/pkg/go.mod", "home/loose/a.go", "elsewhere/a.go")
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	t.Setenv("HOME", in("home"))
	t.Setenv("USERPROFILE", in("home"))
	c.Check(workspace.CheckoutOf(in("home/repo/pkg")), qt.Equals, in("home/repo"))
	c.Check(workspace.CheckoutOf(in("home/repo")), qt.Equals, in("home/repo"))
	// The checkout of the home directory can have all other projects.
	c.Check(workspace.CheckoutOf(in("home/loose")), qt.Equals, "")
	c.Check(workspace.CheckoutOf(in("home")), qt.Equals, "")
	c.Check(workspace.CheckoutOf(in("elsewhere")), qt.Equals, "")
	for _, directory := range []string{"home", "."} {
		modules, complete := workspace.Modules(t.Context(), in(directory))
		c.Check(modules, qt.HasLen, 0)
		c.Check(complete, qt.IsFalse)
	}
	modules, complete := workspace.Modules(t.Context(), in("home/repo"))
	c.Check(modules, qt.DeepEquals, []string{in("home/repo/pkg")})
	c.Check(complete, qt.IsTrue)
}
