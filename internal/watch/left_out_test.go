package watch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

const worktreeMarker = "gitdir: /repository/.git/worktrees/other\n"

func leftOutOptions(t *testing.T) Options {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	qt.New(t).Assert(err, qt.IsNil)
	return Options{Roots: []string{root}, FilterRoot: root, LinkRoot: root, Filters: nodeModulesFilters,
		MaxFiles: 1000, MaxBytes: 64 << 20, MaxRegistrations: 64}
}

// put writes a file with an old modification time, which the proofs of an
// unchanged tree require.
func put(t *testing.T, root, name, content string) string {
	t.Helper()
	c := qt.New(t)
	path := filepath.Join(root, filepath.FromSlash(name))
	c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
	write(t, path, content)
	old := time.Now().Add(-time.Hour)
	c.Assert(os.Chtimes(path, old, old), qt.IsNil)
	return path
}

func listed(options Options, snapshot Snapshot) (names []string) {
	for path, entry := range snapshot.Entries {
		relative, err := filepath.Rel(options.FilterRoot, path)
		if err != nil {
			continue
		}
		name := filepath.ToSlash(relative)
		if entry.NotListed() {
			name += " (not listed)"
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestScanLeavesOutHiddenDirectoriesAndOtherCheckouts(t *testing.T) {
	c := qt.New(t)
	options := leftOutOptions(t)
	root := options.Roots[0]
	put(t, root, "go.mod", "module example.com/m\n")
	put(t, root, ".golangci.yml", "version: 2\n")
	put(t, root, "pkg/a.go", "package pkg\n")
	put(t, root, "pkg/.cache/b.go", "package cache\n")
	put(t, root, ".claude/worktrees/one/main.go", "package main\n")
	put(t, root, "worktree/.git", worktreeMarker)
	put(t, root, "worktree/main.go", "package main\n")
	put(t, root, "clone/.git/HEAD", "ref: refs/heads/main\n")
	put(t, root, "clone/go.mod", "module example.com/clone\n")
	// Without a module, the packages of a submodule belong to this one.
	put(t, root, "submodule/.git", "gitdir: ../.git/modules/submodule\n")
	put(t, root, "submodule/s.go", "package submodule\n")

	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(listed(options, snapshot), qt.DeepEquals, []string{
		".", ".claude (not listed)", ".golangci.yml", "clone (not listed)", "go.mod", "pkg", "pkg/.cache (not listed)", "pkg/a.go",
		"submodule", "submodule/s.go", "worktree (not listed)",
	})
	for name, want := range map[string]bool{
		".claude": true, ".claude/worktrees/one/main.go": true, "worktree/main.go": true, "worktrees": false, "pkg/a.go": false, "pkg/new.go": false,
	} {
		c.Check(snapshot.LeavesOut(filepath.Join(root, filepath.FromSlash(name))), qt.Equals, want, qt.Commentf("%s", name))
	}
	_, err = ReadSelectedSource(t.Context(), options, snapshot, filepath.Join(root, "worktree", "main.go"), 1<<20)
	assertCode(t, err, contract.CodePermissionDenied)

	// The content of these directories does not count against the limits.
	options.MaxFiles = len(snapshot.Entries)
	_, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
}

func TestRootInsideALeftOutDirectoryIsListed(t *testing.T) {
	c := qt.New(t)
	options := leftOutOptions(t)
	root := options.Roots[0]
	put(t, root, "go.mod", "module example.com/m\n")
	put(t, root, ".tools/go.mod", "module example.com/tools\n")
	module := filepath.Dir(put(t, root, ".tools/gen/go.mod", "module example.com/gen\n"))
	options.Roots = append(options.Roots, module)
	want := []string{".", ".tools (not listed)", ".tools/gen", ".tools/gen/go.mod", "go.mod"}
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(listed(options, snapshot), qt.DeepEquals, want)
	c.Assert(snapshot.LeavesOut(filepath.Join(module, "go.mod")), qt.IsFalse)
	c.Assert(snapshot.LeavesOut(filepath.Join(root, ".tools", "go.mod")), qt.IsTrue)

	put(t, root, ".tools/gen/main.go", "package main\n")
	again, err := ScanReuse(t.Context(), options, snapshot)
	c.Assert(err, qt.IsNil)
	c.Assert(listed(options, again), qt.DeepEquals, append(want[:4:4], ".tools/gen/main.go", "go.mod"))
}

func TestInclusionFilterListsADirectory(t *testing.T) {
	for _, test := range []struct {
		filter string
		want   []string
	}{
		{"+.github", []string{".", ".cache (not listed)", ".github", ".github/a.go", ".github/tools", ".github/tools/b.go", "other (not listed)"}},
		{"+.github/tools", []string{".", ".cache (not listed)", ".github", ".github/a.go", ".github/tools", ".github/tools/b.go", "other (not listed)"}},
		{"+**/other", []string{".", ".cache (not listed)", ".github (not listed)", "other", "other/c.go"}},
		{"+absent", []string{".", ".cache (not listed)", ".github (not listed)", "other (not listed)"}},
		{"+", []string{".", ".cache", ".cache/d.go", ".github", ".github/a.go", ".github/tools", ".github/tools/b.go", "other", "other/c.go"}},
	} {
		t.Run(test.filter, func(t *testing.T) {
			c := qt.New(t)
			options := leftOutOptions(t)
			root := options.Roots[0]
			put(t, root, ".github/a.go", "package a\n")
			put(t, root, ".github/tools/b.go", "package b\n")
			put(t, root, ".cache/d.go", "package d\n")
			put(t, root, "other/.git", worktreeMarker)
			put(t, root, "other/c.go", "package c\n")
			options.Filters = []string{"-**/node_modules", test.filter}
			snapshot, err := Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			c.Assert(listed(options, snapshot), qt.DeepEquals, test.want)
		})
	}
}

func TestEmbedPatternReachesDirectory(t *testing.T) {
	for _, test := range []struct {
		pattern, directory string
		want               bool
	}{
		{".data", ".data", true},
		{".data/*.json", ".data", true},
		{".data/x/y", ".data/x", true},
		{".d*", ".data", true},
		{"*", ".data", true},
		{"data", ".data", false},
		{"static", "static/.well-known", false},
		{"all:static", "static/.well-known", true},
		{"static/*", "static/.well-known", true},
		{"all:static", "other/.well-known", false},
		{"static", "static/clone", true},
		{"[", ".data", false},
	} {
		qt.New(t).Check(embedReaches(test.pattern, test.directory), qt.Equals, test.want, qt.Commentf("%s %s", test.pattern, test.directory))
	}
}

// Every way to take a snapshot has to agree with a new scan after a change. The
// larger tree is above the size at which the bulk proofs start.
func TestLeftOutDirectoriesInLaterScans(t *testing.T) {
	for _, packages := range []int{4, minimumParallelReuseEntries} {
		t.Run(strconv.Itoa(packages), func(t *testing.T) { checkLaterScans(t, packages, false) })
		t.Run(strconv.Itoa(packages)+" with a link", func(t *testing.T) { checkLaterScans(t, packages, true) })
	}
}

func checkLaterScans(t *testing.T, packages int, link bool) {
	t.Helper()
	const plain = "package pkg\n"
	const embedding = "package pkg\n\nimport \"embed\"\n\n//go:embed .data\nvar data embed.FS\n"
	const embeddingBelow = "package m\n\nimport \"embed\"\n\n//go:embed lib/.shared\nvar data embed.FS\n"
	const embeddingAll = "package pkg\n\nimport \"embed\"\n\n//go:embed all:static\nvar data embed.FS\n"
	c := qt.New(t)
	options, err := Pin(func() Options {
		options := leftOutOptions(t)
		root := options.Roots[0]
		put(t, root, "go.mod", "module example.com/m\n")
		put(t, root, "pkg/a.go", plain)
		put(t, root, "pkg/.data/.deep/one.txt", "1")
		put(t, root, "pkg/static/index.html", "<p>")
		put(t, root, "pkg/static/.well-known/two.txt", "2")
		put(t, root, "worktree/.git", worktreeMarker)
		put(t, root, "worktree/main.go", "package main\n")
		put(t, root, "lib/.shared/four.txt", "4")
		put(t, root, "top.go", "package m\n")
		if link {
			if err := os.Symlink("index.html", filepath.Join(root, "pkg", "static", "link.html")); err != nil {
				t.Skip("symbolic links are not available")
			}
		}
		for i := range packages {
			put(t, root, fmt.Sprintf("lib/p%d/lib.go", i), "package lib\n")
		}
		options.MaxFiles = 4 * (packages + 100)
		return options
	}())
	c.Assert(err, qt.IsNil)
	root := options.Roots[0]
	first, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	observation := NewSnapshotObservation(options, first, nil)
	defer observation.Close()
	checkout := NewCheckoutSnapshotObservation(options, first, nil)
	defer checkout.Close()
	reused, indexed := first, first
	remove := func(name string) func() {
		return func() { c.Assert(os.RemoveAll(filepath.Join(root, filepath.FromSlash(name))), qt.IsNil) }
	}
	save := func(name, content string) func() {
		return func() {
			c.Assert(os.MkdirAll(filepath.Dir(filepath.Join(root, filepath.FromSlash(name))), 0o700), qt.IsNil)
			write(t, filepath.Join(root, filepath.FromSlash(name)), content)
		}
	}
	for _, step := range []struct {
		name   string
		change func()
		has    []string
		hasNot []string
	}{
		{"nothing", func() {}, []string{"pkg/.data (not listed)", "worktree (not listed)", "pkg/static/.well-known (not listed)"}, nil},
		{"file in a left out directory", save("worktree/new.go", "package main\n"), nil, []string{"worktree/new.go"}},
		{"embed", save("pkg/a.go", embedding), []string{"pkg/.data", "pkg/.data/.deep (not listed)"}, nil},
		{"embedded file", save("pkg/.data/three.txt", "3"), []string{"pkg/.data/three.txt"}, nil},
		{"embed with hidden files", save("pkg/b.go", embeddingAll), []string{"pkg/static/.well-known/two.txt"}, nil},
		{"worktree is gone", remove("worktree/.git"), []string{"worktree/main.go"}, []string{"worktree (not listed)"}},
		{"worktree is back", func() {
			save("worktree/.git", worktreeMarker)()
			save("worktree/checked_out.go", "package main\n")()
		}, []string{"worktree (not listed)"}, []string{"worktree/main.go"}},
		{"new hidden directory", save("lib/.new/x.go", "package x\n"), []string{"lib/.new (not listed)"}, nil},
		{"hidden directory is gone", remove("lib/.new"), nil, []string{"lib/.new (not listed)"}},
		{"library", save("lib/p1/lib.go", "package lib // changed\n"), nil, nil},
		{"embed from above", save("top.go", embeddingBelow), []string{"lib/.shared/four.txt"}, nil},
		{"embed from above is gone", save("top.go", "package m // no data\n"), []string{"lib/.shared (not listed)"}, []string{"lib/.shared/four.txt"}},
		{"embed is gone", save("pkg/a.go", plain), []string{"pkg/.data (not listed)"}, []string{"pkg/.data/three.txt"}},
	} {
		step.change()
		want, err := Scan(t.Context(), options)
		c.Assert(err, qt.IsNil, qt.Commentf("%s", step.name))
		names := listed(options, want)
		for _, name := range step.has {
			c.Assert(names, qt.Contains, name, qt.Commentf("%s", step.name))
		}
		for _, name := range step.hasNot {
			c.Assert(names, qt.Not(qt.Contains), name, qt.Commentf("%s", step.name))
		}
		for name, scan := range map[string]func() (Snapshot, error){
			"reuse":                func() (Snapshot, error) { return ScanReuse(t.Context(), options, reused) },
			"checkout":             func() (Snapshot, error) { return ScanIndexedCheckout(t.Context(), options, indexed) },
			"observation":          func() (Snapshot, error) { return observation.Observe(t.Context()) },
			"checkout observation": func() (Snapshot, error) { return checkout.Observe(t.Context()) },
		} {
			got, err := scan()
			c.Assert(err, qt.IsNil, qt.Commentf("%s: %s", step.name, name))
			c.Assert(listed(options, got), qt.DeepEquals, names, qt.Commentf("%s: %s", step.name, name))
			c.Assert(got.Revision, qt.Equals, want.Revision, qt.Commentf("%s: %s", step.name, name))
			c.Assert(got.notListed, qt.DeepEquals, want.notListed, qt.Commentf("%s: %s", step.name, name))
			c.Assert(got.hidden, qt.DeepEquals, want.hidden, qt.Commentf("%s: %s", step.name, name))
			switch name {
			case "reuse":
				reused = got
			case "checkout":
				indexed = got
			}
		}
	}
}

func TestLargeFilesAreObservedWithoutTheirContent(t *testing.T) {
	c := qt.New(t)
	options := leftOutOptions(t)
	root := options.Roots[0]
	put(t, root, "go.mod", "module example.com/m\n")
	const large = 3 << 20
	program := put(t, root, "bin/program", strings.Repeat("a", large))
	put(t, root, "assets/small.bin", "b")
	put(t, root, "big.go", "package m\n//"+strings.Repeat("c", large))
	options.MaxBytes = large + 1<<20 // Enough for one of the large files.
	first, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(first.Entries[program].NotRead(), qt.IsTrue)
	c.Assert(first.Entries[program].Size, qt.Equals, int64(large))
	c.Assert(first.Entries[filepath.Join(root, "big.go")].NotRead(), qt.IsFalse)
	c.Assert(first.Entries[filepath.Join(root, "assets", "small.bin")].NotRead(), qt.IsFalse)
	c.Assert(first.Bytes < options.MaxBytes, qt.IsTrue)

	same, err := ScanReuse(t.Context(), options, first)
	c.Assert(err, qt.IsNil)
	c.Assert(same.Revision, qt.Equals, first.Revision)
	c.Assert(same.Bytes, qt.Equals, first.Bytes)

	source, err := ReadSelectedSource(t.Context(), options, first, program, large)
	c.Assert(err, qt.IsNil)
	c.Assert(first.Entries[program].MatchesContent(source.Data), qt.IsTrue)
	c.Assert(first.Entries[program].MatchesContent(source.Data[1:]), qt.IsFalse)

	// The new program has the same size. Its time tells the two apart.
	write(t, program, strings.Repeat("z", large))
	changed, err := ScanReuse(t.Context(), options, first)
	c.Assert(err, qt.IsNil)
	c.Assert(changed.Revision, qt.Not(qt.Equals), first.Revision)
	fresh, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(changed.Revision, qt.Equals, fresh.Revision)
	_, err = ReadSelectedSource(t.Context(), options, first, program, large)
	c.Assert(err, qt.IsNotNil)

	// A program that shrinks below the threshold becomes an ordinary file.
	write(t, program, "small")
	small, err := ScanReuse(t.Context(), options, changed)
	c.Assert(err, qt.IsNil)
	c.Assert(small.Entries[program].NotRead(), qt.IsFalse)
	fresh, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(small.Revision, qt.Equals, fresh.Revision)
}

func TestBudgetFailureNamesTheLargestDirectories(t *testing.T) {
	c := qt.New(t)
	options := leftOutOptions(t)
	root := options.Roots[0]
	put(t, root, "go.mod", "module example.com/m\n")
	put(t, root, "pkg/a.go", "package pkg\n")
	for i := range 60 {
		put(t, root, "web/assets/f"+strings.Repeat("x", i), "asset")
		put(t, root, ".hidden/f"+strings.Repeat("x", i), "hidden")
		put(t, root, "node_modules/f"+strings.Repeat("x", i), "installed")
	}
	for i := range 20 {
		put(t, root, "docs/f"+strings.Repeat("x", i), "document")
	}
	options.MaxFiles = 50
	refusal := func(options Options) contract.Failure {
		_, err := Scan(t.Context(), options)
		assertCode(t, err, contract.CodeResourceExhausted)
		failure, _ := errors.AsType[*contract.Error](err)
		return failure.Data()
	}
	failure := refusal(options)
	c.Assert(failure.LargestDirectories(), qt.Equals, "web/assets (61 entries, 0 MiB), docs (21 entries, 0 MiB)")
	c.Assert(failure.Message, qt.Contains, "directoryFilters")
	c.Assert(failure.WithoutPaths().Message, qt.Not(qt.Contains), "web")
	c.Assert(failure.WithoutPaths().Message, qt.Contains, "directoryFilters")

	// A module inside the root is a root of its own. Its files count once.
	nested := options
	nested.Roots = []string{root, filepath.Join(root, "docs")}
	c.Assert(refusal(nested).LargestDirectories(), qt.Equals, "web/assets (61 entries, 0 MiB), docs (20 entries, 0 MiB)")

	// Files outside the selected directory are walked, but do not count.
	filtered := options
	filtered.Filters = []string{"-**/node_modules", "-docs", "-web", "+web/assets/keep"}
	for i := range 60 {
		put(t, root, "web/assets/keep/f"+strings.Repeat("x", i), "kept")
		c.Assert(os.MkdirAll(filepath.Join(root, "empty", "d"+strings.Repeat("x", i)), 0o700), qt.IsNil)
	}
	c.Assert(refusal(filtered).LargestDirectories(), qt.Equals, "empty (61 entries, 0 MiB), web/assets (61 entries, 0 MiB)")

	// An embedded directory uses the budget although its name is hidden.
	embedded := leftOutOptions(t)
	embedded.MaxFiles = 50
	put(t, embedded.Roots[0], "a.go", "package a\n\nimport _ \"embed\"\n\n//go:embed .data/fx\nvar data string\n")
	for i := range 60 {
		put(t, embedded.Roots[0], ".data/f"+strings.Repeat("x", i), "data")
	}
	c.Assert(refusal(embedded).LargestDirectories(), qt.Equals, ".data (61 entries, 0 MiB)")
}

// The Go command does not embed files of another module, and a worktree below a
// checkout is another version of the same files.
func TestEmbedPatternDoesNotReachAnotherCheckout(t *testing.T) {
	c := qt.New(t)
	options := leftOutOptions(t)
	root := options.Roots[0]
	put(t, root, "a.go", "package a\n\nimport \"embed\"\n\n//go:embed all:data all:.agent\nvar data embed.FS\n")
	put(t, root, "data/one.txt", "1")
	put(t, root, "data/worktree/.git", worktreeMarker)
	put(t, root, "data/worktree/main.go", "package main\n")
	put(t, root, "data/clone/.git/HEAD", "ref: refs/heads/main\n")
	put(t, root, "data/clone/go.mod", "module example.com/clone\n")
	put(t, root, ".agent/two.txt", "2")
	put(t, root, ".agent/.worktree/.git", "gitdir: worktrees/linked\n")
	put(t, root, ".agent/.worktree/main.go", "package main\n")
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	names := listed(options, snapshot)
	for _, name := range []string{"data/one.txt", "data/worktree (not listed)", "data/clone (not listed)", ".agent/two.txt", ".agent/.worktree (not listed)"} {
		c.Assert(names, qt.Contains, name)
	}
}

func TestHintScopeIgnoresLeftOutDirectories(t *testing.T) {
	c := qt.New(t)
	root := filepath.Join(string(filepath.Separator), "checkout")
	scope := hintScope{root: root, hidden: []string{".data", ".env"}, notListed: []string{filepath.Join(root, "worktree")}}
	var got []string
	for _, name := range []string{"main.go", ".claude/x", "pkg/.cache/x.go", "worktree/main.go", "worktrees/main.go", ".env", "pkg/.data/one.txt"} {
		if scope.includes(filepath.Join(root, filepath.FromSlash(name))) {
			got = append(got, name)
		}
	}
	c.Assert(got, qt.DeepEquals, []string{"main.go", "worktrees/main.go", ".env", "pkg/.data/one.txt"})
}
