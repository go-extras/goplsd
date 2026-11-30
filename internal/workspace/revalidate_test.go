package workspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

func TestBoundIndexedResolutionObservesContentAndTopology(t *testing.T) {
	c := qt.New(t)
	r := testResolver(t)
	sdk, program := testDirectSDK(t, r)
	root := repository(t)
	p := registration(t, root)
	p.Profiles["default"] = project.Profile{Go: program, GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}
	ctx := t.Context()
	var goCalls int
	run := r.Run
	r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		if arguments[0] == "env" || arguments[0] == "mod" || arguments[0] == "work" {
			goCalls++
		}
		return run(ctx, executable, directory, environment, arguments)
	}
	bound, err := r.ResolveIndexed(ctx, p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(bound.evidence, qt.IsNotNil)
	c.Assert(bound.Inspection().evidence, qt.IsNil)
	goCalls = 0
	c.Assert(r.Revalidate(ctx, p, bound, "backend"), qt.IsNil)
	c.Assert(goCalls, qt.Equals, 0)
	plain, err := r.Resolve(ctx, p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(plain.ID, qt.Equals, bound.ID)
	c.Assert(goCalls, qt.Equals, 3)

	t.Run("equal-stat module bytes", func(t *testing.T) {
		path := filepath.Join(root, "go.mod")
		rewriteEqualStat(t, path, "example.com/shared", "example.com/edited")
		t.Cleanup(func() { rewriteEqualStat(t, path, "example.com/edited", "example.com/shared") })
		goCalls = 0
		err := r.Revalidate(ctx, p, bound, "backend")
		qt.Assert(t, code(t, err), qt.Equals, contract.CodeStaleGeneration)
		qt.Assert(t, goCalls, qt.Equals, 3)
	})
	t.Run("equal-stat SDK defaults", func(t *testing.T) {
		path := filepath.Join(sdk, "go.env")
		before := "GOFLAGS=\n#" + strings.Repeat("x", len("-mod=readonly"))
		after := "GOFLAGS=-mod=readonly\n#"
		rewriteEqualStat(t, path, before, after)
		t.Cleanup(func() { rewriteEqualStat(t, path, after, before) })
		goCalls = 0
		err := r.Revalidate(ctx, p, bound, "backend")
		qt.Assert(t, code(t, err), qt.Equals, contract.CodeStaleGeneration)
		qt.Assert(t, goCalls, qt.Equals, 3)
	})
	t.Run("vendor directory appears", func(t *testing.T) {
		vendor := filepath.Join(root, "vendor")
		qt.Assert(t, os.Mkdir(vendor, 0o700), qt.IsNil)
		t.Cleanup(func() { qt.Check(t, os.Remove(vendor), qt.IsNil) })
		goCalls = 0
		err := r.Revalidate(ctx, p, bound, "backend")
		qt.Assert(t, code(t, err), qt.Equals, contract.CodeStaleGeneration)
		qt.Assert(t, goCalls, qt.Equals, 3)
	})
	t.Run("nested checkout appears", func(subtest *testing.T) {
		child := filepath.Join(root, "nested")
		gitCommand(subtest, root, "worktree", "add", "--detach", child, "HEAD")
		subtest.Cleanup(func() { gitCommand(t, root, "worktree", "remove", child) })
		goCalls = 0
		err := r.Revalidate(ctx, p, bound, "backend")
		qt.Assert(subtest, code(subtest, err), qt.Equals, contract.CodeStaleGeneration)
		qt.Assert(subtest, goCalls, qt.Equals, 3)
	})
	t.Run("SDK is no longer discoverable", func(t *testing.T) {
		tools := filepath.Join(sdk, "pkg", "tool")
		qt.Assert(t, os.Remove(tools), qt.IsNil)
		t.Cleanup(func() { qt.Check(t, os.Mkdir(tools, 0o700), qt.IsNil) })
		goCalls = 0
		err := r.Revalidate(ctx, p, bound, "backend")
		qt.Assert(t, code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
		qt.Assert(t, goCalls, qt.Equals, 1)
	})
	t.Run("equal-stat executable bytes", func(t *testing.T) {
		info, err := os.Stat(program)
		qt.Assert(t, err, qt.IsNil)
		// #nosec G304 -- Only the fixture-owned tool copy is changed.
		file, err := os.OpenFile(program, os.O_WRONLY, 0)
		qt.Assert(t, err, qt.IsNil)
		_, writeErr := file.WriteAt([]byte{0, 0, 0, 0}, 0)
		qt.Assert(t, file.Close(), qt.IsNil)
		qt.Assert(t, writeErr, qt.IsNil)
		qt.Assert(t, os.Chtimes(program, info.ModTime(), info.ModTime()), qt.IsNil)
		goCalls = 0
		err = r.Revalidate(ctx, p, bound, "backend")
		qt.Assert(t, code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
		qt.Assert(t, goCalls, qt.Equals, 1)
	})
}

func BenchmarkRevalidateIndexedResolution(b *testing.B) {
	root := repository(b)
	p, r := registration(b, root), testResolver(b)
	p.Profiles["default"] = project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}
	bound, err := r.ResolveIndexed(b.Context(), p, root, "", "backend")
	if err != nil {
		b.Fatal(err)
	}
	if bound.evidence == nil {
		b.Skip("the benchmark uses a direct trimmed Go SDK")
	}
	plain := bound
	plain.evidence = nil
	for _, variant := range []struct {
		name    string
		context Context
	}{{"full-resolution", plain}, {"retained-evidence", bound}} {
		b.Run(variant.name, func(b *testing.B) {
			run := r.Run
			var calls int
			r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
				if arguments[0] == "env" || arguments[0] == "mod" {
					calls++
				}
				return run(ctx, executable, directory, environment, arguments)
			}
			defer func() { r.Run = run }()
			for b.Loop() {
				if err := r.Revalidate(b.Context(), p, variant.context, "backend"); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(calls)/float64(b.N), "go-cmds/op")
		})
	}
}

func testDirectSDK(t *testing.T, r *Resolver) (root, program string) {
	t.Helper()
	c := qt.New(t)
	selected, err := executablePath(r.goPath, r.baseEnvironment())
	c.Assert(err, qt.IsNil)
	if captureSDK(t.Context(), selected, selected, "") == nil {
		t.Skip("the test uses a direct trimmed Go SDK")
	}
	root = canonical(t, t.TempDir())
	program = filepath.Join(root, "bin", "go")
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	c.Assert(os.MkdirAll(filepath.Dir(program), 0o700), qt.IsNil)
	// #nosec G304 G703 -- Copy the selected test tool into a fixture-owned SDK.
	data, err := os.ReadFile(selected)
	c.Assert(err, qt.IsNil)
	// #nosec G306 G703 -- Write the executable only into the test-owned SDK directory.
	c.Assert(os.WriteFile(program, data, 0o700), qt.IsNil)
	c.Assert(os.MkdirAll(filepath.Join(root, "pkg", "tool"), 0o700), qt.IsNil)
	writeFixture(t, filepath.Join(root, "go.env"), "GOFLAGS=\n#"+strings.Repeat("x", len("-mod=readonly"))+"\n")
	return root, program
}

func rewriteEqualStat(t *testing.T, path, before, after string) {
	t.Helper()
	c := qt.New(t)
	c.Assert(len(before), qt.Equals, len(after))
	info, err := os.Stat(path)
	c.Assert(err, qt.IsNil)
	// #nosec G304 G703 -- All rewritten paths belong to this test's fixtures.
	data, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	c.Assert(strings.Count(string(data), before), qt.Equals, 1)
	// #nosec G703 -- Rewrite only the same fixture file.
	c.Assert(os.WriteFile(path, []byte(strings.Replace(string(data), before, after, 1)), info.Mode().Perm()), qt.IsNil)
	c.Assert(os.Chtimes(path, info.ModTime(), info.ModTime()), qt.IsNil)
}
