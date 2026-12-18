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

// The default filter must not cost a checkout without node_modules the proof
// of an unchanged inventory. When node_modules appears, the proof fails and
// the ordinary walk leaves it out, so the inventory stays the same.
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
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsFalse)
	after, err := ScanReuse(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(after.Revision, qt.Equals, baseline.Revision)
	for path := range after.Entries {
		c.Assert(insideNodeModules(root, path), qt.IsFalse, qt.Commentf("%s", path))
	}
}
