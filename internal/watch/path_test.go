package watch

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestSymlinkDotDotMatchesNativeTargetAndFreshness(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	for _, directory := range []string{"a/config", "b/deep", "b/config"} {
		c.Assert(os.MkdirAll(filepath.Join(root, directory), 0o700), qt.IsNil)
	}
	a := filepath.Join(root, "a", "config", "go.mod")
	b := filepath.Join(root, "b", "config", "go.mod")
	write(t, a, "module example/a\n")
	write(t, b, "module example/b\n")
	symlink(t, filepath.FromSlash("../b/deep"), filepath.Join(root, "a", "link"))
	// Do not use filepath.Join for this target: the raw '..' is the behavior
	// being tested, and Unix applies it after resolving a/link.
	symlink(t, filepath.FromSlash("a/link/../config"), filepath.Join(root, "jump"))
	selected := filepath.Join(root, "jump", "go.mod")
	// #nosec G304 -- Reads only the owned fixture through its test-created link to verify native path semantics.
	actual, err := os.ReadFile(selected)
	c.Assert(err, qt.IsNil)
	actualTarget, decoy := b, a
	want := "module example/b\n"
	if runtime.GOOS == "windows" {
		actualTarget, decoy, want = a, b, "module example/a\n"
	}
	c.Assert(string(actual), qt.Equals, want)
	options := testOptions(root)
	options.Filters = []string{"-jump", "-a", "-b"}
	options.Files = []string{selected}
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Check(before.HasAliases, qt.IsTrue)
	c.Check(before.Entries[selected].Digest, qt.Equals, sha256.Sum256(actual))
	write(t, decoy, "module example/decoy-updated\n")
	decoyChanged, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Check(decoyChanged.HasAliases, qt.IsTrue)
	c.Check(decoyChanged.Revision, qt.Equals, before.Revision)
	write(t, actualTarget, "module example/actual-updated\n")
	// #nosec G304 -- Reads only the owned fixture through its test-created link to verify native path semantics.
	updated, err := os.ReadFile(selected)
	c.Assert(err, qt.IsNil)
	c.Assert(string(updated), qt.Equals, "module example/actual-updated\n")
	after, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Check(after.Entries[selected].Digest, qt.Equals, sha256.Sum256(updated))
	c.Check(after.Revision, qt.Not(qt.Equals), decoyChanged.Revision)
}

func TestSymlinkDotDotCannotUndoIntermediateExclusion(t *testing.T) {
	for _, test := range []struct {
		name          string
		configuration bool
	}{
		{"source link", false},
		{"forced configuration", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			for _, directory := range []string{"a/config", "b/deep", "b/config"} {
				c.Assert(os.MkdirAll(filepath.Join(root, directory), 0o700), qt.IsNil)
			}
			write(t, filepath.Join(root, "a", "config", "go.mod"), "module example/a\n")
			write(t, filepath.Join(root, "b", "config", "go.mod"), "module example/b\n")
			symlink(t, filepath.FromSlash("../b/deep"), filepath.Join(root, "a", "link"))
			symlink(t, filepath.FromSlash("a/link/../config"), filepath.Join(root, "jump"))
			selected := filepath.Join(root, "jump", "go.mod")
			options := testOptions(root)
			options.Filters = []string{"-a", "-b", "-jump"}
			options.ExcludedRoots = []string{filepath.Join(root, "b", "deep")}
			if test.configuration {
				options.Files = []string{selected}
			} else {
				selected = filepath.Join(root, "selected.mod")
				symlink(t, filepath.FromSlash("jump/go.mod"), selected)
			}
			// #nosec G304 -- Reads only the owned fixture through its test-created link to verify native path semantics.
			actual, err := os.ReadFile(selected)
			c.Assert(err, qt.IsNil)
			snapshot, err := Scan(t.Context(), options)
			if runtime.GOOS == "windows" {
				// Windows never enters b/deep in this path: it cleans the
				// link/.. pair before following the intermediate symlink.
				c.Assert(string(actual), qt.Equals, "module example/a\n")
				c.Assert(err, qt.IsNil)
				c.Assert(snapshot.Entries[selected].Digest, qt.Equals, sha256.Sum256(actual))
				return
			}
			c.Assert(string(actual), qt.Equals, "module example/b\n")
			assertCode(t, err, contract.CodePermissionDenied)
		})
	}
}

func TestSymlinkDotDotCrossesOnlyPinnedSourceAuthorities(t *testing.T) {
	for _, test := range []struct {
		name    string
		granted bool
	}{
		{"approved external root", true},
		{"unapproved external root", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			parent := t.TempDir()
			root, external := filepath.Join(parent, "main"), filepath.Join(parent, "external")
			c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
			for _, directory := range []string{"a/config", "b/deep", "b/config"} {
				c.Assert(os.MkdirAll(filepath.Join(external, directory), 0o700), qt.IsNil)
			}
			write(t, filepath.Join(external, "a", "config", "go.mod"), "module example/a\n")
			write(t, filepath.Join(external, "b", "config", "go.mod"), "module example/b\n")
			symlink(t, filepath.FromSlash("../b/deep"), filepath.Join(external, "a", "link"))
			symlink(t, filepath.FromSlash("../external/a/link/../config"), filepath.Join(root, "jump"))
			selected := filepath.Join(root, "jump", "go.mod")
			// #nosec G304 -- Reads only the owned fixture through its test-created link to verify native path semantics.
			actual, err := os.ReadFile(selected)
			c.Assert(err, qt.IsNil)
			options := testOptions(root)
			options.Filters = []string{"-a", "-b", "-jump"}
			options.Files = []string{selected}
			if test.granted {
				options.Roots = append(options.Roots, external)
			}
			snapshot, err := Scan(t.Context(), options)
			if !test.granted {
				assertCode(t, err, contract.CodePermissionDenied)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Assert(snapshot.Entries[selected].Digest, qt.Equals, sha256.Sum256(actual))
		})
	}
}

func TestConfigurationNavigationHandleDoesNotGrantSiblingReads(t *testing.T) {
	for _, test := range []struct {
		name, selected string
		allowed        bool
	}{
		{"declared exact file", "go.work", true},
		{"undeclared sibling file", "private.go", false},
		{"undeclared parent directory", ".", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			parent := t.TempDir()
			root, external := filepath.Join(parent, "main"), filepath.Join(parent, "external")
			c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
			c.Assert(os.Mkdir(external, 0o700), qt.IsNil)
			workfile := filepath.Join(external, "go.work")
			write(t, workfile, "go 1.27\n")
			write(t, filepath.Join(external, "private.go"), "package private\n")
			selected := filepath.Join(root, "selected")
			symlink(t, filepath.FromSlash("../external/"+test.selected), selected)
			options := testOptions(root)
			options.Files = []string{workfile}
			snapshot, err := Scan(t.Context(), options)
			if !test.allowed {
				assertCode(t, err, contract.CodePermissionDenied)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Assert(snapshot.Entries[selected].Digest, qt.Equals, sha256.Sum256([]byte("go 1.27\n")))
		})
	}
}

func TestMissingConfigurationScopesPreserveNarrowAuthority(t *testing.T) {
	for _, test := range []struct {
		name, scope string
	}{
		{"missing file", "go.work"},
		{"missing configuration tree", "pending/vendor"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root, external := t.TempDir(), t.TempDir()
			private := filepath.Join(external, "private.go")
			write(t, private, "package private\n")
			options := testOptions(root)
			options.Files = []string{filepath.Join(external, test.scope)}
			snapshot, err := Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			c.Assert(snapshot.Entries, qt.HasLen, 1)
			symlink(t, private, filepath.Join(root, "selected.go"))
			_, err = Scan(t.Context(), options)
			assertCode(t, err, contract.CodePermissionDenied)
		})
	}
}

func TestSymlinkDotDotDoesNotEraseInvalidUnixPrefixes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix requires each prefix to exist as a directory before applying dot-dot")
	}
	for _, test := range []struct {
		name, target string
	}{
		{"missing prefix", "missing/../go.mod"},
		{"regular prefix", "regular/../go.mod"},
		{"file with trailing separator", "regular/"},
		{"file with trailing dot", "regular/."},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			write(t, filepath.Join(root, "go.mod"), "module example/main\n")
			write(t, filepath.Join(root, "regular"), "not a directory")
			selected := filepath.Join(root, "selected")
			symlink(t, test.target, selected)
			// #nosec G304 -- Reads only the owned fixture through its test-created link to verify native path semantics.
			_, err := os.ReadFile(selected)
			c.Assert(err, qt.IsNotNil)
			_, err = Scan(t.Context(), testOptions(root))
			c.Assert(err, qt.IsNotNil)
		})
	}
}

func TestSymlinkResolutionBoundsChainsAndCycles(t *testing.T) {
	for _, test := range []struct {
		name  string
		count int
		cycle bool
		code  contract.Code
	}{
		{"forty links", 40, false, ""},
		{"forty-one links", 41, false, contract.CodeInvalidConfiguration},
		{"cycle", 2, true, contract.CodeInvalidConfiguration},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			write(t, filepath.Join(root, "go.mod"), "module example/main\n")
			for index := test.count - 1; index >= 0; index-- {
				target := "go.mod"
				if index < test.count-1 {
					target = fmt.Sprintf("link-%02d", index+1)
				} else if test.cycle {
					target = "link-00"
				}
				symlink(t, target, filepath.Join(root, fmt.Sprintf("link-%02d", index)))
			}
			selected := filepath.Join(root, "link-00")
			options := testOptions(root)
			options.Filters = []string{"-link-*"}
			options.Files = []string{selected}
			snapshot, err := Scan(t.Context(), options)
			if test.code != "" {
				assertCode(t, err, test.code)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Assert(snapshot.Entries[selected].Digest, qt.Equals, sha256.Sum256([]byte("module example/main\n")))
		})
	}
}

func TestSymlinkResolutionBoundsRetainedHandlesIndependentlyOfInventory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cleans each a/.. pair before resolving filesystem entries")
	}
	for _, test := range []struct {
		name    string
		repeats int
		allowed bool
	}{
		{"traversal is independent of the one-file inventory budget", 4, true},
		{"retained handle limit", maxResolutionDirectories + 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			c.Assert(os.Mkdir(filepath.Join(root, "a"), 0o700), qt.IsNil)
			write(t, filepath.Join(root, "go.mod"), "module example/main\n")
			selected := filepath.Join(root, "selected")
			symlink(t, strings.Repeat("a/../", test.repeats)+"go.mod", selected)
			// #nosec G304 -- Reads only the owned fixture through its test-created link to verify native path semantics.
			actual, err := os.ReadFile(selected)
			c.Assert(err, qt.IsNil)
			options := testOptions(root)
			options.Filters = []string{"-"}
			options.Files = []string{selected}
			options.MaxFiles = 1
			snapshot, err := Scan(t.Context(), options)
			if !test.allowed {
				assertCode(t, err, contract.CodeResourceExhausted)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Assert(snapshot.Entries, qt.HasLen, 1)
			c.Assert(snapshot.Entries[selected].Digest, qt.Equals, sha256.Sum256(actual))
		})
	}
}

func TestSymlinkResolutionBoundsRawComponentWork(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cleans dot components before per-entry resolution")
	}
	c := qt.New(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "go.mod"), "module example/main\n")
	// Each link target remains below the native path length limit, while their
	// combined work exceeds the resolver budget without opening directories.
	for index := 15; index >= 0; index-- {
		target := "go.mod"
		if index < 15 {
			target = fmt.Sprintf("link-%d", index+1)
		}
		symlink(t, strings.Repeat("./", 300)+target, filepath.Join(root, fmt.Sprintf("link-%d", index)))
	}
	selected := filepath.Join(root, "link-0")
	// #nosec G304 -- Reads only the owned fixture through its test-created link to verify native path semantics.
	_, err := os.ReadFile(selected)
	c.Assert(err, qt.IsNil)
	options := testOptions(root)
	options.Filters = []string{"-"}
	options.Files = []string{selected}
	options.MaxFiles = 1
	_, err = Scan(t.Context(), options)
	assertCode(t, err, contract.CodeResourceExhausted)
}

func TestGoAliasesNamesOnlyLinksThatGoFollows(t *testing.T) {
	for _, test := range []struct {
		link      string
		directory bool
		child     string
		want      bool
	}{
		{link: ".stignore"},
		{link: "Makefile"},
		{link: "README.md"},
		{link: "_ignored.go"},
		{link: "example_test.go", want: true},
		{link: "asm_amd64.s", want: true},
		{link: "go.mod", want: true},
		{link: "alternative.mod", want: true},
		{link: "go.work", want: true},
		{link: "modules.txt", want: true},
		{link: "linked", directory: true, want: true},
		{link: "testdata/linked-data", directory: true, child: "data.json"},
		{link: "testdata/linked-go", directory: true, child: "file.go", want: true},
		{link: "testdata/linked-module", directory: true, child: "go.mod", want: true},
	} {
		t.Run(test.link, func(t *testing.T) {
			c := qt.New(t)
			root, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			target := filepath.Join(root, "target")
			if test.directory {
				c.Assert(os.Mkdir(target, 0o700), qt.IsNil)
				if test.child != "" {
					write(t, filepath.Join(target, test.child), "fixture data\n")
				}
			} else {
				write(t, target, "package target\n")
			}
			link := filepath.Join(root, test.link)
			c.Assert(os.MkdirAll(filepath.Dir(link), 0o700), qt.IsNil)
			relative, err := filepath.Rel(filepath.Dir(link), target)
			c.Assert(err, qt.IsNil)
			symlink(t, relative, link)
			snapshot, err := Scan(t.Context(), testOptions(root))
			c.Assert(err, qt.IsNil)
			c.Check(snapshot.HasAliases, qt.IsTrue)
			c.Check(snapshot.GoAliases, qt.Equals, test.want)
		})
	}
}
