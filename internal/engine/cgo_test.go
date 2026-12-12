package engine

import (
	"crypto/sha256"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestCgoInputsChanged(t *testing.T) {
	entry := func(content string) watch.Fingerprint {
		return watch.Fingerprint{Digest: sha256.Sum256([]byte(content))}
	}
	base := watch.Snapshot{Entries: map[string]watch.Fingerprint{
		"/w/a.go": entry("package a"), "/w/include/x.h": entry("#define X 1"), "/w/a.c": entry("int a;"),
	}}
	with := func(path string, fingerprint *watch.Fingerprint) watch.Snapshot {
		next := watch.Snapshot{Entries: maps.Clone(base.Entries)}
		if fingerprint == nil {
			delete(next.Entries, path)
		} else {
			next.Entries[path] = *fingerprint
		}
		return next
	}
	changedHeader, changedGo, added := entry("#define X 2"), entry("package a // edit"), entry("int b;")
	for _, test := range []struct {
		name    string
		current watch.Snapshot
		want    bool
	}{
		{"unchanged", base, false},
		{"Go source changed", with("/w/a.go", &changedGo), false},
		{"header changed", with("/w/include/x.h", &changedHeader), true},
		{"header removed", with("/w/include/x.h", nil), true},
		{"C file added", with("/w/b.c", &added), true},
		{"ignored name added", with("/w/_b.c", &added), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			qt.New(t).Assert(cgoInputsChanged(base, test.current), qt.Equals, test.want)
		})
	}
}

func TestHasCgoInputsSkipsDirectoriesTheGoCommandIgnores(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	excluded := filepath.Join(root, "excluded")
	for _, name := range []string{"testdata/a.c", "_skip/b.h", ".hidden/c.h", "excluded/d.c", "pkg/e.go"} {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte("package sample\n"), 0o600), qt.IsNil)
	}
	found, err := hasCgoInputs(t.Context(), []string{root}, []string{excluded})
	c.Assert(err, qt.IsNil)
	c.Assert(found, qt.IsFalse)
	c.Assert(os.WriteFile(filepath.Join(root, "pkg", "e.h"), nil, 0o600), qt.IsNil)
	found, err = hasCgoInputs(t.Context(), []string{root}, []string{excluded})
	c.Assert(err, qt.IsNil)
	c.Assert(found, qt.IsTrue)
}

func TestCgoSourceDetectionHandlesBoundedHeaders(t *testing.T) {
	longComment := "/*" + strings.Repeat("x", cgoHeaderBytes) + "*/\n"
	tests := []struct {
		name, source string
		want         bool
	}{
		{name: "pure Go body", source: "package sample\nvar body = 7 // import \"C\"\n" + longComment, want: false},
		{name: "grouped import", source: "package sample\nimport (\n\"fmt\"\n\"C\"\n)\n", want: true},
		{name: "escaped import", source: "package sample\nimport \"\\x43\"\n", want: true},
		{name: "long preamble", source: "package sample\n" + longComment + "import \"C\"\n", want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			c.Assert(os.WriteFile(filepath.Join(root, "sample.go"), []byte(test.source), 0o600), qt.IsNil)
			found, err := hasCgoInputs(t.Context(), []string{root}, nil)
			c.Assert(err, qt.IsNil)
			c.Assert(found, qt.Equals, test.want)
		})
	}
}

func TestObserveCgoCreatesAndReleasesAPrivateCache(t *testing.T) {
	c := qt.New(t)
	goExecutable, err := resolveExecutable("go")
	c.Assert(err, qt.IsNil)
	root := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/cgo\n\ngo 1.26\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "a.c"), []byte("int a;\n"), 0o600), qt.IsNil)
	runtimeDir := t.TempDir()
	spec := manager.Spec{Root: root, GoExecutable: goExecutable, Environment: append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=", "GOWORK=off")}

	inputs, err := observeCgo(t.Context(), spec, runtimeDir)
	c.Assert(err, qt.IsNil)
	c.Assert(inputs, qt.IsNil, qt.Commentf("cgo is disabled"))

	spec.Environment = append(spec.Environment, "CGO_ENABLED=1")
	inputs, err = observeCgo(t.Context(), spec, runtimeDir)
	c.Assert(err, qt.IsNil)
	c.Assert(inputs, qt.IsNotNil)
	c.Assert(filepath.Dir(inputs.cache), qt.Equals, filepath.Join(runtimeDir, "engine-gocache"))
	_, err = os.Stat(inputs.cache)
	c.Assert(err, qt.IsNil)
	c.Assert(inputs.compilerChanged(), qt.IsFalse)
	c.Assert(inputs.release(), qt.IsNil)
	_, err = os.Stat(inputs.cache)
	c.Assert(os.IsNotExist(err), qt.IsTrue)
}

func TestObserveCgoRechecksTheCompilerSearch(t *testing.T) {
	c := qt.New(t)
	goExecutable, err := resolveExecutable("go")
	c.Assert(err, qt.IsNil)
	root := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/cgo\n\ngo 1.26\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "a.c"), []byte("int a;\n"), 0o600), qt.IsNil)
	preferred, fallback := t.TempDir(), t.TempDir()
	program := "fixture-cc"
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	writeLauncher := func(dir string) {
		t.Helper()
		// #nosec G306 -- Go's path lookup requires an executable.
		c.Assert(os.WriteFile(filepath.Join(dir, program), []byte("fixture launcher"), 0o700), qt.IsNil)
	}
	writeLauncher(fallback)
	spec := manager.Spec{Root: root, GoExecutable: goExecutable, Environment: append(os.Environ(),
		"CGO_ENABLED=1", "GOFLAGS=", "GOWORK=off", "CC="+program,
		"PATH="+preferred+string(os.PathListSeparator)+fallback)}
	inputs, err := observeCgo(t.Context(), spec, t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(inputs, qt.IsNotNil)
	t.Cleanup(func() { c.Check(inputs.release(), qt.IsNil) })
	c.Assert(inputs.compilerChanged(), qt.IsFalse)
	writeLauncher(preferred)
	c.Assert(inputs.compilerChanged(), qt.IsTrue)
	c.Assert(os.Remove(filepath.Join(preferred, program)), qt.IsNil)
	c.Assert(inputs.compilerChanged(), qt.IsFalse)
}
