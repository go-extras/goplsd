//go:build linux || darwin

package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

// pnpm installs packages under node_modules/.pnpm and links them into place.
// The inventory never resolves a link below an excluded name, so the links
// cannot charge the linked trees again. Filters apply to logical paths: a
// link named node_modules is excluded, and a link from elsewhere into
// node_modules is read under its own name, as gopls sees it.
func TestNameFiltersSkipLinksBelowExcludedNames(t *testing.T) {
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	writeTree(t, root, "go.mod", "pkg/a.go", "lib/keep.go")
	store := "node_modules/.pnpm/dep@1.0.0/node_modules/dep"
	var installed []string
	for i := range 40 {
		installed = append(installed, fmt.Sprintf("%s/file-%02d.js", store, i))
	}
	writeTree(t, root, installed...)
	for link, target := range map[string]string{
		"node_modules/dep":    ".pnpm/dep@1.0.0/node_modules/dep",
		"node_modules/escape": "../pkg",
		"lib/node_modules":    "../pkg",
		"lib/dep":             "../node_modules/.pnpm/dep@1.0.0/node_modules/dep",
	} {
		c.Assert(os.Symlink(target, filepath.Join(root, filepath.FromSlash(link))), qt.IsNil)
	}
	options := Options{Roots: []string{root}, FilterRoot: root, LinkRoot: root, Filters: nodeModulesFilters,
		MaxFiles: 56, MaxBytes: 1 << 20, MaxRegistrations: 8}
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	for path := range snapshot.Entries {
		c.Assert(insideNodeModules(root, path), qt.IsFalse, qt.Commentf("%s", path))
	}
	_, found := snapshot.Entries[filepath.Join(root, "lib", "dep", "file-00.js")]
	c.Assert(found, qt.IsTrue)
	_, found = snapshot.Entries[filepath.Join(root, "pkg", "a.go")]
	c.Assert(found, qt.IsTrue)

	// Without the filter, the store and both links into it are charged.
	options.Filters = nil
	_, err = Scan(t.Context(), options)
	c.Assert(err, qt.ErrorMatches, `resource_exhausted: .*--max-files or --max-inventory-bytes`)
}

// The default filter must not cost a checkout the proof of an unchanged
// inventory, neither before node_modules is installed nor after it.
func TestNameFiltersKeepUnchangedProofs(t *testing.T) {
	if !parallelReuseSupported() {
		t.Skip("parallel validation is unavailable")
	}
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	old := time.Now().Add(-time.Hour)
	for i := range minimumParallelReuseEntries {
		path := filepath.Join(root, fmt.Sprintf("file-%03d.go", i))
		write(t, path, "package fixture\n")
		c.Assert(os.Chtimes(path, old, old), qt.IsNil)
	}
	options, err := Pin(Options{Roots: []string{root}, FilterRoot: root, Filters: nodeModulesFilters,
		MaxFiles: minimumParallelReuseEntries + 8, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	baseline, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(baseline.reuseTree, qt.IsNotNil)
	current, reused, err := reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsTrue)
	c.Assert(current.Revision, qt.Equals, baseline.Revision)

	general := options
	general.Filters = []string{"-**/node_modules", "+absent"}
	_, reused, err = reuseUnchangedSnapshot(t.Context(), general, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsFalse)

	var installed []string
	for i := range 16 {
		installed = append(installed, fmt.Sprintf("node_modules/dep/file-%02d.js", i))
	}
	writeTree(t, root, installed...)
	current, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsTrue)
	c.Assert(current.Revision, qt.Equals, baseline.Revision)
	after, err := ScanReuse(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(after.Revision, qt.Equals, baseline.Revision)
	for path := range after.Entries {
		c.Assert(insideNodeModules(root, path), qt.IsFalse, qt.Commentf("%s", path))
	}
}

// Coding agents keep dozens of worktrees below the main checkout. They must not
// cost it the proof of an unchanged inventory.
func TestExcludedWorktreesKeepUnchangedProofs(t *testing.T) {
	for _, layout := range []string{"parallel", "subtrees"} {
		t.Run(layout, func(t *testing.T) {
			c := qt.New(t)
			root := parallelReuseTempDir(t)
			old := time.Now().Add(-time.Hour)
			for i := range minimumParallelReuseEntries {
				path := filepath.Join(root, "pkg", fmt.Sprintf("file-%03d.go", i))
				writeTree(t, root, fmt.Sprintf("pkg/file-%03d.go", i))
				c.Assert(os.Chtimes(path, old, old), qt.IsNil)
			}
			first, second := filepath.Join(root, "pkg", "wt"), filepath.Join(root, "pkg", "wt-2")
			writeTree(t, root, "pkg/wt/go.mod", "pkg/wt-2/go.mod", "pkg/wt-2-notes/readme.txt")
			if layout == "subtrees" {
				c.Assert(os.Symlink("pkg/file-000.go", filepath.Join(root, "alias.go")), qt.IsNil)
			}
			options, err := Pin(Options{Roots: []string{root}, FilterRoot: root, LinkRoot: root, Filters: nodeModulesFilters,
				ExcludedRoots: []string{first, second}, MaxFiles: minimumParallelReuseEntries + 16, MaxBytes: 1 << 20, MaxRegistrations: 1})
			c.Assert(err, qt.IsNil)
			baseline, err := Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			c.Assert(baseline.reuseTree, qt.IsNotNil)
			c.Assert(baseline.reuseTree.subtrees, qt.Equals, layout == "subtrees")
			for _, path := range []string{first, second} {
				_, found := baseline.Entries[path]
				c.Assert(found, qt.IsFalse)
			}
			_, found := baseline.Entries[filepath.Join(root, "pkg", "wt-2-notes", "readme.txt")]
			c.Assert(found, qt.IsTrue)

			proves := func() bool {
				t.Helper()
				if layout == "parallel" {
					_, reused, err := reuseUnchangedSnapshot(t.Context(), options, baseline)
					c.Assert(err, qt.IsNil)
					return reused
				}
				s := scanner{ctx: t.Context(), previous: baseline.Entries, subtrees: baseline.reuseTree, cutoff: time.Now().Add(-sourceModTimeCutoff)}
				index, found := s.bulkSubtreeIndex(filepath.Join(root, "pkg"))
				c.Assert(found, qt.IsTrue)
				directory, err := os.OpenRoot(root)
				c.Assert(err, qt.IsNil)
				defer func() { c.Check(directory.Close(), qt.IsNil) }()
				info, err := directory.Lstat("pkg")
				c.Assert(err, qt.IsNil)
				return s.verifyBulkSubtree(directory, "pkg", info, index, &s.bulk)
			}
			supported := parallelReuseSupported()
			if layout == "subtrees" {
				supported = bulkSubtreeLayout(options, baseline)
			}
			settle := func(path string) {
				t.Helper()
				c.Assert(os.Chtimes(path, old, old), qt.IsNil)
			}
			settle(filepath.Join(root, "pkg", "wt-2-notes", "readme.txt"))
			baseline, err = Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			c.Assert(proves(), qt.Equals, supported)

			// Work in a nested checkout does not concern this one.
			writeTree(t, root, "pkg/wt/main.go", "pkg/node_modules/dep/index.js")
			c.Assert(proves(), qt.Equals, supported)
			after, err := ScanReuse(t.Context(), options, baseline)
			c.Assert(err, qt.IsNil)
			c.Assert(after.Revision, qt.Equals, baseline.Revision)

			// Any other new name does.
			writeTree(t, root, "pkg/wt-3/main.go")
			c.Assert(proves(), qt.IsFalse)
			after, err = ScanReuse(t.Context(), options, baseline)
			c.Assert(err, qt.IsNil)
			_, found = after.Entries[filepath.Join(root, "pkg", "wt-3", "main.go")]
			c.Assert(found, qt.IsTrue)
			c.Assert(os.RemoveAll(filepath.Join(root, "pkg", "wt-3")), qt.IsNil)

			// An excluded name must not stand in for a missing one.
			c.Assert(proves(), qt.Equals, supported)
			c.Assert(os.Remove(filepath.Join(root, "pkg", "file-000.go")), qt.IsNil)
			c.Assert(proves(), qt.IsFalse)
		})
	}
}

// The source that embeds a hidden directory can be outside the subtree that a
// later scan would take over without a walk.
func TestSubtreeWithAnEmbeddedDirectoryIsWalkedAgain(t *testing.T) {
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	old := time.Now().Add(-time.Hour)
	names := []string{"lib/.shared/data.txt", "lib/.shared/more.txt"}
	for i := range minimumParallelReuseEntries {
		names = append(names, fmt.Sprintf("lib/file-%03d.go", i))
	}
	writeTree(t, root, names...)
	source := filepath.Join(root, "top.go")
	write(t, source, "package m\n\nimport \"embed\"\n\n//go:embed lib/.shared\nvar data embed.FS\n")
	for _, name := range append(names, "top.go") {
		c.Assert(os.Chtimes(filepath.Join(root, filepath.FromSlash(name)), old, old), qt.IsNil)
	}
	c.Assert(os.Symlink("lib/file-000.go", filepath.Join(root, "alias.go")), qt.IsNil)
	options, err := Pin(Options{Roots: []string{root}, FilterRoot: root, LinkRoot: root,
		MaxFiles: minimumParallelReuseEntries + 16, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	data := filepath.Join(root, "lib", ".shared", "data.txt")
	_, listed := before.Entries[data]
	c.Assert(listed, qt.IsTrue)

	write(t, source, "package m\n")
	want, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	got, err := ScanReuse(t.Context(), options, before)
	c.Assert(err, qt.IsNil)
	_, listed = got.Entries[data]
	c.Assert(listed, qt.IsFalse)
	c.Assert(got.Revision, qt.Equals, want.Revision)
}
