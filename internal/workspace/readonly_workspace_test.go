package workspace

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

const readOnlyNestedModule = "module example.com/nested\n\ngo 1.26.0\n\n" +
	"require (\n\texample.com/extra v0.0.0\n\texample.com/shared v0.0.0\n)\n\n" +
	"replace (\n\texample.com/extra => ../extra\n\texample.com/shared => ../\n)\n"

// readOnlyWorkspaceFixture is a committed go.work over the root module and a
// nested module, without vendor. The nested module replaces the root module,
// which go.work also uses, and a sibling directory that only the replacement
// selects. The profile pins read-only module mode and filters directories.
type readOnlyWorkspaceFixture struct {
	r       *Resolver
	p       project.Project
	root    string
	program string
	goCalls int
}

func newReadOnlyWorkspace(t *testing.T) *readOnlyWorkspaceFixture {
	t.Helper()
	f := &readOnlyWorkspaceFixture{r: testResolver(t)}
	_, f.program = testDirectSDK(t, f.r)
	f.root = repository(t)
	writeFixture(t, filepath.Join(f.root, "nested", "go.mod"), readOnlyNestedModule)
	writeFixture(t, filepath.Join(f.root, "nested", "main.go"), "package nested\n")
	singleModule(t, filepath.Join(f.root, "extra"), "example.com/extra")
	writeFixture(t, filepath.Join(f.root, "go.work"), "go 1.26.0\n\nuse (\n\t.\n\t./nested\n)\n")
	f.p = registration(t, f.root)
	f.p.Profiles["default"] = project.Profile{Go: f.program, GOOS: "linux", GOARCH: "amd64", CGO: "0",
		BuildFlags: []string{"-mod=readonly"},
		Settings:   map[string]json.RawMessage{"directoryFilters": json.RawMessage(`["-ignored"]`)}}
	run := f.r.Run
	f.r.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
		if exe == f.program {
			f.goCalls++
		}
		return run(ctx, exe, dir, env, args)
	}
	return f
}

func (f *readOnlyWorkspaceFixture) path(relative string) string {
	return filepath.Join(f.root, filepath.FromSlash(relative))
}

func (f *readOnlyWorkspaceFixture) resolve(t *testing.T) Context {
	t.Helper()
	c := qt.New(t)
	resolved, err := f.r.ResolveIndexed(t.Context(), f.p, f.root, "", "backend")
	c.Assert(err, qt.IsNil)
	return resolved
}

// declaration reports whether the service hands path to the manager as a
// build declaration, whose changed digest stales the binding.
func declaration(resolved Context, path string) bool {
	return slices.Contains(resolved.ConfigurationFiles, path) &&
		(path == resolved.WorkspaceFile || filepath.Base(path) == "go.mod")
}

func TestReadOnlyWorkspaceKeepsIndexedBindingEvidence(t *testing.T) {
	c := qt.New(t)
	f := newReadOnlyWorkspace(t)
	bound := f.resolve(t)
	c.Assert(bound.evidence, qt.IsNotNil)
	c.Assert(bound.WorkspaceFile, qt.Equals, f.path("go.work"))
	c.Assert(bound.Modules, qt.HasLen, 2)
	c.Assert(bound.SourceRoots, qt.Contains, f.path("extra"))
	c.Assert(bound.ExternalRoots, qt.HasLen, 0)
	for _, path := range []string{"go.work", "go.mod", "nested/go.mod", "extra/go.mod"} {
		c.Assert(declaration(bound, f.path(path)), qt.IsTrue, qt.Commentf("%s", path))
	}
	for _, path := range []string{"go.work.sum", "go.sum", "nested/go.sum", "extra/go.sum"} {
		c.Assert(bound.ConfigurationFiles, qt.Contains, f.path(path))
	}

	f.goCalls = 0
	c.Assert(f.r.Revalidate(t.Context(), f.p, bound, "backend"), qt.IsNil)
	c.Assert(f.goCalls, qt.Equals, 0)
	plain, err := f.r.Resolve(t.Context(), f.p, f.root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(plain.ID, qt.Equals, bound.ID)
}

// Every input that can change the selected modules is a declaration the
// manager observes, so the retained binding never outlives a changed graph.
// A checksum file cannot change the selection and is observed configuration.
func TestReadOnlyWorkspaceSelectionChangesOnlyThroughTrackedInputs(t *testing.T) {
	for _, test := range []struct {
		name    string
		changed string
		prepare func(t *testing.T, f *readOnlyWorkspaceFixture)
		mutate  func(t *testing.T, f *readOnlyWorkspaceFixture)
		same    bool
		// graph marks a change that must also change the selected modules
		// or their directories, so the row cannot pass vacuously.
		graph bool
	}{
		{name: "new go.work.sum", changed: "go.work.sum", same: true, mutate: func(t *testing.T, f *readOnlyWorkspaceFixture) {
			writeFixture(t, f.path("go.work.sum"), "example.com/unused v1.0.0/go.mod h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n")
		}},
		{name: "modified go.work.sum", changed: "go.work.sum", same: true, prepare: func(t *testing.T, f *readOnlyWorkspaceFixture) {
			writeFixture(t, f.path("go.work.sum"), "example.com/unused v1.0.0/go.mod h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n")
		}, mutate: func(t *testing.T, f *readOnlyWorkspaceFixture) {
			writeFixture(t, f.path("go.work.sum"), "example.com/unused v1.0.0/go.mod h1:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB=\n")
		}},
		// The explicit read-only mode ignores vendor, so a new tree is
		// observed configuration that selects nothing.
		{name: "vendor directory appears", changed: "vendor", same: true, mutate: func(t *testing.T, f *readOnlyWorkspaceFixture) {
			writeFixture(t, f.path("vendor/modules.txt"), "")
		}},
		// While the root's own go.work exists, Go never reads an ancestor's.
		// Removing it is a changed declaration, and the ancestor's selection
		// then applies to a new binding.
		{name: "own go.work removed under an ancestor workspace", changed: "go.work", graph: true,
			prepare: func(t *testing.T, f *readOnlyWorkspaceFixture) {
				base := filepath.Base(f.root)
				writeFixture(t, filepath.Join(filepath.Dir(f.root), "go.work"), "go 1.26.0\n\nuse (\n\t./"+base+
					"\n\t./"+base+"/extra\n\t./"+base+"/nested\n)\n")
			}, mutate: func(t *testing.T, f *readOnlyWorkspaceFixture) {
				c := qt.New(t)
				c.Assert(os.Remove(f.path("go.work")), qt.IsNil)
			}},
		{name: "workspace uses another module", changed: "go.work", graph: true, mutate: func(t *testing.T, f *readOnlyWorkspaceFixture) {
			writeFixture(t, f.path("go.work"), "go 1.26.0\n\nuse (\n\t.\n\t./extra\n\t./nested\n)\n")
		}},
		{name: "module drops a requirement", changed: "nested/go.mod", graph: true, mutate: func(t *testing.T, f *readOnlyWorkspaceFixture) {
			writeFixture(t, f.path("nested/go.mod"), "module example.com/nested\n\ngo 1.26.0\n\n"+
				"require example.com/shared v0.0.0\n\nreplace example.com/shared => ../\n")
		}},
		{name: "replacement moves to another directory", changed: "nested/go.mod", graph: true, mutate: func(t *testing.T, f *readOnlyWorkspaceFixture) {
			singleModule(t, f.path("other"), "example.com/extra")
			writeFixture(t, f.path("nested/go.mod"), readOnlyNestedModule[:len(readOnlyNestedModule)-len("replace (\n\texample.com/extra => ../extra\n\texample.com/shared => ../\n)\n")]+
				"replace (\n\texample.com/extra => ../other\n\texample.com/shared => ../\n)\n")
		}},
		{name: "workspace replaces the module", changed: "go.work", graph: true, mutate: func(t *testing.T, f *readOnlyWorkspaceFixture) {
			singleModule(t, f.path("other"), "example.com/extra")
			writeFixture(t, f.path("go.work"), "go 1.26.0\n\nuse (\n\t.\n\t./nested\n)\n\nreplace example.com/extra => ./other\n")
		}},
		// Go ignores replacements in a dependency's go.mod, but its
		// requirements join the graph, so they are a declaration too.
		{name: "selected replacement declares a requirement", changed: "extra/go.mod", mutate: func(t *testing.T, f *readOnlyWorkspaceFixture) {
			writeFixture(t, f.path("extra/go.mod"), "module example.com/extra\n\ngo 1.26.0\n\nrequire example.com/shared v0.0.0\n")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			f := newReadOnlyWorkspace(t)
			if test.prepare != nil {
				test.prepare(t, f)
			}
			bound := f.resolve(t)
			c.Assert(bound.evidence, qt.IsNotNil)
			c.Assert(bound.WorkspaceFile, qt.Equals, f.path("go.work"))
			changed := f.path(test.changed)
			c.Assert(bound.ConfigurationFiles, qt.Contains, changed)
			test.mutate(t, f)
			after := f.resolve(t)
			if test.same {
				c.Assert(declaration(bound, changed), qt.IsFalse)
				c.Assert(after.ID, qt.Equals, bound.ID)
				c.Assert(after.Modules, qt.DeepEquals, bound.Modules)
				c.Assert(after.SourceRoots, qt.DeepEquals, bound.SourceRoots)
				c.Assert(after.Profile.ModuleMode, qt.Equals, "readonly")
				c.Assert(after.evidence, qt.IsNotNil)
				return
			}
			c.Assert(declaration(bound, changed), qt.IsTrue)
			c.Assert(after.ID, qt.Not(qt.Equals), bound.ID)
			if test.graph {
				same := slices.Equal(after.Modules, bound.Modules) && slices.Equal(after.SourceRoots, bound.SourceRoots)
				c.Assert(same, qt.IsFalse, qt.Commentf("the selection did not change"))
			}
		})
	}
}

// Without proof that every selection input is observed, the ordinary
// resolver runs on each check.
func TestReadOnlyWorkspaceFallsBackToResolution(t *testing.T) {
	outside := canonical(t, t.TempDir())
	singleModule(t, filepath.Join(outside, "extra"), "example.com/extra")
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, f *readOnlyWorkspaceFixture) (root string)
	}{
		{name: "automatic module mode", setup: func(t *testing.T, f *readOnlyWorkspaceFixture) string {
			profile := f.p.Profiles["default"]
			profile.BuildFlags = nil
			f.p.Profiles["default"] = profile
			return f.root
		}},
		{name: "other profile settings", setup: func(t *testing.T, f *readOnlyWorkspaceFixture) string {
			profile := f.p.Profiles["default"]
			profile.Settings = map[string]json.RawMessage{"directoryFilters": json.RawMessage(`["-ignored"]`), "staticcheck": json.RawMessage(`true`)}
			f.p.Profiles["default"] = profile
			return f.root
		}},
		{name: "additional GOFLAGS", setup: func(t *testing.T, f *readOnlyWorkspaceFixture) string {
			profile := f.p.Profiles["default"]
			profile.Env = map[string]string{"GOFLAGS": "-mod=readonly -trimpath"}
			f.p.Profiles["default"] = profile
			return f.root
		}},
		{name: "ancestor workspace", setup: func(t *testing.T, f *readOnlyWorkspaceFixture) string {
			return f.path("nested")
		}},
		// A link at the root's go.work could later lead elsewhere.
		{name: "go.work is a link", setup: func(t *testing.T, f *readOnlyWorkspaceFixture) string {
			c := qt.New(t)
			c.Assert(os.Rename(f.path("go.work"), f.path("real.go.work")), qt.IsNil)
			workspaceSymlink(t, f.path("real.go.work"), f.path("go.work"))
			return f.root
		}},
		{name: "aliased workspace file", setup: func(t *testing.T, f *readOnlyWorkspaceFixture) string {
			alias := f.path("aliased.go.work")
			workspaceSymlink(t, f.path("go.work"), alias)
			profile := f.p.Profiles["default"]
			profile.GOWORK = alias
			f.p.Profiles["default"] = profile
			return f.root
		}},
		{name: "use through a link", setup: func(t *testing.T, f *readOnlyWorkspaceFixture) string {
			workspaceSymlink(t, f.path("nested"), f.path("linked"))
			writeFixture(t, f.path("go.work"), "go 1.26.0\n\nuse (\n\t.\n\t./linked\n)\n")
			return f.root
		}},
		{name: "workspace replacement through a link", setup: func(t *testing.T, f *readOnlyWorkspaceFixture) string {
			workspaceSymlink(t, f.path("extra"), f.path("linked"))
			writeFixture(t, f.path("go.work"), "go 1.26.0\n\nuse (\n\t.\n\t./nested\n)\n\nreplace example.com/extra => ./linked\n")
			return f.root
		}},
		{name: "module replacement through a link", setup: func(t *testing.T, f *readOnlyWorkspaceFixture) string {
			workspaceSymlink(t, f.path("extra"), f.path("linked"))
			writeFixture(t, f.path("nested/go.mod"), readOnlyNestedModule[:len(readOnlyNestedModule)-len("replace (\n\texample.com/extra => ../extra\n\texample.com/shared => ../\n)\n")]+
				"replace (\n\texample.com/extra => ../linked\n\texample.com/shared => ../\n)\n")
			return f.root
		}},
		{name: "replacement outside the checkout", setup: func(t *testing.T, f *readOnlyWorkspaceFixture) string {
			writeFixture(t, f.path("go.work"), "go 1.26.0\n\nuse (\n\t.\n\t./nested\n)\n\nreplace example.com/extra => "+
				filepath.ToSlash(filepath.Join(outside, "extra"))+"\n")
			return f.root
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			f := newReadOnlyWorkspace(t)
			root := test.setup(t, f)
			resolved, err := f.r.ResolveIndexed(t.Context(), f.p, root, "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(resolved.evidence, qt.IsNil)
		})
	}
}

// A changed registration or checkout topology leaves the retained proof and
// runs the ordinary resolver, which rejects the old binding.
func TestReadOnlyWorkspaceRechecksRegistrationAndCheckout(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(t *testing.T, f *readOnlyWorkspaceFixture) project.Project
	}{
		{name: "directory filters change", change: func(t *testing.T, f *readOnlyWorkspaceFixture) project.Project {
			changed := f.p
			changed.Profiles = maps.Clone(f.p.Profiles)
			profile := changed.Profiles["default"]
			profile.Settings = map[string]json.RawMessage{"directoryFilters": json.RawMessage(`["-other"]`)}
			changed.Profiles["default"] = profile
			return changed
		}},
		{name: "nested checkout appears", change: func(t *testing.T, f *readOnlyWorkspaceFixture) project.Project {
			// The worktree and its metadata stay inside the fixture's
			// temporary directory.
			gitCommand(t, f.root, "worktree", "add", "--detach", f.path("child"), "HEAD")
			return f.p
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			f := newReadOnlyWorkspace(t)
			bound := f.resolve(t)
			c.Assert(bound.evidence, qt.IsNotNil)
			p := test.change(t, f)
			f.goCalls = 0
			err := f.r.Revalidate(t.Context(), p, bound, "backend")
			c.Assert(code(t, err), qt.Equals, contract.CodeStaleGeneration)
			c.Assert(f.goCalls > 0, qt.IsTrue)
		})
	}
}

func TestReadOnlyWorkspaceRejectsRetargetedCheckoutRoot(t *testing.T) {
	c := qt.New(t)
	f := newReadOnlyWorkspace(t)
	bound := f.resolve(t)
	c.Assert(bound.evidence, qt.IsNotNil)
	moved := filepath.Join(canonical(t, t.TempDir()), "moved")
	c.Assert(os.Rename(f.root, moved), qt.IsNil)
	workspaceSymlink(t, moved, f.root)
	c.Assert(f.r.Revalidate(t.Context(), f.p, bound, "backend"), qt.IsNotNil)
}
