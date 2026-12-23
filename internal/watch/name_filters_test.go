package watch

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

// nodeModulesFilters is gopls's default directoryFilters, which workspace
// resolution writes into every context that configures no list.
var nodeModulesFilters = []string{"-**/node_modules"}

// writeTree creates each file below root with its parent directories.
func writeTree(t *testing.T, root string, files ...string) {
	t.Helper()
	c := qt.New(t)
	for _, file := range files {
		path := filepath.Join(root, filepath.FromSlash(file))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		write(t, path, "package p\n")
	}
}

// insideNodeModules reports whether a snapshot path below root has a
// node_modules component.
func insideNodeModules(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && slices.Contains(strings.Split(filepath.ToSlash(relative), "/"), "node_modules")
}

// An installed JavaScript frontend can hold far more files than the Go
// checkout. The default filter keeps them out of the inventory, so they are
// never charged to its file or byte limit.
func TestNameFiltersExcludeNodeModulesBeforeTheLimit(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	writeTree(t, root, "go.mod", "main.go", "pkg/a.go", "web/package.json", "web/src/app.ts")
	var installed []string
	for _, dir := range []string{"node_modules/dep", "web/node_modules/dep", "pkg/node_modules/tool"} {
		for i := range 20 {
			installed = append(installed, dir+"/file"+strings.Repeat("x", i)+".go")
		}
	}
	writeTree(t, root, installed...)
	options := Options{Roots: []string{root}, FilterRoot: root, LinkRoot: root, MaxFiles: 16, MaxBytes: 1 << 20, MaxRegistrations: 8}

	_, err = Scan(t.Context(), options)
	assertCode(t, err, contract.CodeResourceExhausted)
	c.Assert(err, qt.ErrorMatches, `.*--max-files or --max-inventory-bytes`)

	options.Filters = nodeModulesFilters
	filtered, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	for path := range filtered.Entries {
		c.Assert(insideNodeModules(root, path), qt.IsFalse, qt.Commentf("%s", path))
	}
	for _, file := range []string{"go.mod", "main.go", "pkg/a.go", "web/src/app.ts"} {
		_, found := filtered.Entries[filepath.Join(root, filepath.FromSlash(file))]
		c.Assert(found, qt.IsTrue, qt.Commentf("%s", file))
	}

	// An unmatched inclusion sends the same exclusion through the general
	// ordered filter rule, which must select the same entries.
	options.Filters = []string{"-**/node_modules", "+absent"}
	general, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(slices.Sorted(maps.Keys(general.Entries)), qt.DeepEquals, slices.Sorted(maps.Keys(filtered.Entries)))
	c.Assert(general.Revision, qt.Equals, filtered.Revision)
}

// Only filters that exclude one literal name at any depth keep the proofs of
// an unfiltered scope; any other filter, including an inclusion, does not.
func TestUnfilteredProofsAcceptOnlyNameExclusions(t *testing.T) {
	for _, test := range []struct {
		filters []string
		want    bool
	}{
		{nil, true},
		{[]string{"-**/node_modules"}, true},
		{[]string{"-**/node_modules/"}, true},
		{[]string{"-**/node_modules", "-**/.cache"}, true},
		{[]string{"-node_modules"}, false},
		{[]string{"-**/web/node_modules"}, false},
		{[]string{"-**/node_*"}, false},
		{[]string{"-**/{a,b}"}, false},
		{[]string{"-**/.."}, false},
		{[]string{"+**/node_modules"}, false},
		{[]string{"-**/node_modules", "+absent"}, false},
		{[]string{"-"}, false},
	} {
		t.Run(strings.Join(test.filters, " "), func(t *testing.T) {
			qt.New(t).Assert(Options{Filters: test.filters}.unfilteredProofs(), qt.Equals, test.want)
		})
	}
}

// Change hints below the checkout ignore Git metadata and excluded names, so
// an install into node_modules wakes no background scan.
func TestHintScopeIgnoresExcludedNames(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "checkout")
	scope := hintScope{root: root, excluded: []string{"node_modules"}, notListed: []string{filepath.Join(root, "worktree")}}
	for _, test := range []struct {
		path string
		want bool
	}{
		{root, true},
		{filepath.Join(root, "main.go"), true},
		{filepath.Join(root, "web", "src", "app.ts"), true},
		{filepath.Join(root, "node_modules"), false},
		{filepath.Join(root, "web", "node_modules", "dep", "index.js"), false},
		{filepath.Join(root, ".git", "index"), false},
		{filepath.Join(root, "worktree", "main.go"), false},
		{filepath.Join(root, "worktree-notes", "main.go"), true},
		{filepath.Join(string(filepath.Separator), "other", "main.go"), false},
	} {
		qt.New(t).Check(scope.includes(test.path), qt.Equals, test.want, qt.Commentf("%s", test.path))
	}
}

// Indexed contexts use change hints. Name filters and excluded roots keep them;
// other filters still make them unavailable.
func TestCheckoutHintsAcceptNameFilters(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	writeTree(t, root, "main.go")
	options := testOptions(root)
	options.FilterRoot = root
	options.Filters = nodeModulesFilters
	options.ExcludedRoots = []string{filepath.Join(root, "worktree")}
	pinned, err := Pin(options)
	c.Assert(err, qt.IsNil)
	snapshot, err := Scan(t.Context(), pinned)
	c.Assert(err, qt.IsNil)
	hints, err := OpenCheckoutHints(t.Context(), root, snapshot, pinned)
	if err == nil {
		c.Assert(hints.Close(), qt.IsNil)
	} else {
		c.Assert(err, qt.Not(qt.ErrorMatches), "filtered checkout observation is unavailable")
	}
	for _, filters := range [][]string{{"-**/node_modules", "+absent"}, {"-generated"}} {
		other := pinned
		other.Filters = filters
		_, err := OpenCheckoutHints(t.Context(), root, snapshot, other)
		c.Assert(err, qt.ErrorMatches, "filtered checkout observation is unavailable")
	}
	elsewhere := pinned
	elsewhere.FilterRoot = filepath.Dir(root)
	_, err = OpenCheckoutHints(t.Context(), root, snapshot, elsewhere)
	c.Assert(err, qt.ErrorMatches, "filtered checkout observation is unavailable")
}
