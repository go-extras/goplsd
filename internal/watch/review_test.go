package watch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

func symlink(t *testing.T, target, path string) {
	t.Helper()
	err := os.Symlink(target, path)
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skip("Windows symlink privilege is unavailable")
	}
	qt.New(t).Assert(err, qt.IsNil)
}

func TestForcedConfigurationPassDescendsPreviouslyFilteredDirectory(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	vendor := filepath.Join(root, "vendor")
	file := filepath.Join(vendor, "example.org", "dep.go")
	c.Assert(os.MkdirAll(filepath.Dir(file), 0o700), qt.IsNil)
	write(t, file, "package before\n")
	options := testOptions(root)
	options.Roots = append(options.Roots, vendor)
	options.Files = []string{vendor}
	options.FilterRoot = root
	options.Filters = []string{"-vendor/example.org"}
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	_, found := before.Entries[file]
	c.Assert(found, qt.IsTrue)
	write(t, file, "package after\n")
	after, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(after.Revision, qt.Not(qt.Equals), before.Revision)
}

func TestTraversalOnlyDirectoryDoesNotConsumeInventoryCapacity(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	c.Assert(os.Mkdir(filepath.Join(root, "hidden"), 0o700), qt.IsNil)
	options := testOptions(root)
	options.Filters = []string{"-hidden", "+hidden/keep"}
	options.MaxFiles = 1
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(snapshot.Entries, qt.HasLen, 1)
}

func TestExcludedLogicalLinkDoesNotResolveForeignTree(t *testing.T) {
	c := qt.New(t)
	root, outside := t.TempDir(), t.TempDir()
	symlink(t, outside, filepath.Join(root, "node_modules"))
	options := testOptions(root)
	options.Filters = []string{"-node_modules"}
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(snapshot.Entries, qt.HasLen, 1)
	options.Files = []string{filepath.Join(root, "node_modules")}
	_, err = Scan(t.Context(), options)
	assertCode(t, err, contract.CodePermissionDenied)
}

func TestDirectoryWalkerUsesItsCheckedParentHandle(t *testing.T) {
	c := qt.New(t)
	parent, outside := t.TempDir(), t.TempDir()
	root := filepath.Join(parent, "root")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	write(t, filepath.Join(root, "source.go"), "package original\n")
	write(t, filepath.Join(outside, "foreign.go"), "package outside\n")
	opened, err := safefs.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(opened.Close(), qt.IsNil) }()
	c.Assert(os.Rename(root, filepath.Join(parent, "retired")), qt.IsNil)
	symlink(t, outside, root)
	s := &scanner{ctx: t.Context(), options: testOptions(root), result: Snapshot{Entries: make(map[string]Fingerprint)}, traversed: make(map[string]bool)}
	c.Assert(s.walk(opened, ".", root, root, nil, false, 0), qt.IsNil)
	_, original := s.result.Entries[filepath.Join(root, "source.go")]
	_, foreign := s.result.Entries[filepath.Join(root, "foreign.go")]
	c.Assert(original, qt.IsTrue)
	c.Assert(foreign, qt.IsFalse)
}

func TestRegistrationFailureSurvivesConcurrentSuccessfulPoll(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	file := filepath.Join(root, "a.go")
	write(t, file, "package before\n")
	set, err := New(testOptions(root))
	c.Assert(err, qt.IsNil)
	defer set.Close()
	c.Assert(set.Register("ready", json.RawMessage(`{"watchers":[{"globPattern":"**/*.go"}]}`)), qt.IsNil)
	write(t, file, "package after\n")
	c.Assert(set.Poll(t.Context(), func(context.Context, []Event) error {
		err := set.Register("missing", json.RawMessage(`{"watchers":[{"globPattern":"../*.go"}]}`))
		if err == nil {
			return errors.New("invalid registration was accepted")
		}
		return nil
	}), qt.IsNil)
	_, _, degraded := set.Status()
	c.Assert(degraded, qt.IsTrue)
	c.Assert(set.Poll(t.Context(), func(context.Context, []Event) error { return nil }), qt.IsNil)
	_, _, degraded = set.Status()
	c.Assert(degraded, qt.IsTrue)
}

func TestLiteralDoubleDotsAreValidGlobNames(t *testing.T) {
	c := qt.New(t)
	expression, err := compileGlob("cache..backup.go")
	c.Assert(err, qt.IsNil)
	c.Assert(expression.MatchString("cache..backup.go"), qt.IsTrue)
	for _, pattern := range []string{"../*.go", "sub/../*.go", "{1..5}.go"} {
		_, err := compileGlob(pattern)
		c.Assert(err, qt.IsNotNil)
	}
}
