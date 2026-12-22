package watch

import (
	"fmt"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

// The mixed-workspace profile selects hundreds of individual packages.
// Include a miss, an ancestor, a selected directory, and a file below it.
func BenchmarkLiteralDirectoryFilters(b *testing.B) {
	values := []string{"-"}
	for i := range 687 {
		values = append(values, fmt.Sprintf("+module/section%d/package%d", i%16, i))
	}
	filters, err := parseFilters(values)
	if err != nil {
		b.Fatal(err)
	}
	roots := []string{b.TempDir()}
	paths := []string{"module/excluded", "module/section14", "module/section14/package686", "module/section14/package686/nested/file.go"}
	for i := range paths {
		paths[i] = filepath.Join(roots[0], paths[i])
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		path := paths[i]
		include, descend := filterPath(roots, filters, path)
		if include != (i >= 2) || descend != (i != 0) {
			b.Fatalf("unexpected selection %v/%v for %q", include, descend, path)
		}
		i = (i + 1) % len(paths)
	}
}

func TestLiteralDirectoryInventory(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	writeTree(t, root, "module/lib/util/first.go", "module/lib/util/tree/second.go", "module/lib/utils/third.go", "module/lib/util.go", "unrelated/util/ignored.go")
	options := Options{Roots: []string{root}, FilterRoot: root, LinkRoot: root, Filters: []string{"-", "+pkg", "+module/lib/util/", "+module/lib/util/subdir"}, MaxFiles: 100, MaxBytes: 1 << 20, MaxRegistrations: 1}
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	for _, p := range []string{"module/lib/util/first.go", "module/lib/util/tree/second.go"} {
		_, ok := before.Entries[filepath.Join(root, p)]
		c.Assert(ok, qt.IsTrue, qt.Commentf("%s", p))
	}
	for _, p := range []string{"module/lib/utils/third.go", "module/lib/util.go", "unrelated/util/ignored.go"} {
		_, ok := before.Entries[filepath.Join(root, p)]
		c.Assert(ok, qt.IsFalse, qt.Commentf("%s", p))
	}
	writeTree(t, root, "pkg/added.go")
	after, err := ScanReuse(t.Context(), options, before)
	c.Assert(err, qt.IsNil)
	_, ok := after.Entries[filepath.Join(root, "pkg", "added.go")]
	c.Assert(ok, qt.IsTrue)
}

func TestLiteralDirectorySelection(t *testing.T) {
	root := t.TempDir()
	roots := []string{root}
	for _, test := range []struct {
		name    string
		rules   []string
		literal bool
	}{
		{"separate packages", []string{"-", "+lib/pkg/", "+lib-extra", "+other/core", "+lib/pkg"}, true},
		{"overlap", []string{"-**", "+other/core", "+lib/pkg", "+lib"}, true},
		{"root", []string{"-", "+."}, true},
		{"punctuation", []string{"-", "+lib/a.b", "+mod,v1", "+日本/語", "+\uFFFD"}, true},
		{"negative rule", []string{"-", "+lib", "-lib/pkg", "+lib/pkg/internal"}, false},
		{"glob", []string{"-", "+lib/*", "+other"}, false},
		{"braces", []string{"-", "+{lib,other}"}, false},
		{"class", []string{"-", "+lib/[ab]"}, false},
		{"single character", []string{"-", "+lib/?"}, false},
		{"include everything", []string{"-", "+"}, false},
		{"no leading exclusion", []string{"+lib/pkg"}, false},
		{"default exclusion", []string{"-**/node_modules"}, false},
		{"noncanonical", []string{"-", "+lib//pkg"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			set, err := parseFilters(test.rules)
			c.Assert(err, qt.IsNil)
			c.Assert(len(set.paths) != 0, qt.Equals, test.literal)
			reference := directoryFilters{ordered: set.ordered}
			for _, name := range []string{".", "lib", "lib/pkg", "lib/pkg/b.go", "lib/pkg/internal", "lib/pkg2", "lib-/child",
				"lib-extra/child", "lib/a.b", "lib/aXb", "lib/z", "other", "other/core", "other/file", "node_modules/inner",
				"日本", "日本/語/package", "mod,v1", "lib\nhidden", "lib/pkg/new\nline", "notfound", "\uFFFD", "\xff"} {
				path := filepath.Join(root, filepath.FromSlash(name))
				in, down := filterPath(roots, set, path)
				wantIn, wantDown := filterPath(roots, reference, path)
				c.Assert([2]bool{in, down}, qt.Equals, [2]bool{wantIn, wantDown}, qt.Commentf("path %q", name))
			}
		})
	}
}
