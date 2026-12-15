package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
)

func writeCgoArchive(t *testing.T, ctx context.Context, cc, ar, archive, value string) {
	t.Helper()
	c := qt.New(t)
	tools := filepath.Dir(archive)
	file, object, pending := filepath.Join(tools, "value.c"), filepath.Join(tools, "value.o"), archive+".next"
	c.Assert(os.WriteFile(file, []byte("int external_value(void) { return "+value+"; }\n"), 0o600), qt.IsNil)
	// #nosec G204 -- owned fixture, fixed arguments and selected local compiler.
	output, err := exec.CommandContext(ctx, cc, "-c", file, "-o", object).CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("%s", output))
	// #nosec G204 -- owned fixture, fixed arguments and selected local archiver.
	output, err = exec.CommandContext(ctx, ar, "rcs", pending, object).CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("%s", output))
	c.Assert(os.Rename(pending, archive), qt.IsNil)
}

// Neither the .pc file nor its output changes. The compiler and linker
// must notice new winners on their respective search paths independently.
func TestEngineCgoPkgConfigRevalidatesSelectedFiles(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires a supported linker dependency report")
	}
	cc, ccErr := exec.LookPath("cc")
	ar, arErr := exec.LookPath("ar")
	launcher, pkgErr := exec.LookPath("pkg-config")
	if ccErr != nil || arErr != nil || pkgErr != nil {
		t.Skip("requires a C compiler, archiver and pkg-config")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	dir := t.TempDir()
	first := filepath.Join(dir, "first")
	c.Assert(os.Mkdir(first, 0o700), qt.IsNil)
	const pc = `Name: goplsd-shape
Description: private cgo fixture
Version: 1.0
Cflags: -I${pcfiledir}/first -I${pcfiledir}
Libs: -L${pcfiledir}/first -L${pcfiledir} -lexternalselected
`
	c.Assert(os.WriteFile(filepath.Join(dir, "goplsd-shape.pc"), []byte(pc), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(dir, "goplsd_shape.h"), []byte("#define SIZE_N 7\n"), 0o600), qt.IsNil)
	const library = "libexternalselected.a"
	writeCgoArchive(t, ctx, cc, ar, filepath.Join(dir, library), "1")
	env := map[string]string{"PKG_CONFIG": strconv.Quote(launcher), "PKG_CONFIG_PATH": dir, "PKG_CONFIG_LIBDIR": dir}
	flags := func() string {
		t.Helper()
		// #nosec G204 -- the selected local tool reads the owned fixture.
		cmd := exec.CommandContext(ctx, launcher, "--cflags", "--libs", "goplsd-shape")
		cmd.Env = append(os.Environ(), "PKG_CONFIG_PATH="+dir, "PKG_CONFIG_LIBDIR="+dir)
		output, err := cmd.CombinedOutput()
		c.Assert(err, qt.IsNil, qt.Commentf("%s", output))
		return string(output)
	}
	original := flags()
	c.Assert(original, qt.Contains, "-lexternalselected")
	limits := manager.DefaultOptions()
	limits.RequestTimeout = time.Minute
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true, sharing: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: env}}})
	source := filepath.Join(f.root, "sizes.go")
	const code = `package fixture
/*
#cgo pkg-config: goplsd-shape
#include <goplsd_shape.h>
int external_value(void);
*/
import "C"
var Value = int(C.external_value())
var Shape [C.SIZE_N]byte
var Check [7]byte = Shape
`
	c.Assert(os.WriteFile(source, []byte(code), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	check := func(want string) int64 {
		t.Helper()
		c.Assert(flags(), qt.Equals, original)
		text := nativeText(t, ctx, session, "go_diagnostics", map[string]any{"files": []string{source}})
		c.Assert(text, qt.Contains, want, qt.Commentf("%s", text))
		status, ok := f.s.backendStatus().(map[string]any)
		c.Assert(ok, qt.IsTrue)
		sessions, ok := status["sessions"].(map[string]int64)
		c.Assert(ok, qt.IsTrue)
		return sessions["opened"]
	}
	const clean = "No diagnostics."
	before := check(clean)
	c.Assert(check(clean), qt.Equals, before)
	writeCgoArchive(t, ctx, cc, ar, filepath.Join(first, library), "2")
	c.Assert(check(clean), qt.Equals, before+1)
	c.Assert(check(clean), qt.Equals, before+1)
	header := filepath.Join(first, "goplsd_shape.h")
	c.Assert(os.WriteFile(header, []byte("#define SIZE_N 9\n"), 0o600), qt.IsNil)
	c.Assert(check("[9]byte"), qt.Equals, before+2)
	c.Assert(os.Remove(header), qt.IsNil)
	c.Assert(check(clean), qt.Equals, before+3)
}
