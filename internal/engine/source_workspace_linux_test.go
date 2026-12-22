package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func workspaceInputs() map[string]string {
	return map[string]string{
		"go.work":             "go 1.27.0\nuse (\n.\n./stage/b\n./stage/c\n)\n",
		"go.mod":              "module example.org/a\ngo 1.27.0\nreplace example.org/b => ./stage/b\n",
		"stage/b/go.mod":      "module example.org/b\ngo 1.27.0\nreplace example.org/c => ../c\n",
		"stage/c/go.mod":      "module example.org/c\ngo 1.27.0\n",
		"stage/c/c.go":        "package c\n",
		"vendor/modules.txt":  "## workspace\n",
		"build/Makefile":      "all:\n",
		"env/gce/gci/payload": "data",
	}
}

func TestSourceListWorkspaceDeclarations(t *testing.T) {
	sourceTempDir(t)
	for _, tc := range []struct {
		name, path, contents string
		want                 bool
	}{
		{name: "internal", want: true},
		{"workspace replacement", "go.work", "replace example.org/m => ./stage/b\n", true},
		{"external use", "go.work", "use ../outside\n", false},
		{"duplicate use", "go.work", "use ./stage/c\n", false},
		{"missing module", "go.work", "use ./missing\n", false},
		{"workspace external replacement", "go.work", "replace example.org/d => ../elsewhere\n", false},
		{"module external replacement", "stage/b/go.mod", "replace example.org/d => ../../../outside\n", false},
		{"unchecked module", "stage/b/go.mod", "replace example.org/d => ../../extra\n", false},
		{"noncanonical", "go.work", "replace example.org/d => ./link/../stage/c\n", false},
		{"bad work", "go.work", "?\n", false},
		{"bad module", "stage/c/go.mod", "what\n", false},
		{"version replacement", "stage/c/go.mod", "replace example.org/d => example.org/d v1.2.3\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			files := workspaceInputs()
			if tc.path != "" {
				files[tc.path] += tc.contents
			}
			root := writeWorktree(t, files)
			sum, err := directoryDigest(t.Context(), sourceRoot{path: root, checkout: true, workspace: true})
			c.Assert(err, qt.IsNil)
			c.Assert(sum.files.selfContainedWorkspace(t.Context(), root), qt.Equals, tc.want)
		})
	}
}

func TestSourceListWorkspaceLinks(t *testing.T) {
	sourceTempDir(t)
	for _, tc := range []struct {
		name, link, target string
		want               bool
	}{
		{"makefile", "Makefile", "build/Makefile", true},
		{"directory", "env/gce/ubuntu", "gci", true},
		{"linked source", "alias.go", "stage/c/c.go", false},
		{"nested target", "alias", "env/gce/linux", false},
		{"linked parent", "alias", "env/gce/linux/payload", false},
		{"broken", "unused", "missing", false},
		{"absolute", "alias", "/tmp", false},
		{"outside", "alias", "../outside", false},
		{"dotgit", "alias", ".git", false},
		{"cycle", "alias", "alias", false},
		{"traversal", "alias", "a/../build/Makefile", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			root := writeWorktree(t, workspaceInputs())
			c.Assert(os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: ../metadata"), 0o600), qt.IsNil)
			c.Assert(os.Symlink("gci", filepath.Join(root, "env", "gce", "linux")), qt.IsNil)
			c.Assert(os.Symlink(tc.target, filepath.Join(root, tc.link)), qt.IsNil)
			sum, err := directoryDigest(t.Context(), sourceRoot{path: root, checkout: true, workspace: true})
			ok := err == nil && sum.files.selfContainedWorkspace(t.Context(), root)
			c.Assert(ok, qt.Equals, tc.want)
			if ok {
				_, found := sum.files[tc.link+"\x00"+tc.target]
				c.Assert(found, qt.IsTrue)
			}
			_, err = directoryDigest(t.Context(), sourceRoot{path: root, checkout: true})
			c.Assert(err, qt.IsNotNil)
		})
	}
}

func TestSourceListWorkspaceRechecksInputs(t *testing.T) {
	c := qt.New(t)
	sdk, cache := siblingSDK(t)
	v := &sourceVerifier{scans: make(map[sourceRoot]*sourceScan)}
	root := writeWorktree(t, workspaceInputs())
	_, _, _, files, ok := v.verifyWorkspace(t.Context(), root, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	c.Assert(files["stage/c/go.mod"], qt.Not(qt.Equals), [32]byte{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, _, _, ok = v.verifyWorkspace(ctx, root, sdk, cache)
	c.Assert(ok, qt.IsFalse)
	decl := filepath.Join(root, "stage", "c", "go.mod")
	c.Assert(os.WriteFile(decl, []byte("module example.org/changed\ngo 1.27.0\n"), 0o600), qt.IsNil)
	c.Assert(sourceFiles(files).selfContainedWorkspace(t.Context(), root), qt.IsFalse)
	c.Assert(os.Remove(filepath.Join(root, "vendor", "modules.txt")), qt.IsNil)
	_, _, _, _, ok = v.verifyWorkspace(t.Context(), root, sdk, cache)
	c.Assert(ok, qt.IsFalse)
}
