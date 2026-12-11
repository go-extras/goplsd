package watch

import (
	"context"
	"crypto/sha256"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

const (
	linkedSource  = "package tests\n\nconst Linked = 1\n"
	siblingSource = "package tests\n\nconst Sibling = 1\n"
)

// linkedCheckout is a checkout whose selected module, client, does not cover
// the tests directory. Options read client only.
type linkedCheckout struct {
	outer, root, client, link, target string
	options                           Options
}

func newLinkedCheckout(t *testing.T) linkedCheckout {
	t.Helper()
	c := qt.New(t)
	outer, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	root := filepath.Join(outer, "checkout")
	fixture := linkedCheckout{outer: outer, root: root, client: filepath.Join(root, "client"),
		link: filepath.Join(root, "client", "example_test.go"), target: filepath.Join(root, "tests", "ex", "example_test.go")}
	for _, directory := range []string{".git", "client", "tests/ex"} {
		c.Assert(os.MkdirAll(filepath.Join(root, filepath.FromSlash(directory)), 0o700), qt.IsNil)
	}
	write(t, filepath.Join(root, ".git", "config"), "[core]\n")
	write(t, filepath.Join(root, "go.work"), "go 1.26.11\n")
	write(t, filepath.Join(fixture.client, "client.go"), "package client\n")
	write(t, fixture.target, linkedSource)
	write(t, filepath.Join(root, "tests", "ex", "sibling_test.go"), siblingSource)
	fixture.options = testOptions(fixture.client)
	fixture.options.LinkRoot = root
	return fixture
}

func (f linkedCheckout) path(name string) string {
	return filepath.Join(f.root, filepath.FromSlash(name))
}

func TestCheckoutLinkReadsOnlyItsTarget(t *testing.T) {
	// Each link is the content of client/example_test.go.
	for name, prepare := range map[string]func(*testing.T, linkedCheckout) string{
		"relative": func(*testing.T, linkedCheckout) string { return "../tests/ex/example_test.go" },
		"absolute": func(_ *testing.T, f linkedCheckout) string { return f.target },
		"through the checkout's own name": func(*testing.T, linkedCheckout) string {
			return "../../checkout/tests/ex/example_test.go"
		},
		"through another link in the checkout": func(t *testing.T, f linkedCheckout) string {
			symlink(t, filepath.FromSlash("tests/ex/example_test.go"), f.path("alias_test.go"))
			return "../alias_test.go"
		},
		"through a directory link in the checkout": func(t *testing.T, f linkedCheckout) string {
			symlink(t, filepath.FromSlash("tests/ex"), f.path("examples"))
			return "../examples/example_test.go"
		},
		"with a configuration file in the checkout root": func(_ *testing.T, f linkedCheckout) string {
			return "../tests/ex/example_test.go"
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := qt.New(t)
			fixture := newLinkedCheckout(t)
			symlink(t, filepath.FromSlash(prepare(t, fixture)), fixture.link)
			options := fixture.options
			want := []string{fixture.client, filepath.Join(fixture.client, "client.go"), fixture.link}
			if name == "with a configuration file in the checkout root" {
				options.Files = []string{fixture.path("go.work")}
				want = append(want, fixture.path("go.work"))
			}
			options, err := Pin(options)
			c.Assert(err, qt.IsNil)
			snapshot, err := Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)

			// The target has no entry of its own, and neither has its sibling.
			c.Assert(slices.Sorted(maps.Keys(snapshot.Entries)), qt.DeepEquals, want)
			c.Assert(slices.Collect(maps.Keys(snapshot.Roots)), qt.DeepEquals, []string{fixture.client})
			c.Assert(snapshot.Entries[fixture.link].Digest, qt.Equals, sha256.Sum256([]byte(linkedSource)))
			target, linked := snapshot.LinkedFile(fixture.link)
			c.Assert(linked, qt.IsTrue)
			c.Assert(target, qt.Equals, fixture.target)
			c.Assert(snapshot.LinkedTarget(fixture.target), qt.IsTrue)
			c.Assert(snapshot.LinkedTarget(filepath.Join(fixture.client, "client.go")), qt.IsFalse)
			_, linked = snapshot.LinkedFile(filepath.Join(fixture.client, "client.go"))
			c.Assert(linked, qt.IsFalse)

			data, found, err := snapshot.ReadAliasedFile(t.Context(), fixture.link, -1)
			c.Assert(err, qt.IsNil)
			c.Assert(found, qt.IsTrue)
			c.Assert(string(data), qt.Equals, linkedSource)
			source, err := ReadSelectedSource(t.Context(), fixture.options, snapshot, fixture.link, 1<<20)
			c.Assert(err, qt.IsNil)
			c.Assert(source, qt.DeepEquals, SavedSource{Physical: fixture.link, Data: []byte(linkedSource), ChargedBytes: int64(len(linkedSource))})
			_, err = ReadSelectedSource(t.Context(), fixture.options, snapshot, fixture.link, int64(len(linkedSource))-1)
			c.Assert(err, qt.ErrorIs, safefs.ErrTooLarge)
			for _, path := range []string{fixture.target, fixture.path("tests/ex/sibling_test.go")} {
				_, err = ReadSelectedSource(t.Context(), fixture.options, snapshot, path, 1<<20)
				assertCode(t, err, contract.CodePermissionDenied)
			}

			again, err := ScanReuse(t.Context(), options, snapshot)
			c.Assert(err, qt.IsNil)
			c.Assert(again.Revision, qt.Equals, snapshot.Revision)
		})
	}
}

func TestCheckoutLinkKeepsItsBoundary(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, linkedCheckout, *Options) string{
		"no selected checkout": func(_ *testing.T, _ linkedCheckout, options *Options) string {
			options.LinkRoot = ""
			return "../tests/ex/example_test.go"
		},
		"directory":                     func(*testing.T, linkedCheckout, *Options) string { return "../tests/ex" },
		"directory with trailing slash": func(*testing.T, linkedCheckout, *Options) string { return "../tests/ex/" },
		"checkout root":                 func(*testing.T, linkedCheckout, *Options) string { return ".." },
		"git directory":                 func(*testing.T, linkedCheckout, *Options) string { return "../.git/config" },
		"git file": func(t *testing.T, f linkedCheckout, _ *Options) string {
			qt.New(t).Assert(os.RemoveAll(f.path(".git")), qt.IsNil)
			write(t, f.path(".git"), "gitdir: elsewhere\n")
			return "../.git"
		},
		"link to the git directory": func(t *testing.T, f linkedCheckout, _ *Options) string {
			symlink(t, ".git", f.path("control"))
			return "../control/config"
		},
		"hard link to the git file": func(t *testing.T, f linkedCheckout, _ *Options) string {
			qt.New(t).Assert(os.RemoveAll(f.path(".git")), qt.IsNil)
			write(t, f.path(".git"), "gitdir: elsewhere\n")
			if err := os.Link(f.path(".git"), f.path("control")); err != nil {
				t.Skipf("hard links are unavailable: %v", err)
			}
			return "../control"
		},
		"another spelling of the git directory": func(t *testing.T, f linkedCheckout, _ *Options) string {
			if _, err := os.Stat(f.path(".GIT/config")); err != nil {
				t.Skip("the filesystem is case-sensitive")
			}
			return "../.GIT/config"
		},
		"excluded root": func(_ *testing.T, f linkedCheckout, options *Options) string {
			options.ExcludedRoots = []string{f.path("tests")}
			return "../tests/ex/example_test.go"
		},
		"root excluded for links": func(_ *testing.T, f linkedCheckout, options *Options) string {
			options.LinkExcludedRoots = []string{f.path("tests")}
			return "../tests/ex/example_test.go"
		},
		"excluded file": func(_ *testing.T, f linkedCheckout, options *Options) string {
			options.LinkExcludedRoots = []string{f.target}
			return "../tests/ex/example_test.go"
		},
		"missing excluded file": func(_ *testing.T, f linkedCheckout, options *Options) string {
			options.LinkExcludedRoots = []string{f.path("tests/ex/missing_test.go")}
			return "../tests/ex/missing_test.go"
		},
		"nested worktree": func(t *testing.T, f linkedCheckout, _ *Options) string {
			write(t, f.path("tests/.git"), "gitdir: elsewhere\n")
			return "../tests/ex/example_test.go"
		},
		"nested clone": func(t *testing.T, f linkedCheckout, _ *Options) string {
			qt.New(t).Assert(os.Mkdir(f.path("tests/ex/.git"), 0o700), qt.IsNil)
			return "../tests/ex/example_test.go"
		},
		"chain through a nested clone": func(t *testing.T, f linkedCheckout, _ *Options) string {
			qt.New(t).Assert(os.MkdirAll(f.path("nested/.git"), 0o700), qt.IsNil)
			symlink(t, filepath.FromSlash("../tests/ex/example_test.go"), f.path("nested/back_test.go"))
			return "../nested/back_test.go"
		},
		"link in a nested clone that is a read root": func(t *testing.T, f linkedCheckout, options *Options) string {
			c := qt.New(t)
			c.Assert(os.MkdirAll(f.path("nested/.git"), 0o700), qt.IsNil)
			c.Assert(os.Mkdir(f.path("nested/api"), 0o700), qt.IsNil)
			symlink(t, filepath.FromSlash("../../tests/ex/example_test.go"), f.path("nested/api/example_test.go"))
			options.Roots = []string{f.path("nested/api")}
			return "client.go"
		},
		"configuration directory in a nested clone": func(t *testing.T, f linkedCheckout, options *Options) string {
			c := qt.New(t)
			c.Assert(os.MkdirAll(f.path("nested/.git"), 0o700), qt.IsNil)
			c.Assert(os.Mkdir(f.path("nested/sub"), 0o700), qt.IsNil)
			write(t, f.path("nested/sub/go.mod"), "module example.test/sub\n")
			write(t, f.path("nested/sub/sub.go"), "package sub\n")
			options.Files = []string{f.path("nested/sub/go.mod")}
			return "../nested/sub/sub.go"
		},
		"file beside the checkout": func(t *testing.T, f linkedCheckout, _ *Options) string {
			write(t, filepath.Join(f.outer, "foreign.go"), "package foreign\n")
			return "../../foreign.go"
		},
		"file in a sibling worktree": func(t *testing.T, f linkedCheckout, _ *Options) string {
			c := qt.New(t)
			c.Assert(os.Mkdir(filepath.Join(f.outer, "checkout2"), 0o700), qt.IsNil)
			write(t, filepath.Join(f.outer, "checkout2", "foreign.go"), "package foreign\n")
			return "../../checkout2/foreign.go"
		},
		"chain that leaves the checkout and returns": func(t *testing.T, f linkedCheckout, _ *Options) string {
			symlink(t, f.target, filepath.Join(f.outer, "back_test.go"))
			return "../../back_test.go"
		},
		"chain that returns through a read root outside the checkout": func(t *testing.T, f linkedCheckout, options *Options) string {
			external := filepath.Join(f.outer, "external")
			qt.New(t).Assert(os.Mkdir(external, 0o700), qt.IsNil)
			symlink(t, f.target, filepath.Join(external, "back_test.go"))
			options.Roots = append(options.Roots, external)
			return "../../external/back_test.go"
		},
		"chain through the checkout to a read root outside it": func(t *testing.T, f linkedCheckout, options *Options) string {
			external := filepath.Join(f.outer, "external")
			qt.New(t).Assert(os.Mkdir(external, 0o700), qt.IsNil)
			write(t, filepath.Join(external, "source.go"), "package external\n")
			symlink(t, filepath.Join(external, "source.go"), f.path("away.go"))
			options.Roots = append(options.Roots, external)
			return "../away.go"
		},
		"directory of a read root through the checkout": func(t *testing.T, f linkedCheckout, _ *Options) string {
			qt.New(t).Assert(os.Mkdir(filepath.Join(f.client, "sub"), 0o700), qt.IsNil)
			symlink(t, filepath.FromSlash("client/sub"), f.path("inside"))
			return "../inside"
		},
		"directory of a read root with trailing slash": func(t *testing.T, f linkedCheckout, _ *Options) string {
			qt.New(t).Assert(os.Mkdir(filepath.Join(f.client, "sub"), 0o700), qt.IsNil)
			symlink(t, filepath.FromSlash("client/sub"), f.path("inside"))
			return "../inside/"
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newLinkedCheckout(t)
			options := fixture.options
			target := prepare(t, fixture, &options)
			// Keep the raw text: cleaning it would drop a trailing component.
			symlink(t, filepath.FromSlash(target), fixture.link)
			_, err := Scan(t.Context(), options)
			assertCode(t, err, contract.CodePermissionDenied)
		})
	}
	t.Run("link from a read root outside the checkout", func(t *testing.T) {
		c := qt.New(t)
		fixture := newLinkedCheckout(t)
		external := filepath.Join(fixture.outer, "external")
		c.Assert(os.Mkdir(external, 0o700), qt.IsNil)
		symlink(t, fixture.target, filepath.Join(external, "example_test.go"))
		options := fixture.options
		options.Roots = append(options.Roots, external)
		_, err := Scan(t.Context(), options)
		assertCode(t, err, contract.CodePermissionDenied)
	})
	t.Run("shallow roots", func(t *testing.T) {
		c := qt.New(t)
		fixture := newLinkedCheckout(t)
		symlink(t, filepath.FromSlash("../tests/ex/example_test.go"), fixture.link)
		options := fixture.options
		options.Roots, options.ShallowRoots = nil, []string{fixture.client}
		snapshot, err := Scan(t.Context(), options)
		c.Assert(err, qt.IsNil)
		c.Assert(slices.Sorted(maps.Keys(snapshot.Entries)), qt.DeepEquals,
			[]string{filepath.Join(fixture.client, "client.go"), fixture.link})
		pinned, err := Pin(options)
		c.Assert(err, qt.IsNil)
		data, err := ReadLinkedInput(t.Context(), pinned, fixture.link, 1<<20)
		c.Assert(err, qt.IsNil)
		c.Assert(string(data), qt.Equals, linkedSource)
		_, err = ReadLinkedInput(t.Context(), pinned, fixture.target, 1<<20)
		assertCode(t, err, contract.CodePermissionDenied)

		options.LinkRoot = ""
		_, err = Scan(t.Context(), options)
		assertCode(t, err, contract.CodePermissionDenied)
	})
}

func TestCheckoutLinksStayWithinTheInventoryLimits(t *testing.T) {
	c := qt.New(t)
	fixture := newLinkedCheckout(t)
	symlink(t, filepath.FromSlash("../tests/ex/example_test.go"), fixture.link)
	snapshot, err := Scan(t.Context(), fixture.options)
	c.Assert(err, qt.IsNil)
	c.Assert(snapshot.Bytes, qt.Equals, int64(len("package client\n")+len(linkedSource)))

	limited := fixture.options
	limited.MaxFiles, limited.MaxBytes = len(snapshot.Entries), snapshot.Bytes
	_, err = Scan(t.Context(), limited)
	c.Assert(err, qt.IsNil)
	limited.MaxFiles--
	_, err = Scan(t.Context(), limited)
	assertCode(t, err, contract.CodeResourceExhausted)
	limited.MaxFiles, limited.MaxBytes = len(snapshot.Entries), snapshot.Bytes-1
	_, err = Scan(t.Context(), limited)
	assertCode(t, err, contract.CodeResourceExhausted)

	// Directories on the way count against the resolution's handle limit.
	deep := fixture.path("tests")
	for range maxResolutionDirectories {
		deep = filepath.Join(deep, "d")
	}
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Skipf("the filesystem does not accept the nested path: %v", err)
	}
	write(t, filepath.Join(deep, "deep_test.go"), linkedSource)
	relative, err := filepath.Rel(fixture.client, filepath.Join(deep, "deep_test.go"))
	c.Assert(err, qt.IsNil)
	symlink(t, relative, filepath.Join(fixture.client, "deep_test.go"))
	_, err = Scan(t.Context(), fixture.options)
	assertCode(t, err, contract.CodeResourceExhausted)
}

func TestCheckoutLinkChangesAreObserved(t *testing.T) {
	c := qt.New(t)
	fixture := newLinkedCheckout(t)
	symlink(t, filepath.FromSlash("../tests/ex/example_test.go"), fixture.link)
	options, err := Pin(fixture.options)
	c.Assert(err, qt.IsNil)
	// Old files may be proven by their metadata, as in an ordinary rescan.
	old := time.Now().Add(-time.Hour)
	c.Assert(os.Chtimes(fixture.target, old, old), qt.IsNil)
	first, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)

	const edited = "package tests\n\nconst Edited = 1\n"
	write(t, fixture.target, edited)
	second, err := ScanReuse(t.Context(), options, first)
	c.Assert(err, qt.IsNil)
	c.Assert(Diff(first, second), qt.DeepEquals, []Event{{URI: PathURI(fixture.link), Type: Changed}})
	_, _, err = first.ReadAliasedFile(t.Context(), fixture.link, -1)
	c.Assert(err, qt.ErrorIs, safefs.ErrChanged)

	// A retarget to the same bytes, size, mode, and time is still a change.
	other := fixture.path("tests/ex/other_test.go")
	write(t, other, edited)
	c.Assert(os.Chtimes(other, old, old), qt.IsNil)
	c.Assert(os.Chtimes(fixture.target, old, old), qt.IsNil)
	second, err = ScanReuse(t.Context(), options, second)
	c.Assert(err, qt.IsNil)
	c.Assert(os.Remove(fixture.link), qt.IsNil)
	symlink(t, filepath.FromSlash("../tests/ex/other_test.go"), fixture.link)
	_, _, err = second.ReadAliasedFile(t.Context(), fixture.link, -1)
	c.Assert(err, qt.ErrorIs, safefs.ErrChanged)
	third, err := ScanReuse(t.Context(), options, second)
	c.Assert(err, qt.IsNil)
	c.Assert(third.Revision, qt.Not(qt.Equals), second.Revision)
	c.Assert(third.LinkedTarget(fixture.target), qt.IsFalse)
	c.Assert(third.LinkedTarget(other), qt.IsTrue)

	// The target can be replaced by something that a link may not name.
	c.Assert(os.Remove(other), qt.IsNil)
	_, err = ScanReuse(t.Context(), options, third)
	assertCode(t, err, contract.CodeUnavailableRoot)
	_, err = ReadSelectedSource(t.Context(), fixture.options, third, fixture.link, 1<<20)
	c.Assert(err, qt.ErrorIs, safefs.ErrChanged)
	c.Assert(os.Mkdir(other, 0o700), qt.IsNil)
	_, err = ScanReuse(t.Context(), options, third)
	assertCode(t, err, contract.CodePermissionDenied)
	c.Assert(os.Remove(other), qt.IsNil)
	write(t, other, edited)

	// A replaced checkout is a different authority, also for links.
	_, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	replaceCheckout(t, fixture)
	_, err = Scan(t.Context(), options)
	assertCode(t, err, contract.CodeUnavailableRoot)
}

// A large inventory is proven in parts, and Linux can keep a proof in kernel
// notifications. Neither covers the target, so each observation must read it.
func TestCheckoutLinkChangesReachObservationsOfLargeInventories(t *testing.T) {
	c := qt.New(t)
	fixture := newLinkedCheckout(t)
	old := time.Now().Add(-time.Hour)
	for directory := range 4 {
		parent := filepath.Join(fixture.client, "package"+strconv.Itoa(directory))
		c.Assert(os.Mkdir(parent, 0o700), qt.IsNil)
		for file := range 2 * minimumParallelReuseEntries / 4 {
			path := filepath.Join(parent, "source"+strconv.Itoa(file)+".go")
			write(t, path, "package source\n")
			c.Assert(os.Chtimes(path, old, old), qt.IsNil)
		}
	}
	c.Assert(os.Chtimes(fixture.target, old, old), qt.IsNil)
	symlink(t, filepath.FromSlash("../tests/ex/example_test.go"), fixture.link)
	options := fixture.options
	options.MaxFiles = 4 * minimumParallelReuseEntries
	options, err := Pin(options)
	c.Assert(err, qt.IsNil)
	first, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	_, err = OpenCheckoutHints(t.Context(), fixture.client, first, options)
	c.Assert(err, qt.IsNotNil)
	observation := NewCheckoutSnapshotObservation(options, first, nil)
	defer observation.Close()
	observe := func() (Snapshot, error) { return observation.Observe(t.Context()) }
	same, err := observe()
	c.Assert(err, qt.IsNil)
	c.Assert(same.Revision, qt.Equals, first.Revision)

	write(t, fixture.target, siblingSource)
	edited, err := observe()
	c.Assert(err, qt.IsNil)
	c.Assert(Diff(first, edited), qt.DeepEquals, []Event{{URI: PathURI(fixture.link), Type: Changed}})
	c.Assert(os.Remove(fixture.link), qt.IsNil)
	symlink(t, filepath.FromSlash("../tests/ex/sibling_test.go"), fixture.link)
	retargeted, err := observe()
	c.Assert(err, qt.IsNil)
	c.Assert(retargeted.Revision, qt.Not(qt.Equals), edited.Revision)
	c.Assert(retargeted.LinkedTarget(fixture.path("tests/ex/sibling_test.go")), qt.IsTrue)
	c.Assert(os.Remove(fixture.path("tests/ex/sibling_test.go")), qt.IsNil)
	_, err = observe()
	assertCode(t, err, contract.CodeUnavailableRoot)
}

func TestCheckoutLinkReplacementDuringTheReadIsNotFollowed(t *testing.T) {
	for name, replace := range map[string]func(*testing.T, linkedCheckout) contract.Code{
		"by another file": func(t *testing.T, f linkedCheckout) contract.Code {
			write(t, f.path("tests/ex/next_test.go"), siblingSource)
			qt.New(t).Assert(os.Rename(f.path("tests/ex/next_test.go"), f.target), qt.IsNil)
			return contract.CodeNotReady
		},
		"by a link to a sibling": func(t *testing.T, f linkedCheckout) contract.Code {
			qt.New(t).Assert(os.Remove(f.target), qt.IsNil)
			symlink(t, "sibling_test.go", f.target)
			return contract.CodeNotReady
		},
		"by a link out of the checkout": func(t *testing.T, f linkedCheckout) contract.Code {
			write(t, filepath.Join(f.outer, "foreign.go"), "package foreign\n")
			qt.New(t).Assert(os.Remove(f.target), qt.IsNil)
			symlink(t, filepath.Join(f.outer, "foreign.go"), f.target)
			return contract.CodeUnavailableRoot
		},
		"by a checkout that starts in its directory": func(t *testing.T, f linkedCheckout) contract.Code {
			write(t, f.path("tests/ex/.git"), "gitdir: elsewhere\n")
			return ""
		},
		"by a checkout that starts above it": func(t *testing.T, f linkedCheckout) contract.Code {
			write(t, f.path("tests/.git"), "gitdir: elsewhere\n")
			return ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := qt.New(t)
			fixture := newLinkedCheckout(t)
			symlink(t, filepath.FromSlash("../tests/ex/example_test.go"), fixture.link)
			options, err := Pin(fixture.options)
			c.Assert(err, qt.IsNil)
			base, err := openScanRoot(fixture.client, options.bindings[fixture.client])
			c.Assert(err, qt.IsNil)
			defer func() { c.Check(base.root.Close(), qt.IsNil) }()
			s := &scanner{ctx: t.Context(), options: options, reusePath: newContentReuseDomains(),
				result: Snapshot{Entries: make(map[string]Fingerprint)}, traversed: make(map[string]bool),
				scopes: []scanScope{{logical: fixture.client, physical: fixture.client, base: base, name: "."}}}
			defer func() { c.Check(s.closeLinkRoot(false), qt.IsNil) }()
			resolver := pathResolver{scanner: s}
			location, err := resolver.resolve(&directoryCursor{root: base.root, physical: fixture.client}, []string{"example_test.go"}, false)
			c.Assert(err, qt.IsNil)
			c.Assert(location.linked, qt.IsNotNil)

			if code := replace(t, fixture); code != "" {
				assertCode(t, s.walkLinkedFile(location, fixture.link, false), code)
				c.Assert(s.result.Entries, qt.HasLen, 0)
			}
			assertCode(t, resolver.finish(true), contract.CodeNotReady)
		})
	}
}

// hookContext runs a function at one of the scan's cancellation checks.
type hookContext struct {
	context.Context
	remaining int
	hook      func()
}

func (h *hookContext) Err() error {
	if h.remaining--; h.remaining == 0 {
		h.hook()
	}
	return h.Context.Err()
}

func TestCheckoutReplacementDuringTheScanIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not rename a directory with open handles")
	}
	for step := 1; ; step++ {
		c := qt.New(t)
		fixture := newLinkedCheckout(t)
		symlink(t, filepath.FromSlash("../tests/ex/example_test.go"), fixture.link)
		options, err := Pin(fixture.options)
		c.Assert(err, qt.IsNil)
		ctx := &hookContext{Context: t.Context(), remaining: step, hook: func() { replaceCheckout(t, fixture) }}
		_, err = Scan(ctx, options)
		if ctx.remaining > 0 {
			// The scan ended before this step, so every step was covered.
			c.Assert(err, qt.IsNil)
			c.Assert(step > 5, qt.IsTrue)
			return
		}
		c.Assert(err, qt.IsNotNil, qt.Commentf("step %d", step))
	}
}

// replaceCheckout moves the read root and the target, both unchanged, into a
// new directory that takes the place of the checkout.
func replaceCheckout(t *testing.T, fixture linkedCheckout) {
	t.Helper()
	c := qt.New(t)
	moved := filepath.Join(fixture.outer, "moved")
	c.Assert(os.Rename(fixture.root, moved), qt.IsNil)
	c.Assert(os.Mkdir(fixture.root, 0o700), qt.IsNil)
	for _, name := range []string{"client", "tests"} {
		c.Assert(os.Rename(filepath.Join(moved, name), fixture.path(name)), qt.IsNil)
	}
}

func TestCheckoutLinkAuthorityBelongsToThePinnedScope(t *testing.T) {
	c := qt.New(t)
	fixture := newLinkedCheckout(t)
	first, err := Pin(fixture.options)
	c.Assert(err, qt.IsNil)
	second, err := Pin(fixture.options)
	c.Assert(err, qt.IsNil)
	c.Assert(first.SamePinnedScope(second), qt.IsTrue)
	for _, change := range []func(*Options){
		func(options *Options) { options.LinkRoot = "" },
		func(options *Options) { options.LinkRoot = fixture.path("tests") },
		func(options *Options) { options.LinkExcludedRoots = []string{fixture.path("tests")} },
	} {
		options := fixture.options
		change(&options)
		changed, err := Pin(options)
		c.Assert(err, qt.IsNil)
		c.Assert(first.SamePinnedScope(changed), qt.IsFalse)
	}
	for _, change := range []func(*Options){
		func(options *Options) { options.LinkRoot = "relative" },
		func(options *Options) { options.LinkExcludedRoots = []string{"relative"} },
	} {
		options := fixture.options
		change(&options)
		_, err := Pin(options)
		assertCode(t, err, contract.CodeInvalidConfiguration)
	}
	options := fixture.options
	options.LinkRoot = fixture.path("missing")
	_, err = Pin(options)
	assertCode(t, err, contract.CodeUnavailableRoot)
}
