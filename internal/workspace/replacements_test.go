package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

func TestReplacementSelectionIgnoresUnselectedVersions(t *testing.T) {
	t.Parallel()
	for _, workspace := range []bool{false, true} {
		t.Run(map[bool]string{false: "module", true: "workspace"}[workspace], func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			parent := canonical(t, t.TempDir())
			root, dependency := filepath.Join(parent, "main"), filepath.Join(parent, "current")
			singleModule(t, root, "example.com/main")
			singleModule(t, dependency, "example.com/dep")
			writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/main\ngo 1.26.0\nrequire example.com/dep v1.1.0\nreplace (\nexample.com/dep v1.1.0 => ../current\nexample.com/dep v1.0.0 => ../old\n)\n")
			if workspace {
				writeFixture(t, filepath.Join(parent, "go.work"), "go 1.26.0\nuse ./main\n")
			}
			p := registration(t, root)
			p.Discovery = "none"
			r := testResolver(t)
			resolved, err := r.Resolve(t.Context(), p, "", "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(resolved.SourceRoots, qt.DeepEquals, uniquePaths([]string{root, dependency}))
			c.Assert(resolved.ConfigurationFiles, qt.Contains, filepath.Join(dependency, "go.mod"))
			c.Assert(os.RemoveAll(dependency), qt.IsNil)
			_, err = r.Resolve(t.Context(), p, "", "", "backend")
			c.Assert(code(t, err), qt.Equals, contract.CodeWorkspaceLoadFailed)
		})
	}
}

func TestVendorModeUsesVendoredSourcesAfterOriginalReplacementIsRemoved(t *testing.T) {
	t.Parallel()
	for _, workspace := range []bool{false, true} {
		t.Run(map[bool]string{false: "module", true: "workspace"}[workspace], func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			parent := canonical(t, t.TempDir())
			root, dependency := filepath.Join(parent, "main"), filepath.Join(parent, "dependency")
			singleModule(t, root, "example.com/main")
			singleModule(t, dependency, "example.com/dep")
			writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/main\ngo 1.26.0\nrequire example.com/dep v1.0.0\nreplace example.com/dep => ../dependency\n")
			writeFixture(t, filepath.Join(root, "main.go"), "package main\nimport dep \"example.com/dep\"\nvar Value = dep.Value\n")
			arguments, vendor := []string{"mod", "vendor"}, filepath.Join(root, "vendor")
			if workspace {
				writeFixture(t, filepath.Join(parent, "go.work"), "go 1.26.0\nuse ./main\n")
				arguments, vendor = []string{"work", "vendor"}, filepath.Join(parent, "vendor")
			}
			r := testResolver(t)
			// #nosec G204 -- This fixture deliberately generates vendor contents
			// only inside its owned synthetic repository using the selected SDK.
			command := exec.CommandContext(t.Context(), r.goPath, arguments...)
			command.Dir, command.Env = root, environmentList(r.baseEnvironment())
			output, err := command.CombinedOutput()
			c.Assert(err, qt.IsNil, qt.Commentf("vendor fixture: %s", output))
			c.Assert(os.RemoveAll(dependency), qt.IsNil)
			p := registration(t, root)
			p.Discovery = "none"
			resolved, err := r.Resolve(t.Context(), p, "", "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(resolved.Profile.ModuleMode, qt.Equals, "vendor")
			c.Assert(resolved.SourceRoots, qt.Contains, vendor)
			c.Assert(resolved.SourceRoots, qt.Not(qt.Contains), dependency)
			c.Assert(resolved.ConfigurationFiles, qt.Contains, vendor)
			p.Profiles["default"] = project.Profile{BuildFlags: []string{"-mod=readonly"}}
			_, err = r.Resolve(t.Context(), p, "", "", "backend")
			c.Assert(code(t, err), qt.Equals, contract.CodeWorkspaceLoadFailed)
		})
	}
}

func TestRepeatedDeclarationReadKeepsTheFirstProof(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/main")
	r := testResolver(t)
	build, err := r.resolveProfile(t.Context(), root, "default", "backend", project.Profile{}, false)
	c.Assert(err, qt.IsNil)
	path := filepath.Join(root, "go.mod")
	arguments := []string{"mod", "edit", "-json", path}
	var module moduleFile
	declarations := map[string]declarationProof{}
	c.Assert(r.declaration(t.Context(), build.profile, root, arguments, &module, declarations), qt.IsNil)
	first := declarations[path]
	// #nosec G304 -- path is the owned temporary module fixture.
	original, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	info, err := os.Stat(path)
	c.Assert(err, qt.IsNil)
	changed := strings.Replace(string(original), "example.com/main", "example.com/maim", 1)
	c.Assert(changed, qt.HasLen, len(original))
	writeFixture(t, path, changed)
	c.Assert(os.Chtimes(path, info.ModTime(), info.ModTime()), qt.IsNil)
	err = r.declaration(t.Context(), build.profile, root, arguments, &module, declarations)
	c.Assert(code(t, err), qt.Equals, contract.CodeNotReady)
	c.Assert(declarations[path].equal(first), qt.IsTrue)
	writeFixture(t, path, string(original))
	writeFixture(t, path, "module example.com/main\ngo 1.26.0\nreplace example.com/main => .\n")
	err = r.declaration(t.Context(), build.profile, root, arguments, &module, declarations)
	c.Assert(code(t, err), qt.Equals, contract.CodeNotReady)
	c.Assert(declarations[path].equal(first), qt.IsTrue)
}

func TestReplacementGraphIsRecheckedAfterDiscoveringItsDeclarations(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	parent := canonical(t, t.TempDir())
	root, dependency, transitive := filepath.Join(parent, "main"), filepath.Join(parent, "dependency"), filepath.Join(parent, "transitive")
	singleModule(t, root, "example.com/main")
	singleModule(t, dependency, "example.com/dep")
	singleModule(t, transitive, "example.com/transitive")
	writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/main\ngo 1.26.0\nrequire example.com/dep v1.0.0\nreplace (\nexample.com/dep => ../dependency\nexample.com/transitive => ../transitive\n)\n")
	p := registration(t, root)
	p.Discovery = "none"
	r := testResolver(t)
	runner := r.Run
	queries := 0
	r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		data, err := runner(ctx, executable, directory, environment, arguments)
		if err == nil && len(arguments) > 1 && arguments[0] == "list" && arguments[1] == "-m" {
			queries++
			if queries == 1 {
				writeFixture(t, filepath.Join(dependency, "go.mod"), "module example.com/dep\ngo 1.26.0\nrequire example.com/transitive v1.0.0\n")
			}
		}
		return data, err
	}
	_, err := r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeNotReady)
	c.Assert(queries, qt.Equals, 2)
}

func TestPersistedEditGrantRequiresAnUpdateAfterTargetSubstitution(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	parent := canonical(t, t.TempDir())
	root, granted, other := filepath.Join(parent, "main"), filepath.Join(parent, "granted"), filepath.Join(parent, "other")
	singleModule(t, root, "example.com/main")
	singleModule(t, granted, "example.com/dep")
	singleModule(t, other, "example.com/dep")
	writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/main\ngo 1.26.0\nrequire example.com/dep v1.0.0\nreplace example.com/dep => ../granted\n")
	registry, err := project.Open(filepath.Join(parent, "registry"))
	c.Assert(err, qt.IsNil)
	p, err := registry.Add(t.Context(), project.Config{Root: root, Discovery: "none", PermittedEditRoots: []string{granted}})
	c.Assert(err, qt.IsNil)
	c.Assert(os.Rename(granted, filepath.Join(parent, "former")), qt.IsNil)
	c.Assert(os.Symlink(other, granted), qt.IsNil)
	loaded, err := registry.Get(t.Context(), p.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(loaded.PermittedEditRoots, qt.DeepEquals, []string{granted})
	c.Assert(loaded.Revision, qt.Equals, p.Revision)
	r := testResolver(t)
	_, err = r.Resolve(t.Context(), loaded, "", "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodePermissionDenied)
	updated, err := registry.Update(t.Context(), p.ID, p.Revision, p.Config)
	c.Assert(err, qt.IsNil)
	c.Assert(updated.Revision, qt.Equals, p.Revision+1)
	c.Assert(updated.PermittedEditRoots, qt.DeepEquals, []string{other})
	resolved, err := r.Resolve(t.Context(), updated, "", "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(resolved.EditRoots, qt.Contains, other)
}
