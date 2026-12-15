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
	"github.com/go-extras/goplsd/internal/testmodule"
	"github.com/go-extras/goplsd/internal/watch"
)

// A checkout can require cgo only through a released module. Its external
// header is outside both the checkout and Go's module archive.
func TestEngineCgoRevalidatesAReleasedDependency(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires a qualified local compiler")
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	external := t.TempDir()
	header := filepath.Join(external, "shape.h")
	c.Assert(os.WriteFile(header, []byte("typedef char shape_t[7];\n"), 0o600), qt.IsNil)
	info, err := os.Stat(header)
	c.Assert(err, qt.IsNil)
	const module = "example.test/cgodep"
	// The package directive supplies the include path. The profile does
	// not name the header or another input that would force a private cache.
	dependency := `package cgodep
/*
#cgo CPPFLAGS: -I` + strconv.Quote(external) + `
#include <shape.h>
*/
import "C"
var Shape [C.sizeof_shape_t]byte
`
	proxy := testmodule.Proxy(t, module, map[string]string{"shape.go": dependency})
	modules := t.TempDir()
	defaultCache := t.TempDir()
	limits := manager.DefaultOptions()
	limits.RequestTimeout = time.Minute
	limits.InitializationTimeout = 2 * time.Minute
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", GOWORK: "off", Env: map[string]string{
			"CC": strconv.Quote(cc), "GOMODCACHE": modules, "GOCACHE": defaultCache, "GOPROXY": "off",
		}}}})
	c.Assert(os.WriteFile(filepath.Join(f.root, "go.mod"), []byte("module example.com/editorfixture\n\ngo 1.26.11\n\nrequire "+module+" "+testmodule.Version+"\n"), 0o600), qt.IsNil)
	// #nosec G204 -- The test SDK downloads one synthetic module from an owned local proxy.
	download := exec.CommandContext(ctx, testGo(t), "mod", "download", "-modcacherw", module)
	download.Dir = f.root
	download.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOFLAGS=", "GOWORK=off", "GONOPROXY=none",
		"GOSUMDB=off", "GOMODCACHE="+modules, "GOPROXY="+watch.PathURI(proxy))
	output, err := download.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("%s", output))
	source := filepath.Join(f.root, "sites.go")
	c.Assert(os.WriteFile(source, []byte("package fixture\nimport \"example.test/cgodep\"\nvar Check [7]byte = cgodep.Shape\n"), 0o600), qt.IsNil)

	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		return nativeText(t, ctx, session, "go_diagnostics", map[string]any{"files": []string{source}})
	}
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")

	c.Assert(os.WriteFile(header, []byte("typedef char shape_t[9];\n"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(header, info.ModTime(), info.ModTime()), qt.IsNil)
	// #nosec G204 -- The test SDK rebuilds only the fixture from its owned offline cache.
	control := exec.CommandContext(ctx, testGo(t), "test", "-vet=off", "-run", "^$", ".")
	control.Dir = f.root
	control.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOFLAGS=", "GOWORK=off", "GOPROXY=off",
		"GOSUMDB=off", "GOMODCACHE="+modules, "GOCACHE="+t.TempDir(), "CGO_ENABLED=1", "CC="+strconv.Quote(cc))
	output, err = control.CombinedOutput()
	c.Assert(err, qt.IsNotNil)
	c.Assert(string(output), qt.Contains, "[9]byte")
	c.Assert(diagnostics(), qt.Contains, "[9]byte")

	c.Assert(os.WriteFile(header, []byte("typedef char shape_t[7];\n"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(header, info.ModTime(), info.ModTime()), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
}
