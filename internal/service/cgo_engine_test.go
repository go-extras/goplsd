package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/cgotools"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testgopls"
)

func TestMain(m *testing.M) {
	if code, selected := cgotools.Run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr); selected {
		os.Exit(code)
	}
	os.Exit(testgopls.RunWithCache(m))
}

// Cold rebuilds on hosted Intel Macs can outlast the ordinary service
// request budget. Keep both deadlines finite and allow the sequence to
// exercise every rebuild without altering the production defaults.
func cgoTestTimeout(timeout time.Duration) time.Duration {
	if runtime.GOOS == "darwin" && runtime.GOARCH == "amd64" {
		return 2 * timeout
	}
	return timeout
}

func cgoTestLimits(minimum time.Duration) manager.Options {
	limits := manager.DefaultOptions()
	limits.RequestTimeout = cgoTestTimeout(max(minimum, limits.RequestTimeout))
	return limits
}

// The engine invalidates generated Go types after C inputs change, including
// a transitive include, an earlier include candidate, and the compiler wrapper.
func TestEngineCgoInputsInvalidateGeneratedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the compiler wrapper is a shell script")
	}
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}
	// Each invalidation builds with a cold private cache. Keep one live
	// session per sequence so the sequences have independent deadlines.
	t.Run("include precedence and recovery", func(t *testing.T) {
		testCgoGeneratedFiles(t, compiler, true)
	})
	t.Run("compiler changes after header edits", func(t *testing.T) {
		testCgoGeneratedFiles(t, compiler, false)
	})
}

func testCgoGeneratedFiles(t *testing.T, compiler string, includeSearch bool) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(5*time.Minute))
	defer cancel()
	wrapper, writeWrapper := cgoCompilerWrapper(t, compiler)
	writeWrapper(0)
	// Each invalidation rebuilds the private cgo cache. The test allows a
	// cold rebuild per call and bounds the complete recovery sequence.
	limits := cgoTestLimits(time.Minute)
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{"CC": strconv.Quote(wrapper)}}}})
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(f.root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil) // #nosec G703 -- fixed fixture names.
	}
	write("priority/.keep", "")
	write("include/ext.h", "#include <extent.inc>\n")
	write("include/extent.inc", "#define EXT_N 7\n")
	write("shape/local.h", "#define LOCAL_N 0\n")
	write("shape/shape.go", "package shape\n\n/*\n#cgo CFLAGS: -I${SRCDIR}/../priority -I${SRCDIR}/../include\n#include \"ext.h\"\n#include \"local.h\"\n*/\nimport \"C\"\n\n// Shape has a length decided by C inputs.\nvar Shape [C.EXT_N + C.LOCAL_N + C.WRAP_N]byte\n")
	write("use/use.go", "package use\n\nimport \"example.com/editorfixture/shape\"\n\n// Check requires seven elements.\nvar Check [7]byte = shape.Shape\n")

	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	use := filepath.Join(f.root, "use", "use.go")
	length := func(want string) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{use}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		text := contentText(result)
		if want == "" {
			c.Assert(text, qt.Not(qt.Contains), "cannot use", qt.Commentf("%s", text))
		} else {
			c.Assert(text, qt.Contains, "["+want+"]byte", qt.Commentf("%s", text))
		}
	}
	length("")
	if includeSearch {
		before := openedSessions(t, f)
		write("shape/notes.txt", "not an input\n")
		length("")
		c.Assert(openedSessions(t, f), qt.Equals, before)
		write("include/extent.inc", "#define EXT_N 9\n")
		length("9")
		write("priority/extent.inc", "#define EXT_N 10\n")
		length("10")
		c.Assert(os.Remove(filepath.Join(f.root, "priority", "extent.inc")), qt.IsNil)
		length("9")

		// Deleting the header must report the missing input. Repair it
		// without reconnecting and check that the old type error clears.
		c.Assert(os.Remove(filepath.Join(f.root, "include", "ext.h")), qt.IsNil)
		shape := filepath.Join(f.root, "shape", "shape.go")
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{shape}}})
		c.Assert(err, qt.IsNil)
		c.Assert(contentText(result), qt.Contains, "ext.h")
		write("include/ext.h", "#define EXT_N 7\n")
		length("")
		return
	}

	write("include/ext.h", "#define EXT_N 12\n")
	length("12")
	write("shape/local.h", "#define LOCAL_N 1\n")
	length("13")
	writeWrapper(2)
	length("15")
	// An in-place update can keep both the launcher inode and its old mtime.
	before, err := os.Stat(wrapper)
	c.Assert(err, qt.IsNil)
	launcher, err := os.ReadFile(wrapper) // #nosec G304 G703 -- owned compiler fixture.
	c.Assert(err, qt.IsNil)
	rewritten := strings.Replace(string(launcher), " -DWRAP_N=2 ", " -DWRAP_N=3 ", 1)
	c.Assert(rewritten, qt.Not(qt.Equals), string(launcher))
	c.Assert(os.WriteFile(wrapper, []byte(rewritten), 0o700), qt.IsNil) // #nosec G306 G703 -- preserve the owned launcher's executable mode.
	c.Assert(os.Chtimes(wrapper, before.ModTime(), before.ModTime()), qt.IsNil)
	after, err := os.Stat(wrapper)
	c.Assert(err, qt.IsNil)
	c.Assert(os.SameFile(before, after), qt.IsTrue)
	c.Assert(after.Size(), qt.Equals, before.Size())
	c.Assert(after.Mode(), qt.Equals, before.Mode())
	c.Assert(after.ModTime().Equal(before.ModTime()), qt.IsTrue)
	length("16")
	write("include/ext.h", "#define EXT_N 7\n")
	write("shape/local.h", "#define LOCAL_N 0\n")
	writeWrapper(0)
	length("")
}

func cgoCompilerWrapper(t *testing.T, compiler string) (string, func(int)) {
	t.Helper()
	c := qt.New(t)
	wrapper := filepath.Join(t.TempDir(), "cc wrapper")
	writeWrapper := func(value int) {
		t.Helper()
		script := "#!/bin/sh\nexec " + compiler + " -DWRAP_N=" + strconv.Itoa(value) + " \"$@\"\n"
		next := wrapper + ".new"
		c.Assert(os.WriteFile(next, []byte(script), 0o700), qt.IsNil) // #nosec G306 -- the wrapper must be executable.
		if previous, err := os.Stat(wrapper); err == nil {
			// Replacement keeps the old size, mode, and mtime.
			c.Assert(os.Chtimes(next, previous.ModTime(), previous.ModTime()), qt.IsNil)
		} else {
			c.Assert(err, qt.ErrorIs, os.ErrNotExist)
		}
		c.Assert(os.Rename(next, wrapper), qt.IsNil)
	}
	return wrapper, writeWrapper
}

// Go applies the profile's forced include even though the header lies outside
// the checkout. Changes must reach the generated Go types on the next query.
func TestEngineCgoRevalidatesForcedExternalInclude(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a qualified local C compiler")
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	header := filepath.Join(t.TempDir(), "external extent.inc")
	c.Assert(os.WriteFile(header, []byte("#define EXT_N 7\n"), 0o600), qt.IsNil)
	f := newEditorFixtureWith(t, ctx, cgoTestLimits(0), editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{
			"CGO_CPPFLAGS": "-include " + strconv.Quote(header),
		}}}})
	source := filepath.Join(f.root, "sizes.go")
	c.Assert(os.WriteFile(source, []byte(`package fixture
import "C"
var Shape [C.EXT_N]byte
var Check [7]byte = Shape
`), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{source}}})
		c.Assert(err, qt.IsNil)
		return contentText(result)
	}
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
	before, err := os.Stat(header)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(header, []byte("#define EXT_N 9\n"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(header, before.ModTime(), before.ModTime()), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "[9]byte")
	c.Assert(os.Remove(header), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, filepath.Base(header))
	c.Assert(os.WriteFile(header, []byte("#define EXT_N 7\n"), 0o600), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
}

// Replacing an archive explicitly passed to the C linker must invalidate
// the cache even when the checkout and all effective flags are unchanged.
func TestEngineCgoRevalidatesAbsoluteArchive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires qualified local C tools")
	}
	cc, ccErr := exec.LookPath("cc")
	ar, arErr := exec.LookPath("ar")
	if ccErr != nil || arErr != nil {
		t.Skip("no C compiler or archiver")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	tools := t.TempDir()
	archive := filepath.Join(tools, "external library.a")
	writeArchive := func(value string) { writeCgoArchive(t, ctx, cc, ar, archive, value) }
	writeArchive("1")
	f := newEditorFixtureWith(t, ctx, cgoTestLimits(0), editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{
			"CGO_LDFLAGS": strconv.Quote(archive),
		}}}})
	source := filepath.Join(f.root, "sizes.go")
	c.Assert(os.WriteFile(source, []byte(`package fixture
/* int external_value(void); */
import "C"
var Value = int(C.external_value())
`), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	check := func() int64 {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{source}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		c.Assert(contentText(result), qt.Contains, "No diagnostics.")
		status, ok := f.s.backendStatus().(map[string]any)
		c.Assert(ok, qt.IsTrue)
		sessions, ok := status["sessions"].(map[string]int64)
		c.Assert(ok, qt.IsTrue)
		return sessions["opened"]
	}
	before := check()
	c.Assert(check(), qt.Equals, before)
	writeArchive("2")
	c.Assert(check(), qt.Equals, before+1)
}

// pkg-config contributes flags to cgo independently of the compiler executable.
func TestEngineCgoRevalidatesPkgConfigLauncher(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the pkg-config fixture is a shell script")
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	tools := t.TempDir()
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PKG_CONFIG", "pkg-config")
	launcher := filepath.Join(tools, "pkg-config")
	writePkgConfig := func(length int) {
		t.Helper()
		script := "#!/bin/sh\ncase \"$1\" in\n--cflags) printf '%s\\n' -DEXT_N=" + strconv.Itoa(length) + " ;;\n--libs) ;;\n*) exit 1 ;;\nesac\n"
		// #nosec G306 G703 -- owned pkg-config fixture on the test-only PATH.
		c.Assert(os.WriteFile(launcher, []byte(script), 0o700), qt.IsNil)
	}
	writePkgConfig(7)
	f := newEditorFixtureWith(t, ctx, cgoTestLimits(0), editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1"}}})
	path := filepath.Join(f.root, "sizes.go")
	const source = `package fixture

/*
#cgo pkg-config: goplsd-fixture
*/
import "C"

var Shape [C.EXT_N]byte
var Check [7]byte = Shape
`
	c.Assert(os.WriteFile(path, []byte(source), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{path}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		return contentText(result)
	}
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
	before, err := os.Stat(launcher)
	c.Assert(err, qt.IsNil)
	writePkgConfig(9)
	c.Assert(os.Chtimes(launcher, before.ModTime(), before.ModTime()), qt.IsNil)
	after, err := os.Stat(launcher)
	c.Assert(err, qt.IsNil)
	c.Assert(os.SameFile(before, after), qt.IsTrue)
	c.Assert(after.Size(), qt.Equals, before.Size())
	c.Assert(after.Mode(), qt.Equals, before.Mode())
	c.Assert(after.ModTime().Equal(before.ModTime()), qt.IsTrue)
	c.Assert(diagnostics(), qt.Contains, "[9]byte")

	// This selected launcher stays byte-for-byte unchanged while its external
	// configuration changes. Neither file belongs to the workspace inventory.
	config := filepath.Join(tools, "fixture.pc")
	c.Assert(os.WriteFile(config, []byte("-DEXT_N=8\n"), 0o600), qt.IsNil)
	const readConfig = `#!/bin/sh
case "$1" in
--cflags) IFS= read -r flags < "${0%/*}/fixture.pc" && printf '%s\n' "$flags" ;;
--libs) ;;
*) exit 1 ;;
esac
`
	c.Assert(os.WriteFile(launcher, []byte(readConfig), 0o700), qt.IsNil) // #nosec G306 G703 -- owned pkg-config fixture.
	c.Assert(diagnostics(), qt.Contains, "[8]byte")
	c.Assert(os.WriteFile(config, []byte("-DEXT_N=6\n"), 0o600), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "[6]byte")
}

// Two views of one checkout may select different .pc files for the same name.
func TestEngineCgoPkgConfigSearchByProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires qualified local cgo tools")
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	launcher, err := exec.LookPath("pkg-config")
	if err != nil {
		t.Skip("no pkg-config")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(5*time.Minute))
	defer cancel()
	fallback, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(dir, size string) {
		t.Helper()
		data := "Name: goplsd-shape\nDescription: fixture\nVersion: 1.0\nCflags: -DEXT_N=" + size + "\n"
		c.Assert(os.WriteFile(filepath.Join(dir, "goplsd-shape.pc"), []byte(data), 0o600), qt.IsNil)
	}
	write(fallback, "7")
	write(second, "9")
	profile := func(path string) project.Profile {
		return project.Profile{CGO: "1", Env: map[string]string{
			"PKG_CONFIG": strconv.Quote(launcher), "PKG_CONFIG_PATH": path, "PKG_CONFIG_LIBDIR": fallback,
		}}
	}
	limits := cgoTestLimits(time.Minute)
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true, sharing: true,
		profiles: map[string]project.Profile{"default": profile(first), "other": profile(second)}})
	path := filepath.Join(f.root, "sizes.go")
	const source = `package fixture

// #cgo pkg-config: goplsd-shape
import "C"

var Shape [C.EXT_N]byte
var Check [7]byte = Shape
`
	c.Assert(os.WriteFile(path, []byte(source), 0o600), qt.IsNil)
	check := func(session *mcp.ClientSession, want string) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{path}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		c.Assert(contentText(result), qt.Contains, want)
	}
	a, closeA := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root})
	defer closeA()
	check(a, "No diagnostics.")
	b, closeB := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Profile: "other"})
	defer closeB()
	check(b, "[9]byte")
	// The package now exists earlier on the first profile's search path.
	write(first, "8")
	check(a, "[8]byte")
	check(b, "[9]byte")
}

// A package can begin using cgo without adding any C-family files.
// A later compiler replacement must invalidate its generated Go types.
func TestEngineInlineCgoRevalidatesTheCompiler(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the compiler wrapper is a shell script")
	}
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}

	for _, test := range []struct {
		name string
		live bool
	}{{"first attach", false}, {"introduced in a live session", true}} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
			defer cancel()
			wrapper, writeWrapper := cgoCompilerWrapper(t, compiler)
			writeWrapper(12)
			f := newEditorFixtureWith(t, ctx, cgoTestLimits(0), editorFixtureSetup{embedded: true,
				profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{"CC": strconv.Quote(wrapper)}}}})
			shape := filepath.Join(f.root, "shape", "shape.go")
			use := filepath.Join(f.root, "use", "use.go")
			for _, name := range []string{shape, use} {
				c.Assert(os.MkdirAll(filepath.Dir(name), 0o700), qt.IsNil)
			}
			c.Assert(os.WriteFile(use, []byte(`package use
import "example.com/editorfixture/shape"
var Check [7]byte = shape.Shape
`), 0o600), qt.IsNil)
			const inline = `package shape

/*
#if !defined(WRAP_N)
#error Missing wrapper flag
#endif
*/
import "C"

var Shape [C.WRAP_N]byte
`
			start := inline
			if test.live {
				start = "package shape\nvar Shape [7]byte\n"
			}
			c.Assert(os.WriteFile(shape, []byte(start), 0o600), qt.IsNil)
			session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
			defer closeSession()
			diagnostics := func() string {
				t.Helper()
				result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{use}}})
				c.Assert(err, qt.IsNil)
				c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
				return contentText(result)
			}
			if test.live {
				c.Assert(diagnostics(), qt.Not(qt.Contains), "cannot use")
				caches, err := os.ReadDir(filepath.Join(f.runtimeDir, "engine-gocache"))
				c.Assert(err, qt.IsNil)
				c.Assert(caches, qt.HasLen, 1)
				c.Assert(os.WriteFile(shape, []byte(inline), 0o600), qt.IsNil)
			}
			c.Assert(diagnostics(), qt.Contains, "[12]byte")
			writeWrapper(15)
			c.Assert(diagnostics(), qt.Contains, "[15]byte")
		})
	}
}

// Two worktrees of one cgo module with different header contents keep their
// own types on one engine with sharing. References to Go declarations in a
// cgo file map to the original source; a definition of a C name points into
// a generated file in a Go build cache, outside every root.
func TestEngineCgoLocationsAndDivergentWorktrees(t *testing.T) {
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	// The first diagnostic compiles cgo inputs in a cold private Go cache.
	limits := cgoTestLimits(time.Minute)
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true, sharing: true,
		profiles: map[string]project.Profile{"default": {CGO: "1"}}})
	shape := "package shape\n\n/*\n#cgo CFLAGS: -I${SRCDIR}/../include\n#include \"ext.h\"\n*/\nimport \"C\"\n\n// Shape has a length decided by a header.\nvar Shape [C.EXT_N]byte\n\n// Size returns the length.\nfunc Size() int { return len(Shape) }\n"
	files := map[string]string{
		"shape/shape.go": shape,
		"use/use.go":     "package use\n\nimport \"example.com/editorfixture/shape\"\n\n// Check requires seven elements.\nvar Check [7]byte = shape.Shape\n",
	}
	sibling := t.TempDir()
	for root, header := range map[string]string{f.root: "#define EXT_N 7\n", sibling: "#define EXT_N 9\n"} {
		all := map[string]string{"include/ext.h": header}
		maps.Copy(all, files)
		if root == sibling {
			for _, name := range []string{"go.mod", "api.go", "external.go"} {
				data, err := os.ReadFile(filepath.Join(f.root, name)) // #nosec G304 -- the test copies its own fixture.
				c.Assert(err, qt.IsNil)
				all[name] = string(data)
			}
		}
		for name, text := range all {
			path := filepath.Join(root, filepath.FromSlash(name))
			c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
			c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil) // #nosec G703 -- fixed fixture names.
		}
	}
	c.Assert(f.s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: sibling, Discovery: "none",
		Profiles: map[string]project.Profile{"default": {CGO: "1"}}}}).Error, qt.IsNil)

	diagnostics := func(root string) string {
		t.Helper()
		session, closeSession := nativeClient(t, ctx, f.runtimeDir, root)
		defer closeSession()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{filepath.Join(root, "use", "use.go")}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		return contentText(result)
	}
	c.Assert(diagnostics(f.root), qt.Not(qt.Contains), "cannot use")
	c.Assert(diagnostics(sibling), qt.Contains, "[9]byte")
	c.Assert(os.WriteFile(filepath.Join(f.root, "include", "ext.h"), []byte("#define EXT_N 11\n"), 0o600), qt.IsNil)
	c.Assert(diagnostics(f.root), qt.Contains, "[11]byte")
	c.Assert(diagnostics(sibling), qt.Contains, "[9]byte")

	client, _, _ := openEditorAt(t, ctx, f, sibling, "cgo editor", "Disk")
	uri := keeper.FileURI(filepath.Join(sibling, "shape", "shape.go"))
	position := func(fragment string, offset int) map[string]int {
		index := strings.Index(shape, fragment) + offset
		return map[string]int{"line": strings.Count(shape[:index], "\n"), "character": index - strings.LastIndex(shape[:index], "\n") - 1}
	}
	var references []struct {
		URI   string `json:"uri"`
		Range struct {
			Start struct {
				Line int `json:"line"`
			} `json:"start"`
		} `json:"range"`
	}
	var raw json.RawMessage
	c.Assert(client.Call(ctx, "textDocument/references", map[string]any{"textDocument": map[string]any{"uri": uri},
		"position": position("var Shape", 4), "context": map[string]bool{"includeDeclaration": true}}, &raw), qt.IsNil)
	c.Assert(json.Unmarshal(raw, &references), qt.IsNil)
	lines := map[string][]int{}
	for _, reference := range references {
		lines[filepath.Base(reference.URI)] = append(lines[filepath.Base(reference.URI)], reference.Range.Start.Line)
		c.Assert(strings.HasPrefix(reference.URI, keeper.FileURI(sibling)+"/"), qt.IsTrue, qt.Commentf("%s", reference.URI))
	}
	c.Assert(lines["shape.go"], qt.DeepEquals, []int{9, 12})
	c.Assert(lines["use.go"], qt.DeepEquals, []int{5})

	var definition []struct {
		URI string `json:"uri"`
	}
	c.Assert(client.Call(ctx, "textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": uri},
		"position": position("C.EXT_N", 2)}, &raw), qt.IsNil)
	c.Assert(json.Unmarshal(raw, &definition), qt.IsNil)
	c.Assert(definition, qt.HasLen, 1)
	for _, root := range []string{f.root, sibling} {
		c.Assert(strings.HasPrefix(definition[0].URI, keeper.FileURI(root)+"/"), qt.IsFalse, qt.Commentf("%s", definition[0].URI))
	}
	// Editor sessions keep the shared build cache, so the generated file is
	// there; a manager session's would be in its private cache.
	c.Assert(filepath.Base(definition[0].URI), qt.Not(qt.Equals), "shape.go")
}

// The C compiler can select a transitive header outside the observed checkout.
// A missing earlier search root becoming available also changes its selection.
func TestEngineCgoRevalidatesExternalHeaderSearch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a qualified local C compiler")
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	external := t.TempDir()
	earlier, later := filepath.Join(external, "earlier headers"), filepath.Join(external, "later headers")
	c.Assert(os.Mkdir(later, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(later, "shape.h"), []byte("#define EXTENT <extent.inc>\n#include EXTENT\n"), 0o600), qt.IsNil)
	selected := filepath.Join(later, "extent.inc")
	c.Assert(os.WriteFile(selected, []byte("typedef char shape_t[7];\n"), 0o600), qt.IsNil)
	f := newEditorFixtureWith(t, ctx, cgoTestLimits(0), editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{
			"CGO_CPPFLAGS": "-I " + strconv.Quote(earlier) + " -I " + strconv.Quote(later),
		}}}})
	source := filepath.Join(f.root, "sizes.go")
	c.Assert(os.WriteFile(source, []byte(`package fixture
/*
#include <shape.h>
*/
import "C"
var Shape [C.sizeof_shape_t]byte
var Check [7]byte = Shape
`), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{source}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		return contentText(result)
	}
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
	before, err := os.Stat(selected)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(selected, []byte("typedef char shape_t[9];\n"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(selected, before.ModTime(), before.ModTime()), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "[9]byte")
	c.Assert(os.Mkdir(earlier, 0o700), qt.IsNil)
	shadow := filepath.Join(earlier, "extent.inc")
	c.Assert(os.WriteFile(shadow, []byte("typedef char shape_t[8];\n"), 0o600), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "[8]byte")
	c.Assert(os.Remove(shadow), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "[9]byte")
	c.Assert(os.Remove(selected), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "extent.inc")
	c.Assert(os.WriteFile(selected, []byte("typedef char shape_t[7];\n"), 0o600), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
}

// Clang's cgo type probes disable builtins. The preamble can select an
// external header in those probes that macro discovery never reads.
func TestEngineCgoRevalidatesAHeaderUsedOnlyForTypeInference(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a qualified local Clang toolchain")
	}
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("no Clang compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(2*time.Minute))
	defer cancel()
	external := t.TempDir()
	header := filepath.Join(external, "type_extent.h")
	c.Assert(os.WriteFile(header, []byte("typedef char extent_t[7];\n"), 0o600), qt.IsNil)
	f := newEditorFixtureWith(t, ctx, cgoTestLimits(0), editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{
			"CC": strconv.Quote(clang), "CGO_CPPFLAGS": "-I " + strconv.Quote(external),
		}}}})
	source := filepath.Join(f.root, "sizes.go")
	c.Assert(os.WriteFile(source, []byte(`package fixture
/*
#if __has_builtin(memcpy)
typedef char extent_t[7];
#else
#include <type_extent.h>
#endif
*/
import "C"
var Shape [C.sizeof_extent_t]byte
var Check [7]byte = Shape
`), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{source}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		return contentText(result)
	}
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
	before, err := os.Stat(header)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(header, []byte("typedef char extent_t[9];\n"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(header, before.ModTime(), before.ModTime()), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "[9]byte")
}

// Standalone sources use the generated export header alongside external
// headers that the cgo preamble never sees.
func TestEngineCgoRevalidatesHeadersUsedByStandaloneSources(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires qualified local C and C++ compilers")
	}
	for _, test := range []struct {
		name, compiler, variable, filename, check string
	}{
		{"C", "cc", "CC", "value.c", `_Static_assert(EXTERNAL_N, "EXTERNAL_STANDALONE_HEADER_CHANGED");` + "\n" + `int value(void) { return EXTERNAL_N; }`},
		{"C++", "c++", "CXX", "value.cpp", `static_assert(EXTERNAL_N, "EXTERNAL_STANDALONE_HEADER_CHANGED");` + "\n" + `extern "C" int value(void) { return EXTERNAL_N; }`},
	} {
		t.Run(test.name, func(t *testing.T) {
			compiler, err := exec.LookPath(test.compiler)
			if err != nil {
				t.Skipf("no %s compiler", test.name)
			}
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(5*time.Minute))
			defer cancel()
			external := t.TempDir()
			earlier := filepath.Join(external, "earlier headers")
			header := filepath.Join(external, "standalone_only.h")
			const valid = "#define EXTERNAL_N 1\n"
			const broken = "#define EXTERNAL_N 0\n"
			c.Assert(os.WriteFile(header, []byte(valid), 0o600), qt.IsNil)
			limits := cgoTestLimits(time.Minute)
			f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
				profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{
					test.variable:  strconv.Quote(compiler),
					"CGO_CPPFLAGS": "-I " + strconv.Quote(earlier) + " -I " + strconv.Quote(external),
				}}}})
			source := filepath.Join(f.root, "sizes.go")
			c.Assert(os.WriteFile(source, []byte(`package fixture
/* int value(void); */
import "C"
func Value() int { return int(C.value()) }
`), 0o600), qt.IsNil)
			body := "#include \"_cgo_export.h\"\n#include <standalone_only.h>\n" + test.check + "\n"
			c.Assert(os.WriteFile(filepath.Join(f.root, test.filename), []byte(body), 0o600), qt.IsNil)
			session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
			defer closeSession()
			diagnostics := func() string {
				t.Helper()
				result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{source}}})
				c.Assert(err, qt.IsNil)
				return contentText(result)
			}
			c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
			if test.name == "C" {
				c.Assert(os.Mkdir(earlier, 0o700), qt.IsNil)
				shadow := filepath.Join(earlier, filepath.Base(header))
				c.Assert(os.WriteFile(shadow, []byte(broken), 0o600), qt.IsNil)
				c.Assert(diagnostics(), qt.Contains, "EXTERNAL_STANDALONE_HEADER_CHANGED")
				c.Assert(os.Remove(shadow), qt.IsNil)
				c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
			}
			before, err := os.Stat(header)
			c.Assert(err, qt.IsNil)
			c.Assert(os.WriteFile(header, []byte(broken), 0o600), qt.IsNil)
			c.Assert(os.Chtimes(header, before.ModTime(), before.ModTime()), qt.IsNil)
			c.Assert(diagnostics(), qt.Contains, "EXTERNAL_STANDALONE_HEADER_CHANGED")
		})
	}
}

// The assembler selected by the C compiler can change independently of its launcher.
func TestEngineCgoRevalidatesTheSelectedAssembler(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires Darwin Clang")
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	tools := t.TempDir()
	assembler := filepath.Join(tools, "as")
	writeAssembler := func(mode string) {
		t.Helper()
		script := "#!/bin/sh\nif [ " + mode + " = B ]; then\n" +
			"  printf '%s\\n' 'selected assembler changed' >&2\n  exit 1\n" +
			"fi\nexec /usr/bin/as \"$@\"\n"
		c.Assert(os.WriteFile(assembler, []byte(script), 0o700), qt.IsNil) // #nosec G306 -- owned executable fixture.
	}
	writeAssembler("A")
	stamp, err := os.Stat(assembler)
	c.Assert(err, qt.IsNil)
	wrapper := filepath.Join(tools, "compiler")
	prefix := strconv.Quote(tools + string(filepath.Separator))
	compiler := "#!/bin/sh\nfor last do :; done\n" +
		"case \"$last\" in selector.c|*/selector.c) exec " + strconv.Quote(cc) +
		" -fno-integrated-as -B " + prefix + " \"$@\" ;; esac\nexec " +
		strconv.Quote(cc) + " \"$@\"\n"
	c.Assert(os.WriteFile(wrapper, []byte(compiler), 0o700), qt.IsNil) // #nosec G306 -- owned executable fixture.
	limits := cgoTestLimits(time.Minute)
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{
			"CC": strconv.Quote(wrapper),
		}}}})
	source := filepath.Join(f.root, "sizes.go")
	c.Assert(os.WriteFile(source, []byte(`package fixture
/* int value(void); */
import "C"
var Value = int(C.value())
`), 0o600), qt.IsNil)
	cFile := filepath.Join(f.root, "selector.c")
	c.Assert(os.WriteFile(cFile, []byte("int value(void) { return 7; }\n"), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		return nativeText(t, ctx, session, "go_diagnostics", map[string]any{"files": []string{source}})
	}
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
	writeAssembler("B")
	c.Assert(os.Chtimes(assembler, stamp.ModTime(), stamp.ModTime()), qt.IsNil)
	// #nosec G204 G702 -- invoke the compiler wrapper created by this fixture.
	probe := exec.CommandContext(ctx, wrapper, "-c", "-o", filepath.Join(tools, "control.o"), cFile)
	out, err := probe.CombinedOutput()
	c.Assert(err, qt.IsNotNil)
	c.Assert(string(out), qt.Contains, "selected assembler changed")
	c.Assert(diagnostics(), qt.Contains, "selected assembler changed")
	writeAssembler("A")
	c.Assert(os.Chtimes(assembler, stamp.ModTime(), stamp.ModTime()), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
}

// The assembler handles .include after the C preprocessor has emitted its
// dependency list. A changed include must invalidate a warm cgo result.
func TestEngineCgoRevalidatesAnAssemblerInclude(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires a qualified local assembler")
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	include := filepath.Join(t.TempDir(), "assembler-only.inc")
	const valid = ".byte 7\n"
	const broken = ".bode 7\n"
	c.Assert(os.WriteFile(include, []byte(valid), 0o600), qt.IsNil)
	stamp, err := os.Stat(include)
	c.Assert(err, qt.IsNil)
	write := func(content string) {
		t.Helper()
		c.Assert(os.WriteFile(include, []byte(content), 0o600), qt.IsNil)
		c.Assert(os.Chtimes(include, stamp.ModTime(), stamp.ModTime()), qt.IsNil)
	}
	limits := cgoTestLimits(time.Minute)
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1"}}})
	source := filepath.Join(f.root, "sizes.go")
	c.Assert(os.WriteFile(source, []byte(`package fixture
/* static inline int width(void) { return 7; } */
import "C"
var Width = int(C.width())
`), 0o600), qt.IsNil)
	assembly := ".text\n.include " + strconv.Quote(include) + "\n"
	c.Assert(os.WriteFile(filepath.Join(f.root, "shape.s"), []byte(assembly), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		return nativeText(t, ctx, session, "go_diagnostics", map[string]any{"files": []string{source}})
	}
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
	write(broken)
	c.Assert(diagnostics(), qt.Contains, "assembler-only.inc")
	c.Assert(diagnostics(), qt.Contains, "assembler-only.inc")
	write(valid)
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
}

// An asm statement expanded from a C or C++ header can open files that
// the preprocessor never reports. Its failure must invalidate a warm session.
func TestEngineCgoRevalidatesInlineAssemblerInclude(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires a qualified local assembler")
	}
	for _, test := range []struct {
		name, compiler, file, linkage string
	}{
		{"C", "cc", "shape.c", ""},
		{"C++", "c++", "shape.cpp", `extern "C" `},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := exec.LookPath(test.compiler); err != nil {
				t.Skipf("no %s compiler", test.compiler)
			}
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
			defer cancel()
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			external := t.TempDir()
			payload := filepath.Join(external, "inline-assembler.inc")
			const valid = ".byte 7\n"
			const invalid = ".bode 7\n"
			c.Assert(os.WriteFile(payload, []byte(valid), 0o600), qt.IsNil)
			stamp, err := os.Stat(payload)
			c.Assert(err, qt.IsNil)
			write := func(content string) {
				t.Helper()
				c.Assert(os.WriteFile(payload, []byte(content), 0o600), qt.IsNil)
				c.Assert(os.Chtimes(payload, stamp.ModTime(), stamp.ModTime()), qt.IsNil)
			}
			limits := cgoTestLimits(time.Minute)
			f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
				profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{
					"CGO_CPPFLAGS": "-I " + strconv.Quote(external),
				}}}})
			source := filepath.Join(f.root, "sizes.go")
			c.Assert(os.WriteFile(source, []byte(`package fixture
/* int value(void); */
import "C"
var Value = int(C.value())
`), 0o600), qt.IsNil)
			assembly := ".text\n.include " + strconv.Quote(payload) + "\n"
			header := "#define JOIN(a, b) a##b\n#define LOAD_ASSEMBLY JOIN(__a, sm__)(" + strconv.Quote(assembly) + ")\n"
			c.Assert(os.WriteFile(filepath.Join(external, "shape.h"), []byte(header), 0o600), qt.IsNil)
			body := "#include <shape.h>\nLOAD_ASSEMBLY;\n" + test.linkage + "int value(void) { return 7; }\n"
			c.Assert(os.WriteFile(filepath.Join(f.root, test.file), []byte(body), 0o600), qt.IsNil) // #nosec G703 -- fixed fixture filenames.
			session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
			defer closeSession()
			diagnostics := func() string {
				t.Helper()
				return nativeText(t, ctx, session, "go_diagnostics", map[string]any{"files": []string{source}})
			}
			c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
			write(invalid)
			c.Assert(diagnostics(), qt.Contains, "inline-assembler.inc")
			c.Assert(diagnostics(), qt.Contains, "inline-assembler.inc")
			write(valid)
			c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
		})
	}
}

// A header tested only through __has_include can affect generated types
// even when GCC's dependency list includes neither the hit nor the miss.
func TestEngineCgoRevalidatesAHeaderExistenceTest(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GCC's conditional include behavior")
	}
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("no GCC")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	external := t.TempDir()
	marker := filepath.Join(external, "optional-marker.h")
	limits := cgoTestLimits(time.Minute)
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{
			"CC":           "gcc",
			"CGO_CPPFLAGS": "-I " + strconv.Quote(external),
		}}}})
	source := filepath.Join(f.root, "sizes.go")
	c.Assert(os.WriteFile(source, []byte(`package fixture
/*
static const char build_clock[] = __TIME__;
static const char source_clock[] = __TIMESTAMP__;
#if __has_include(<optional-marker.h>)
typedef char extent_t[9];
#else
typedef char extent_t[7];
#endif
*/
import "C"
var Shape [len(C.extent_t{})]byte
var Check [7]byte = Shape
`), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		return nativeText(t, ctx, session, "go_diagnostics", map[string]any{"files": []string{source}})
	}
	opened := func() int64 {
		t.Helper()
		status, ok := f.s.backendStatus().(map[string]any)
		c.Assert(ok, qt.IsTrue)
		sessions, ok := status["sessions"].(map[string]int64)
		c.Assert(ok, qt.IsTrue)
		return sessions["opened"]
	}
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
	initial := opened()
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
	c.Assert(opened(), qt.Equals, initial)
	c.Assert(os.WriteFile(marker, nil, 0o600), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "[9]byte")
	c.Assert(opened(), qt.Equals, initial+1)
	c.Assert(os.Remove(marker), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
	c.Assert(opened(), qt.Equals, initial+2)
}

// The failing cgo type probe can leave no named compilation to replay.
func TestEngineCgoRecoversAnAssemblerIncludeInThePreamble(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires a qualified local assembler")
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	external := t.TempDir()
	payload := filepath.Join(external, "preamble-assembler.inc")
	c.Assert(os.WriteFile(payload, []byte(".bode 7\n"), 0o600), qt.IsNil)
	stamp, err := os.Stat(payload)
	c.Assert(err, qt.IsNil)
	limits := cgoTestLimits(time.Minute)
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1"}}})
	source := filepath.Join(f.root, "sizes.go")
	assembly := ".text\n.include " + strconv.Quote(payload) + "\n"
	body := "package fixture\n/*\n__asm__(" + strconv.Quote(assembly) + ");\n" +
		"static int value(void) { return 7; }\n*/\nimport \"C\"\nvar Value = int(C.value())\n"
	c.Assert(os.WriteFile(source, []byte(body), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		return nativeText(t, ctx, session, "go_diagnostics", map[string]any{"files": []string{source}})
	}
	c.Assert(diagnostics(), qt.Contains, "preamble-assembler.inc")
	c.Assert(os.WriteFile(payload, []byte(".byte 7\n"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(payload, stamp.ModTime(), stamp.ModTime()), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
}

// A Fortran INCLUDE is selected by FC rather than the C compiler. Its
// contents can change while Go retains the generated cgo files.
func TestEngineCgoRevalidatesAFortranInclude(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires qualified local Fortran tools")
	}
	if _, err := exec.LookPath("gfortran"); err != nil {
		t.Skip("no GNU Fortran compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	include := filepath.Join(t.TempDir(), "value.fi")
	const valid = "  ret = 7\n"
	const broken = "  ret ? 7\n"
	c.Assert(os.WriteFile(include, []byte(valid), 0o600), qt.IsNil)
	stamp, err := os.Stat(include)
	c.Assert(err, qt.IsNil)
	write := func(content string) {
		t.Helper()
		c.Assert(os.WriteFile(include, []byte(content), 0o600), qt.IsNil)
		c.Assert(os.Chtimes(include, stamp.ModTime(), stamp.ModTime()), qt.IsNil)
	}
	limits := cgoTestLimits(time.Minute)
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1"}}})
	source := filepath.Join(f.root, "sizes.go")
	body := "package fixture\n/*\n#cgo FFLAGS: -I " + strconv.Quote(filepath.Dir(include)) + "\n" + `int value(void);
*/
import "C"
var Number = int(C.value())
`
	c.Assert(os.WriteFile(source, []byte(body), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(f.root, "value.f90"), []byte(`function value() result(ret) bind(C)
  use iso_c_binding, only: c_int
  integer(c_int) :: ret
  integer :: status
  call get_environment_variable('GOPLSD_FORTRAN_FIXTURE', status=status)
  include 'value.fi'
end function value
`), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		return nativeText(t, ctx, session, "go_diagnostics", map[string]any{"files": []string{source}})
	}
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
	write(broken)
	c.Assert(diagnostics(), qt.Contains, "Unclassifiable statement")
	write(valid)
	c.Assert(diagnostics(), qt.Contains, "No diagnostics.")
}

func TestEngineCgoRevalidatesASearchSelectedArchive(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires a supported linker dependency report")
	}
	cc, ccErr := exec.LookPath("cc")
	ar, arErr := exec.LookPath("ar")
	if ccErr != nil || arErr != nil {
		t.Skip("no C compiler or archiver")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(3*time.Minute))
	defer cancel()
	tools := t.TempDir()
	archive := filepath.Join(tools, "libexternalselected.a")
	writeArchive := func(value string) { writeCgoArchive(t, ctx, cc, ar, archive, value) }
	writeArchive("1")
	limits := cgoTestLimits(time.Minute)
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{
			"CGO_LDFLAGS": "-L " + strconv.Quote(tools) + " -lexternalselected",
		}}}})
	source := filepath.Join(f.root, "sizes.go")
	c.Assert(os.WriteFile(source, []byte(`package fixture
/* int external_value(void); */
import "C"
var Value = int(C.external_value())
`), 0o600), qt.IsNil)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	check := func() int64 {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{source}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		c.Assert(contentText(result), qt.Contains, "No diagnostics.")
		status, ok := f.s.backendStatus().(map[string]any)
		c.Assert(ok, qt.IsTrue)
		sessions, ok := status["sessions"].(map[string]int64)
		c.Assert(ok, qt.IsTrue)
		return sessions["opened"]
	}
	before := check()
	c.Assert(check(), qt.Equals, before)
	writeArchive("2")
	c.Assert(check(), qt.Equals, before+1)
	c.Assert(check(), qt.Equals, before+1)

	c.Assert(os.Remove(archive), qt.IsNil)
	c.Assert(check(), qt.Equals, before+2)
	writeArchive("3")
	c.Assert(check(), qt.Equals, before+3)
}

func TestEngineCgoEditorRefreshesAnExternalHeader(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires qualified local cgo tools")
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	for _, configuration := range []bool{true, false} {
		t.Run("workspaceConfiguration="+strconv.FormatBool(configuration), func(t *testing.T) {
			testEngineCgoEditorRefresh(t, configuration, false)
		})
	}
	t.Run("first-cgo-in-overlay", func(t *testing.T) {
		testEngineCgoEditorRefresh(t, true, true)
	})
}

func testEngineCgoEditorRefresh(t *testing.T, configuration, cgoInOverlay bool) {
	t.Helper()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(4*time.Minute))
	defer cancel()
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	external := t.TempDir()
	header := filepath.Join(external, "editor_shape.h")
	c.Assert(os.WriteFile(header, []byte("#define EDITOR_SHAPE_N 7\n"), 0o600), qt.IsNil)
	limits := cgoTestLimits(time.Minute)
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{
			"CGO_CPPFLAGS": "-I " + strconv.Quote(external),
		}}}})
	cgoSource := `package fixture
/* #include <editor_shape.h> */
import "C"
var Shape [C.EDITOR_SHAPE_N]byte
`
	text := editorSource("UnsavedCgo")
	if cgoInOverlay {
		text = cgoSource + strings.TrimPrefix(text, "package fixture\n")
	} else {
		c.Assert(os.WriteFile(filepath.Join(f.root, "sizes.go"), []byte(cgoSource), 0o600), qt.IsNil)
	}
	client, info, abort := openConfiguredEditor(t, ctx, f, f.root, "cgo editor", "UnsavedCgo", configuration)
	defer abort()
	path := filepath.Join(f.root, "api.go")
	uri := keeper.FileURI(path)
	text += "var Check [7]byte = Shape\n"
	c.Assert(client.Notify(ctx, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 2},
		"contentChanges": []map[string]string{{"text": text}}}), qt.IsNil)
	hover := func(want string) {
		t.Helper()
		var result json.RawMessage
		err := client.Call(ctx, "textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": uri},
			"position": map[string]int{"line": strings.Count(text, "\n") - 1, "character": len("var Check [7]byte = Sh")}}, &result)
		c.Assert(err, qt.IsNil, qt.Commentf("hover cause: %v", errors.Unwrap(err)))
		c.Assert(string(result), qt.Contains, want)
	}
	hover("[7]byte")
	bound, closeBound := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{EditorSession: info.Handle})
	defer closeBound()
	checks := func() string {
		return nativeText(t, ctx, bound, "go_diagnostics", map[string]any{"files": []string{path}})
	}
	c.Assert(checks(), qt.Contains, "No diagnostics.")

	stamp, err := os.Stat(header)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(header, []byte("#define EDITOR_SHAPE_N 9\n"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(header, stamp.ModTime(), stamp.ModTime()), qt.IsNil)
	hover("[9]byte")
	c.Assert(checks(), qt.Contains, "[9]byte")
	c.Assert(nativeText(t, ctx, bound, "go_search", map[string]any{"query": "Marker"}), qt.Contains, "UnsavedCgoMarker")
}

// A cgo profile whose C compiler is missing is refused at attach. Without
// the check, gopls reported the compiler only as package errors and kept
// answering navigation from a partial analysis.
func TestEngineRefusesACgoProfileWithoutItsCompiler(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	missing := filepath.Join(t.TempDir(), "absent", "cc")
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{"CC": missing}}}})
	c.Assert(os.MkdirAll(filepath.Join(f.root, "wrap"), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(f.root, "wrap", "wrap.go"), []byte("package wrap\n\n// #define N 1\nimport \"C\"\n\n// N comes from C.\nconst N = C.N\n"), 0o600), qt.IsNil)

	session, err := connectNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root})
	if err == nil {
		defer func() { c.Check(session.Close(), qt.IsNil) }()
		_, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "Marker"}})
	}
	c.Assert(err, qt.IsNotNil)
	c.Assert(failureCode(err), qt.Equals, string(contract.CodeWorkspaceLoadFailed), qt.Commentf("%v", err))

	t.Run("install the missing compiler without editing the checkout", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("requires a compiler symlink")
		}
		cc, err := exec.LookPath("cc")
		if err != nil {
			t.Skip("no C compiler")
		}
		c := qt.New(t)
		c.Assert(os.MkdirAll(filepath.Dir(missing), 0o700), qt.IsNil)
		c.Assert(os.Symlink(cc, missing), qt.IsNil)
		// The cold replacement can ask the client to retry while it
		// establishes its compiler observations.
		recovered, closeClient := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root})
		defer closeClient()
		source := filepath.Join(f.root, "wrap", "wrap.go")
		// Initialize can succeed while the replacement compiler's semantic
		// evidence is still loading. Repeat only this read and only for the
		// broker's retryable not_ready result.
		readyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		for {
			result, err := recovered.CallTool(readyCtx, &mcp.CallToolParams{
				Name: "go_diagnostics", Arguments: map[string]any{"files": []string{source}},
			})
			c.Assert(err, qt.IsNil)
			if !result.IsError {
				c.Assert(contentText(result), qt.Contains, "No diagnostics.")
				break
			}
			metadata, err := json.Marshal(result.GetMeta()[contract.ErrorMetadataKey])
			c.Assert(err, qt.IsNil)
			var failure contract.Failure
			c.Assert(json.Unmarshal(metadata, &failure), qt.IsNil)
			c.Assert(failure.Code, qt.Equals, contract.CodeNotReady, qt.Commentf("%s", contentText(result)))
			select {
			case <-readyCtx.Done():
				t.Fatalf("compiler recovery did not become ready: %v", readyCtx.Err())
			case <-time.After(250 * time.Millisecond):
			}
		}
	})
}
