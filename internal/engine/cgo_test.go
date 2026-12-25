package engine

import (
	"crypto/sha256"
	"maps"
	"os"
	"os/exec"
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
		"/w/include/y.inc": entry("#define Y 1"),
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
		{"directory added", with("/w/other.h", &watch.Fingerprint{Mode: os.ModeDir}), false},
		{"nested include changed", with("/w/include/y.inc", &changedHeader), true},
		{"nested include removed", with("/w/include/y.inc", nil), true},
		{"include candidate added", with("/w/first/y.inc", &added), true},
		{"ignored Go name added", with("/w/_b.go", &added), true},
		{"ignored C name added", with("/w/_b.c", &added), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			c.Assert(cgoInputsChanged(base, test.current, true), qt.Equals, test.want)
		})
	}
	c := qt.New(t)
	c.Assert(cgoInputsChanged(base, with("/w/notes.txt", &added), false), qt.IsFalse)
	c.Assert(cgoInputsChanged(base, with("/w/include/y.inc", nil), false), qt.IsFalse)
	c.Assert(cgoInputsChanged(base, with("/w/main.c", &added), false), qt.IsTrue)
	c.Assert(cgoInputsChanged(base, with("/w/include/x.h", &changedHeader), false), qt.IsTrue)
	c.Assert(cgoInputsChanged(base, with("/w/a.go", &changedGo), false), qt.IsFalse)
}

// The journals of the tools name an include with an unusual name. Without a
// complete record, each file counts.
func TestCgoInputsWithoutARecord(t *testing.T) {
	file := func(content string) watch.Fingerprint {
		return watch.Fingerprint{Digest: sha256.Sum256([]byte(content))}
	}
	for _, test := range []struct {
		name                string
		changed             string
		source              string
		used, records, want bool
	}{
		{name: "text file", changed: "/w/notes.txt", used: true, records: true},
		{name: "header", changed: "/w/x.h", used: true, records: true, want: true},
		{name: "header before the first use", changed: "/w/x.h", records: true, want: true},
		{name: "link without a record", changed: "/w/libx.a", used: true, want: true},
		{name: "link without a record, not used", changed: "/w/libx.a"},
		{name: "SWIG", changed: "/w/types.i", source: "/w/x.swigcxx", used: true, records: true, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			journal := t.TempDir()
			if test.used {
				c.Assert(os.WriteFile(filepath.Join(journal, "used"), nil, 0o600), qt.IsNil)
			}
			inputs := &cgoInputs{recordsLinks: test.records, compilers: []cgoCompiler{{variable: "CC", journal: journal}}}
			before := watch.Snapshot{Entries: map[string]watch.Fingerprint{"/w/a.go": file("package a"), test.changed: file("old")}}
			if test.source != "" {
				before.Entries[test.source] = file("%module x")
			}
			after := watch.Snapshot{Entries: maps.Clone(before.Entries)}
			after.Entries[test.changed] = file("new")
			c.Assert(inputs.changed(before, after), qt.Equals, test.want)
			c.Assert((&engineSession{cgo: inputs}).SameSnapshotInputs(before, after), qt.Equals, !test.want)
			c.Assert(inputs.changed(before, before), qt.IsFalse)
		})
	}
	qt.New(t).Assert((&engineSession{}).SameSnapshotInputs(watch.Snapshot{}, watch.Snapshot{}), qt.IsTrue)
}

func TestCgoUnusedRequiresEveryConfiguredJournal(t *testing.T) {
	c := qt.New(t)
	inputs := &cgoInputs{compilers: []cgoCompiler{{variable: "CXX", journal: t.TempDir()}}}
	c.Assert(inputs.toolsUnused(), qt.IsFalse)
	inputs.compilers = append(inputs.compilers, cgoCompiler{variable: "CC", journal: t.TempDir()})
	c.Assert(inputs.toolsUnused(), qt.IsTrue)
	inputs.pkgConfigLauncher = "pkg-config"
	c.Assert(inputs.toolsUnused(), qt.IsFalse)
	inputs.pkgConfigJournal = t.TempDir()
	c.Assert(inputs.toolsUnused(), qt.IsTrue)
	for _, journal := range []string{inputs.pkgConfigJournal, inputs.compilers[0].journal, inputs.compilers[1].journal} {
		file := filepath.Join(journal, "writing-record")
		c.Assert(os.WriteFile(file, nil, 0o600), qt.IsNil)
		c.Assert(inputs.toolsUnused(), qt.IsFalse)
		c.Assert(os.Remove(file), qt.IsNil)
		c.Assert(inputs.toolsUnused(), qt.IsTrue)
	}
}

func TestCgoFlagFilesSelectsNamedInputs(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	include := filepath.Join(root, "direct input.inc")
	macros := filepath.Join(root, "macros")
	archive := filepath.Join(root, "direct library.a")
	shared := filepath.Join(root, "direct.so.1")
	quote := func(path string) string { return "'" + path + "'" }
	paths, err := cgoFlagFiles("-L "+quote(filepath.Join(root, "lookup.a"))+" -l other "+quote(archive)+" "+quote(shared),
		"-I "+quote(root)+" -include "+quote(include)+" -include relative.h",
		"-DOTHER -imacros "+quote(macros)+" -include "+quote(include))
	c.Assert(err, qt.IsNil)
	c.Assert(paths, qt.DeepEquals, []string{include, archive, shared, macros})
}

func TestObserveCgoConfirmsPureGoBeforeProbingCompilers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell launcher")
	}
	c := qt.New(t)
	root := t.TempDir()
	launcher := filepath.Join(root, "go")
	// A launcher may override the selected profile. Make any unneeded
	// compiler probe fail, and let an override run the real Go command.
	const script = `#!/bin/sh
if [ "$*" = "env CGO_ENABLED" ]; then
    echo "$EFFECTIVE_CGO"
elif [ "$EFFECTIVE_CGO" = "1" ]; then
    CGO_ENABLED=1 exec "$REAL_GO" "$@"
else
    exit 2
fi
`
	// #nosec G306 -- Only this test executes the launcher in its private directory.
	c.Assert(os.WriteFile(launcher, []byte(script), 0o700), qt.IsNil)
	realGo, err := resolveExecutable("go")
	c.Assert(err, qt.IsNil)
	spec := manager.Spec{Root: root, GoExecutable: launcher, Environment: append(os.Environ(),
		"REAL_GO="+realGo, "GOENV=off", "GOFLAGS=", "GOWORK=off", "CGO_ENABLED=0", "EFFECTIVE_CGO=0")}
	inputs, err := observeCgo(t.Context(), spec, t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(inputs, qt.IsNil)
	spec.Environment = append(spec.Environment, "EFFECTIVE_CGO=1")
	inputs, err = observeCgo(t.Context(), spec, t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(inputs, qt.IsNotNil)
	c.Assert(inputs.release(), qt.IsNil)
}

func TestObserveCgoCreatesAndReleasesAPrivateCache(t *testing.T) {
	c := qt.New(t)
	goExecutable, err := resolveExecutable("go")
	c.Assert(err, qt.IsNil)
	root := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/cgo\n\ngo 1.26\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "a.go"), []byte("package cgo\n"), 0o600), qt.IsNil)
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
	environment, err := inputs.environment([]string{"GOCACHEPROG=external-cache"}, "")
	c.Assert(err, qt.IsNil)
	effective := (&exec.Cmd{Env: environment}).Environ()
	c.Assert(effective, qt.Contains, "GOCACHEPROG=")
	c.Assert(effective, qt.Not(qt.Contains), "GOCACHEPROG=external-cache")
	_, err = os.Stat(inputs.cache)
	c.Assert(err, qt.IsNil)
	c.Assert(inputs.launcherChanged(t.Context()), qt.IsFalse)
	c.Assert(inputs.release(), qt.IsNil)
	_, err = os.Stat(inputs.cache)
	c.Assert(os.IsNotExist(err), qt.IsTrue)
}

func TestObserveCgoPromotesNamedInputsWithoutLocalCgo(t *testing.T) {
	c := qt.New(t)
	goExecutable, err := resolveExecutable("go")
	c.Assert(err, qt.IsNil)
	root, runtimeDir := t.TempDir(), t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/indirect\n\ngo 1.26\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "source.go"), []byte("package indirect\nimport _ \"net\"\n"), 0o600), qt.IsNil)
	header := filepath.Join(t.TempDir(), "dependency input.inc")
	spec := manager.Spec{Root: root, GoExecutable: goExecutable, Environment: append(os.Environ(),
		"CGO_ENABLED=1", "GOFLAGS=", "GOWORK=off", "CGO_CPPFLAGS=-include '"+header+"'")}
	inputs, err := observeCgo(t.Context(), spec, runtimeDir)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(inputs.release(), qt.IsNil) })
	c.Assert(inputs.cache, qt.Not(qt.Equals), "")
	current, err := inputs.current(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsTrue)
	c.Assert(os.WriteFile(header, []byte("#define EXT_N 7\n"), 0o600), qt.IsNil)
	current, err = inputs.current(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsFalse)
}

func TestObserveCgoRechecksQuotedPkgConfig(t *testing.T) {
	c := qt.New(t)
	goExecutable, err := resolveExecutable("go")
	c.Assert(err, qt.IsNil)
	launcher := filepath.Join(t.TempDir(), "profile pkg-config")
	if runtime.GOOS == "windows" {
		launcher += ".exe"
	}
	// #nosec G306 -- Go's path lookup requires an executable.
	c.Assert(os.WriteFile(launcher, []byte("first"), 0o700), qt.IsNil)
	spec := manager.Spec{Root: t.TempDir(), GoExecutable: goExecutable, Environment: append(os.Environ(),
		"GOENV=off", "CGO_ENABLED=1", "GOFLAGS=", "GOWORK=off", "PKG_CONFIG=\""+launcher+"\"")}
	inputs, err := observeCgo(t.Context(), spec, t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(inputs, qt.IsNotNil)
	t.Cleanup(func() { c.Check(inputs.release(), qt.IsNil) })
	c.Assert(inputs.pkgConfigLauncher, qt.Equals, launcher)
	c.Assert(inputs.launcherChanged(t.Context()), qt.IsFalse)
	// #nosec G306 -- preserve the owned fixture's executable mode.
	c.Assert(os.WriteFile(launcher, []byte("other"), 0o700), qt.IsNil)
	c.Assert(inputs.launcherChanged(t.Context()), qt.IsTrue)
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
	c.Assert(inputs.launcherChanged(t.Context()), qt.IsFalse)
	writeLauncher(preferred)
	c.Assert(inputs.launcherChanged(t.Context()), qt.IsTrue)
	c.Assert(os.Remove(filepath.Join(preferred, program)), qt.IsNil)
	c.Assert(inputs.launcherChanged(t.Context()), qt.IsFalse)

	// Filesystems without a data-generation proof must rehash equal-stat files.
	inputs.launchers[0].proof = watch.FileDigestProof{}
	c.Assert(inputs.launcherChanged(t.Context()), qt.IsFalse)
	launcher := filepath.Join(fallback, program)
	before, err := os.Stat(launcher)
	c.Assert(err, qt.IsNil)
	// #nosec G306 -- preserve the owned fixture's executable mode.
	c.Assert(os.WriteFile(launcher, []byte("Fixture launcher"), 0o700), qt.IsNil)
	c.Assert(os.Chtimes(launcher, before.ModTime(), before.ModTime()), qt.IsNil)
	after, err := os.Stat(launcher)
	c.Assert(err, qt.IsNil)
	c.Assert(os.SameFile(before, after), qt.IsTrue)
	c.Assert(after.Size(), qt.Equals, before.Size())
	c.Assert(after.ModTime().Equal(before.ModTime()), qt.IsTrue)
	c.Assert(inputs.launcherChanged(t.Context()), qt.IsTrue)
}

// The selected Go executable can stay unchanged while its host tools are
// replaced. An engine session cannot use cgo output from the previous SDK.
func TestObserveCgoRechecksSDKTools(t *testing.T) {
	c := qt.New(t)
	goExecutable, err := resolveExecutable("go")
	c.Assert(err, qt.IsNil)
	sdk, root := t.TempDir(), t.TempDir()
	c.Assert(os.Mkdir(filepath.Join(sdk, "src"), 0o700), qt.IsNil)
	spec := manager.Spec{Root: root, GoExecutable: goExecutable, Environment: append(os.Environ(),
		"GOENV=off", "GOTOOLCHAIN=local", "GOFLAGS=", "CGO_ENABLED=1", "GOWORK=off", "GOROOT="+sdk)}
	// #nosec G204 -- The test asks its own Go command for the private SDK tool path.
	probe := exec.CommandContext(t.Context(), goExecutable, "env", "GOTOOLDIR")
	probe.Dir, probe.Env = root, spec.Environment
	out, err := probe.Output()
	c.Assert(err, qt.IsNil)
	tools := strings.TrimSpace(string(out))
	rel, err := filepath.Rel(sdk, tools)
	c.Assert(err, qt.IsNil)
	c.Assert(filepath.IsLocal(rel), qt.IsTrue)
	c.Assert(os.MkdirAll(tools, 0o700), qt.IsNil)
	for _, name := range []string{"cgo", "compile", "asm", "link"} {
		t.Run(name, func(t *testing.T) {
			c := qt.New(t)
			tool := name
			if runtime.GOOS == "windows" {
				tool += ".exe"
			}
			path := filepath.Join(tools, tool)
			// #nosec G306 -- Match the mode of a Go tool in the private fixture SDK.
			c.Assert(os.WriteFile(path, []byte("tool A"), 0o700), qt.IsNil)
			info, err := os.Stat(path)
			c.Assert(err, qt.IsNil)
			inputs, err := observeCgo(t.Context(), spec, t.TempDir())
			c.Assert(err, qt.IsNil)
			c.Assert(inputs, qt.IsNotNil)
			t.Cleanup(func() { c.Check(inputs.release(), qt.IsNil) })
			current, err := inputs.current(t.Context())
			c.Assert(err, qt.IsNil)
			c.Assert(current, qt.IsTrue)
			c.Assert(os.WriteFile(path, []byte("tool B"), 0o600), qt.IsNil)
			c.Assert(os.Chtimes(path, info.ModTime(), info.ModTime()), qt.IsNil)
			current, err = inputs.current(t.Context())
			c.Assert(err, qt.IsNil)
			c.Assert(current, qt.IsFalse)
		})
	}
}

func TestCgoLargeCompilerLauncher(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("large universal macOS compiler")
	}
	c := qt.New(t)
	path := filepath.Join(t.TempDir(), "clang")
	// #nosec G306 -- the fixture is selected as an executable by LookPath.
	c.Assert(os.WriteFile(path, nil, 0o700), qt.IsNil)
	c.Assert(os.Truncate(path, 290664032), qt.IsNil)
	_, err := observeNamedCgoFiles(t.Context(), []string{path})
	c.Assert(err, qt.IsNotNil)
	launcher, err := observeCgoLauncher(t.Context(), path, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(launcher.path, qt.Equals, path)
	launcher.proof = watch.FileDigestProof{}
	c.Assert(launcher.current(t.Context()), qt.IsTrue)
}
