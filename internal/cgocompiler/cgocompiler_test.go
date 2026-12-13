package cgocompiler_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/cgocompiler"
)

func TestProgramReadsTheFirstArgument(t *testing.T) {
	c := qt.New(t)
	for command, want := range map[string]string{
		"":                        "",
		"  gcc -m64":              "gcc",
		"clang":                   "clang",
		`"/opt/my cc/cc" -m64`:    "/opt/my cc/cc",
		`'/opt/my cc/cc' -m64`:    "/opt/my cc/cc",
		`"/opt/unterminated -m64`: "",
	} {
		c.Check(cgocompiler.Program(command), qt.Equals, want, qt.Commentf("%q", command))
	}
}

func TestMissingChecksOnlyNamesItCanResolve(t *testing.T) {
	c := qt.New(t)
	dir := t.TempDir()
	program := "fixture-cc"
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	// #nosec G306 -- Go's path lookup requires an executable.
	c.Assert(os.WriteFile(filepath.Join(dir, program), []byte("fixture compiler"), 0o700), qt.IsNil)
	search := []string{"relative", dir}

	c.Check(cgocompiler.Missing(filepath.Join(dir, program), nil), qt.IsFalse)
	c.Check(cgocompiler.Missing(filepath.Join(dir, "absent-cc"), nil), qt.IsTrue)
	c.Check(cgocompiler.Missing(program, search), qt.IsFalse)
	c.Check(cgocompiler.Missing(program, []string{"relative"}), qt.IsTrue, qt.Commentf("relative PATH entries are not searched"))
	c.Check(cgocompiler.Missing("absent-cc", search), qt.IsTrue)
	c.Check(cgocompiler.Missing(filepath.Join("tools", "cc"), search), qt.IsFalse, qt.Commentf("a relative path depends on the compiler's directory"))
	c.Check(cgocompiler.Missing("", search), qt.IsFalse)

	launcher, info := cgocompiler.Launcher(program, search)
	c.Check(launcher, qt.Equals, filepath.Join(dir, program))
	c.Check(info, qt.IsNotNil)
}

func TestSearchPathUsesTheLastPathVariable(t *testing.T) {
	c := qt.New(t)
	list := string(os.PathListSeparator)
	c.Check(cgocompiler.SearchPath([]string{"PATH=/a", "HOME=/h", "PATH=/b" + list + "/c"}), qt.DeepEquals, []string{"/b", "/c"})
	c.Check(cgocompiler.SearchPath([]string{"HOME=/h"}), qt.HasLen, 0)
}

// The Go command finds a compiler with the default Windows extensions, because
// the profile environment carries no PATHEXT. The daemon's own PATHEXT must not
// hide such a compiler.
func TestMissingFindsWindowsCompilerWithDefaultExtensions(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("PATHEXT applies only on Windows")
	}
	c := qt.New(t)
	t.Setenv("PATHEXT", ".COM")
	dir := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(dir, "gcc.exe"), []byte("MZ"), 0o700), qt.IsNil)
	c.Assert(cgocompiler.Missing("gcc", []string{dir}), qt.IsFalse)
	c.Assert(cgocompiler.Missing(filepath.Join(dir, "gcc"), nil), qt.IsFalse)
	c.Assert(cgocompiler.Missing("cc", []string{dir}), qt.IsTrue)
}
