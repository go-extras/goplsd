package workspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

func TestResolvedSDKIdentitySurvivesFreshnessWindow(t *testing.T) {
	r := testResolver(t)
	_, program := testDirectSDK(t, r)
	root := repository(t)
	p := registration(t, root)
	p.Profiles["default"] = project.Profile{Go: program, GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		now := time.Now()
		c.Assert(os.Chtimes(program, now, now), qt.IsNil)
		bound, err := r.ResolveIndexed(t.Context(), p, root, "", "backend")
		c.Assert(err, qt.IsNil)
		c.Assert(bound.evidence, qt.IsNotNil)
		c.Assert(bound.evidence.sdk.executableProof.digest, qt.Not(qt.Equals), "")

		time.Sleep(2 * time.Second)
		plain, err := r.Resolve(t.Context(), p, root, "", "backend")
		c.Assert(err, qt.IsNil)
		c.Assert(plain.Profile.GoDigest, qt.Equals, bound.Profile.GoDigest)
		c.Assert(plain.ID, qt.Equals, bound.ID)
	})
}

func TestBoundIndexedResolutionDefersBuildInputsButObservesTopology(t *testing.T) {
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
	c.Assert(goCalls, qt.Equals, 2)

	t.Run("equal-stat module bytes", func(t *testing.T) {
		c := qt.New(t)
		path := filepath.Join(root, "go.mod")
		rewriteEqualStat(t, path, "example.com/shared", "example.com/edited")
		t.Cleanup(func() { rewriteEqualStat(t, path, "example.com/edited", "example.com/shared") })
		goCalls = 0
		c.Assert(r.Revalidate(ctx, p, bound, "backend"), qt.IsNil)
		c.Assert(goCalls, qt.Equals, 0)
	})
	t.Run("equal-stat SDK defaults", func(t *testing.T) {
		c := qt.New(t)
		path := filepath.Join(sdk, "go.env")
		before := "GOFLAGS=\n#" + strings.Repeat("x", len("-mod=readonly"))
		after := "GOFLAGS=-mod=readonly\n#"
		rewriteEqualStat(t, path, before, after)
		t.Cleanup(func() { rewriteEqualStat(t, path, after, before) })
		goCalls = 0
		c.Assert(r.Revalidate(ctx, p, bound, "backend"), qt.IsNil)
		c.Assert(goCalls, qt.Equals, 0)
	})
	t.Run("vendor directory appears", func(t *testing.T) {
		c := qt.New(t)
		vendor := filepath.Join(root, "vendor")
		c.Assert(os.Mkdir(vendor, 0o700), qt.IsNil)
		t.Cleanup(func() { c.Check(os.Remove(vendor), qt.IsNil) })
		goCalls = 0
		c.Assert(r.Revalidate(ctx, p, bound, "backend"), qt.IsNil)
		c.Assert(goCalls, qt.Equals, 0)
	})
	t.Run("nested checkout appears", func(subtest *testing.T) {
		c := qt.New(subtest)
		child := filepath.Join(root, "nested")
		gitCommand(subtest, root, "worktree", "add", "--detach", child, "HEAD")
		subtest.Cleanup(func() { gitCommand(t, root, "worktree", "remove", child) })
		goCalls = 0
		err := r.Revalidate(ctx, p, bound, "backend")
		c.Assert(code(subtest, err), qt.Equals, contract.CodeStaleGeneration)
		c.Assert(goCalls, qt.Equals, 2)
	})
	t.Run("module becomes a repository of its own", func(subtest *testing.T) {
		c := qt.New(subtest)
		module := filepath.Join(root, "module")
		singleModule(t, module, "example.com/module")
		nested, err := r.ResolveIndexed(ctx, p, module, "", "backend")
		c.Assert(err, qt.IsNil)
		c.Assert(nested.evidence, qt.IsNotNil)
		c.Assert(nested.EditRoots, qt.DeepEquals, []string{root})
		goCalls = 0
		c.Assert(r.Revalidate(ctx, p, nested, "backend"), qt.IsNil)
		c.Assert(goCalls, qt.Equals, 0)
		gitCommand(subtest, module, "init", "-q")
		subtest.Cleanup(func() { c.Check(os.RemoveAll(module), qt.IsNil) })
		err = r.Revalidate(ctx, p, nested, "backend")
		c.Assert(code(subtest, err), qt.Equals, contract.CodeStaleGeneration)
	})
	t.Run("SDK is no longer discoverable", func(t *testing.T) {
		c := qt.New(t)
		tools := filepath.Join(sdk, "pkg", "tool")
		c.Assert(os.Remove(tools), qt.IsNil)
		t.Cleanup(func() { c.Check(os.Mkdir(tools, 0o700), qt.IsNil) })
		goCalls = 0
		c.Assert(r.Revalidate(ctx, p, bound, "backend"), qt.IsNil)
		c.Assert(goCalls, qt.Equals, 0)
	})
	t.Run("equal-stat executable bytes", func(t *testing.T) {
		c := qt.New(t)
		info, err := os.Stat(program)
		c.Assert(err, qt.IsNil)
		// #nosec G304 -- Only the fixture-owned tool copy is changed.
		file, err := os.OpenFile(program, os.O_WRONLY, 0)
		c.Assert(err, qt.IsNil)
		_, writeErr := file.WriteAt([]byte{0, 0, 0, 0}, 0)
		c.Assert(file.Close(), qt.IsNil)
		c.Assert(writeErr, qt.IsNil)
		c.Assert(os.Chtimes(program, info.ModTime(), info.ModTime()), qt.IsNil)
		goCalls = 0
		c.Assert(r.Revalidate(ctx, p, bound, "backend"), qt.IsNil)
		c.Assert(goCalls, qt.Equals, 0)
	})
}

func TestConfiguredDirectoryFiltersKeepIndexedBindingEvidence(t *testing.T) {
	c := qt.New(t)
	r := testResolver(t)
	_, program := testDirectSDK(t, r)
	root := repository(t)
	p := registration(t, root)
	p.DirectoryFilters = []string{"-", "+selected"}
	p.Profiles["default"] = project.Profile{Go: program, GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}
	bound, err := r.ResolveIndexed(t.Context(), p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(bound.evidence, qt.IsNotNil)
	c.Assert(string(bound.Profile.Settings["directoryFilters"]), qt.Equals, `["-","+selected"]`)
	c.Assert(bound.HasDirectGoSDK(), qt.IsTrue)

	var goCalls int
	run := r.Run
	r.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
		if args[0] == "env" {
			goCalls++
		}
		return run(ctx, exe, dir, env, args)
	}
	c.Assert(r.Revalidate(t.Context(), p, bound, "backend"), qt.IsNil)
	c.Assert(goCalls, qt.Equals, 0)

	p.DirectoryFilters = []string{"-", "+other"}
	err = r.Revalidate(t.Context(), p, bound, "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeStaleGeneration)
}

func TestDirectSDKDoesNotDependOnTargetOrWorkspace(t *testing.T) {
	c := qt.New(t)
	r := testResolver(t)
	_, program := testDirectSDK(t, r)
	root := repository(t)
	writeFixture(t, filepath.Join(root, "go.work"), "go 1.26.0\nuse .\n")
	p := registration(t, root)
	for name, test := range map[string]struct {
		profile  project.Profile
		direct   bool
		evidence bool
	}{
		"other target":         {project.Profile{GOOS: "windows", GOARCH: "arm64", CGO: "0", GOWORK: "off"}, true, true},
		"discovered workspace": {project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0"}, true, false},
		"cgo not disabled":     {project.Profile{GOOS: "linux", GOARCH: "amd64", GOWORK: "off"}, false, false},
	} {
		test.profile.Go = program
		p.Profiles["default"] = test.profile
		bound, err := r.ResolveIndexed(t.Context(), p, root, "", "backend")
		c.Assert(err, qt.IsNil, qt.Commentf("%s", name))
		c.Check(bound.HasDirectGoSDK(), qt.Equals, test.direct, qt.Commentf("%s", name))
		c.Check(bound.evidence != nil, qt.Equals, test.evidence, qt.Commentf("%s", name))
	}
}

// A module replaced by a directory of the same checkout is declared in files
// that the manager observes, so a bound build needs no new module listing.
func TestLocalReplacementKeepsIndexedBindingEvidence(t *testing.T) {
	c := qt.New(t)
	r := testResolver(t)
	_, program := testDirectSDK(t, r)
	root := repository(t)
	nested := filepath.Join(root, "nested")
	singleModule(t, nested, "example.com/nested")
	declare := func(target string) {
		t.Helper()
		writeFixture(t, filepath.Join(nested, "go.mod"), "module example.com/nested\n\ngo 1.26.0\n\n"+
			"require example.com/shared v0.0.0\n\nreplace example.com/shared => "+target+"\n")
	}
	p := registration(t, root)
	p.Profiles["default"] = project.Profile{Go: program, GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}
	var goCalls int
	run := r.Run
	r.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
		if exe == program {
			goCalls++
		}
		return run(ctx, exe, dir, env, args)
	}

	declare("../")
	bound, err := r.ResolveIndexed(t.Context(), p, nested, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(bound.SourceRoots, qt.Contains, root)
	c.Assert(bound.evidence, qt.IsNotNil)
	goCalls = 0
	c.Assert(r.Revalidate(t.Context(), p, bound, "backend"), qt.IsNil)
	c.Assert(goCalls, qt.Equals, 0)

	// A link can lead elsewhere later while every declaration stays the same.
	alias := filepath.Join(root, "linked")
	workspaceSymlink(t, root, alias)
	declare("../linked")
	linked, err := r.ResolveIndexed(t.Context(), p, nested, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(linked.SourceRoots, qt.Contains, root)
	c.Assert(linked.evidence, qt.IsNil)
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

func TestExplicitVendoredCheckoutKeepsIndexedBindingEvidence(t *testing.T) {
	c := qt.New(t)
	r := testResolver(t)
	_, program := testDirectSDK(t, r)
	root := repository(t)
	singleModule(t, filepath.Join(root, "submodule"), "example.com/submodule")
	work := filepath.Join(root, "go.work")
	writeFixture(t, work, "go 1.26.0\nuse (\n .\n ./submodule\n)\n")
	writeFixture(t, filepath.Join(root, "vendor", "modules.txt"), "")
	p := registration(t, root)
	p.Profiles["default"] = project.Profile{Go: program, GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: work,
		BuildFlags: []string{"-mod=vendor"}}
	bound, err := r.ResolveIndexed(t.Context(), p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(bound.evidence, qt.IsNotNil)
	c.Assert(bound.Modules, qt.HasLen, 2)
	c.Assert(bound.HasDirectGoSDK(), qt.IsTrue)

	var goCalls int
	run := r.Run
	r.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
		if exe == program {
			goCalls++
		}
		return run(ctx, exe, dir, env, args)
	}
	c.Assert(r.Revalidate(t.Context(), p, bound, "backend"), qt.IsNil)
	c.Assert(goCalls, qt.Equals, 0)

	// A workspace alias needs the ordinary resolver to check its loader path.
	alias := filepath.Join(root, "aliased.go.work")
	workspaceSymlink(t, work, alias)
	profile := p.Profiles["default"]
	profile.GOWORK = alias
	p.Profiles["default"] = profile
	got, err := r.ResolveIndexed(t.Context(), p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(got.evidence, qt.IsNil)
}

func testDirectSDK(t *testing.T, r *Resolver) (root, program string) {
	t.Helper()
	c := qt.New(t)
	selected, err := goExecutablePath(r.goPath, r.baseEnvironment())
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
	c.Assert(before, qt.HasLen, len(after))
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
