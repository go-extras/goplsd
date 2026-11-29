package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

func fixtureGo(t *testing.T, r *Resolver, root, gowork string, arguments ...string) ([]byte, error) {
	t.Helper()
	environment := r.baseEnvironment()
	if gowork != "" {
		environment["GOWORK"] = gowork
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// #nosec G204 -- The selected SDK runs fixture-only argv in an owned temporary module with offline environment policy.
	command := exec.CommandContext(ctx, r.goPath, arguments...)
	command.Dir, command.Env = root, environmentList(environment)
	return command.CombinedOutput()
}

func TestReplacementSelectionRejectsReadonlyGraphUpdates(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	parent := canonical(t, t.TempDir())
	root, dependency, transitive := filepath.Join(parent, "main"), filepath.Join(parent, "dependency"), filepath.Join(parent, "transitive")
	singleModule(t, root, "example.com/main")
	singleModule(t, dependency, "example.com/dep")
	singleModule(t, transitive, "example.com/transitive")
	writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/main\ngo 1.26.0\nrequire (\nexample.com/dep v1.0.0\nexample.com/transitive v1.0.0\n)\nreplace (\nexample.com/dep => ../dependency\nexample.com/transitive => ../transitive\n)\n")
	writeFixture(t, filepath.Join(dependency, "go.mod"), "module example.com/dep\ngo 1.26.0\nrequire example.com/transitive v1.1.0\n")
	r := testResolver(t)
	before, err := fileDigest(t.Context(), filepath.Join(root, "go.mod"), commandLimit)
	c.Assert(err, qt.IsNil)
	output, err := fixtureGo(t, r, root, "off", "list", "-m", "-json", "-mod=readonly", "all")
	c.Assert(err, qt.IsNotNil)
	c.Assert(string(output), qt.Contains, "updates to go.mod needed")
	output, err = fixtureGo(t, r, root, "off", "list", "-m", "-e", "-json", "-mod=readonly", "all")
	c.Assert(err, qt.IsNil, qt.Commentf("go list -e suppresses the command-level failure: %s", output))
	profiles := []struct {
		name    string
		profile project.Profile
	}{
		{name: "default"},
		{name: "build flag cannot suppress failure", profile: project.Profile{BuildFlags: []string{"-e"}}},
		{name: "GOFLAGS cannot suppress failure", profile: project.Profile{Env: map[string]string{"GOFLAGS": "-e"}}},
	}
	for _, test := range profiles {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			p := registration(t, root)
			p.Discovery = "none"
			p.Profiles["default"] = test.profile
			_, err := r.Resolve(t.Context(), p, "", "", "backend")
			c.Assert(code(t, err), qt.Equals, contract.CodeWorkspaceLoadFailed)
		})
	}
	after, err := fileDigest(t.Context(), filepath.Join(root, "go.mod"), commandLimit)
	c.Assert(err, qt.IsNil)
	c.Assert(after, qt.Equals, before)
}

func TestSymlinkedWorkspaceUsesEffectiveWorkspaceDirectory(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		relativeUse   bool
		vendorSymlink bool
	}{
		{name: "absolute use"},
		{name: "relative use and vendor alias", relativeUse: true, vendorSymlink: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			parent := canonical(t, t.TempDir())
			root, dependency := filepath.Join(parent, "main"), filepath.Join(parent, "dependency")
			singleModule(t, root, "example.com/main")
			singleModule(t, dependency, "example.com/dep")
			writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/main\ngo 1.26.0\nrequire example.com/dep v1.0.0\nreplace example.com/dep => ../dependency\n")
			writeFixture(t, filepath.Join(root, "main.go"), "package example\nimport dep \"example.com/dep\"\nvar Value = dep.Value\n")
			workspaceFile, workspaceAlias := filepath.Join(parent, "config", "go.work"), filepath.Join(root, "go.work")
			// Go keeps absolute use paths verbatim and compares them with the
			// native-separator cwd during ./... matching on Windows.
			use := strconv.Quote(root)
			if test.relativeUse {
				use = "."
			}
			writeFixture(t, workspaceFile, "go 1.26.0\nuse "+use+"\n")
			workspaceSymlink(t, workspaceFile, workspaceAlias)
			r := testResolver(t)
			output, err := fixtureGo(t, r, root, workspaceAlias, "work", "vendor")
			c.Assert(err, qt.IsNil, qt.Commentf("workspace vendor fixture: %s", output))
			vendorPath, vendorSource := filepath.Join(root, "vendor"), filepath.Join(root, "vendor")
			if test.vendorSymlink {
				vendorSource = filepath.Join(parent, "vendored")
				c.Assert(os.Rename(vendorPath, vendorSource), qt.IsNil)
				workspaceSymlink(t, vendorSource, vendorPath)
			}
			c.Assert(os.RemoveAll(dependency), qt.IsNil)
			output, err = fixtureGo(t, r, root, workspaceAlias, "list", "./...")
			c.Assert(err, qt.IsNil, qt.Commentf("Go uses vendor beside the effective go.work path: %s", output))
			p := registration(t, root)
			p.Discovery = "none"
			p.Profiles["default"] = project.Profile{GOWORK: workspaceAlias}
			resolved, err := r.Resolve(t.Context(), p, "", "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(resolved.WorkspaceFile, qt.Equals, workspaceFile)
			c.Assert(resolved.Profile.GOWORK, qt.Equals, workspaceAlias)
			c.Assert(resolved.Profile.ModuleMode, qt.Equals, "vendor")
			c.Assert(resolved.SourceRoots, qt.DeepEquals, uniquePaths([]string{root, vendorSource}))
			c.Assert(resolved.ConfigurationFiles, qt.Contains, vendorPath)
			c.Assert(resolved.ConfigurationFiles, qt.Contains, workspaceAlias+".sum")
			c.Assert(resolved.ConfigurationFiles, qt.Not(qt.Contains), filepath.Join(filepath.Dir(workspaceFile), "vendor"))
		})
	}
}

func TestAutomaticVendorModeMatchesSDKManifest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		workspace         bool
		workspaceManifest bool
		explicitMode      string
		wantMode          string
	}{
		{name: "workspace ignores module manifest", workspace: true, wantMode: "readonly"},
		{name: "module ignores workspace manifest", workspaceManifest: true, wantMode: "readonly"},
		{name: "workspace selects workspace manifest", workspace: true, workspaceManifest: true, wantMode: "vendor"},
		{name: "module selects module manifest", wantMode: "vendor"},
		{name: "explicit vendor overrides marker mismatch", workspace: true, explicitMode: "vendor", wantMode: "vendor"},
		{name: "explicit readonly overrides matching marker", workspace: true, workspaceManifest: true, explicitMode: "readonly", wantMode: "readonly"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			parent := canonical(t, t.TempDir())
			root, dependency := filepath.Join(parent, "main"), filepath.Join(parent, "dependency")
			singleModule(t, root, "example.com/main")
			singleModule(t, dependency, "example.com/dep")
			// A module-generated manifest retains this spelling; workspace
			// validation rebases with filepath.Rel. Keep both forms equal on
			// Windows so this fixture isolates the manifest's mode marker.
			replacement := strconv.Quote(filepath.Join("..", "dependency"))
			writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/main\ngo 1.26.0\nrequire example.com/dep v1.0.0\nreplace example.com/dep => "+replacement+"\n")
			writeFixture(t, filepath.Join(root, "main.go"), "package example\nimport dep \"example.com/dep\"\nvar Value = dep.Value\n")
			workspaceFile := filepath.Join(root, "go.work")
			writeFixture(t, workspaceFile, "go 1.26.0\nuse .\n")
			r := testResolver(t)
			generationWorkspace, arguments := "off", []string{"mod", "vendor"}
			if test.workspaceManifest {
				generationWorkspace, arguments = workspaceFile, []string{"work", "vendor"}
			}
			output, err := fixtureGo(t, r, root, generationWorkspace, arguments...)
			c.Assert(err, qt.IsNil, qt.Commentf("vendor fixture: %s", output))
			gowork := "off"
			if test.workspace {
				gowork = workspaceFile
			}
			flags := []string{}
			if test.explicitMode != "" {
				flags = append(flags, "-mod="+test.explicitMode)
			}
			arguments = append([]string{"list", "-f={{.Dir}}"}, flags...)
			arguments = append(arguments, "example.com/dep")
			output, err = fixtureGo(t, r, root, gowork, arguments...)
			c.Assert(err, qt.IsNil, qt.Commentf("SDK-selected package source: %s", output))
			wantSource := dependency
			if test.wantMode == "vendor" {
				wantSource = filepath.Join(root, "vendor", "example.com", "dep")
			}
			c.Assert(strings.TrimSpace(string(output)), qt.Equals, wantSource)
			p := registration(t, root)
			p.Discovery = "none"
			p.Profiles["default"] = project.Profile{GOWORK: gowork, BuildFlags: flags}
			resolved, err := r.Resolve(t.Context(), p, "", "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(resolved.Profile.ModuleMode, qt.Equals, test.wantMode)
			if test.wantMode == "vendor" {
				c.Assert(resolved.SourceRoots, qt.Contains, filepath.Join(root, "vendor"))
				c.Assert(resolved.SourceRoots, qt.Not(qt.Contains), dependency)
			} else {
				c.Assert(resolved.SourceRoots, qt.Contains, dependency)
				c.Assert(resolved.SourceRoots, qt.Not(qt.Contains), filepath.Join(root, "vendor"))
			}
		})
	}
}

func TestExplicitVendorModeAllowsAbsentVendorDirectory(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		workspace     bool
		hasDependency bool
	}{
		{name: "dependency-free module"},
		{name: "dependency-free workspace", workspace: true},
		{name: "SDK rejects unvendored dependency", hasDependency: true},
		{name: "SDK rejects unvendored workspace dependency", workspace: true, hasDependency: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			root := canonical(t, t.TempDir())
			singleModule(t, root, "example.com/main")
			if test.hasDependency {
				writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/main\ngo 1.26.0\nrequire example.com/dep v1.0.0\n")
				writeFixture(t, filepath.Join(root, "main.go"), "package example\nimport _ \"example.com/dep\"\n")
			}
			gowork := "off"
			if test.workspace {
				gowork = filepath.Join(root, "go.work")
				writeFixture(t, gowork, "go 1.26.0\nuse .\n")
			}
			r := testResolver(t)
			output, err := fixtureGo(t, r, root, gowork, "list", "-mod=vendor", "./...")
			if test.hasDependency {
				c.Assert(err, qt.IsNotNil)
				c.Assert(string(output), qt.Contains, "inconsistent vendoring")
			} else {
				c.Assert(err, qt.IsNil, qt.Commentf("dependency-free vendor mode: %s", output))
			}
			p := registration(t, root)
			p.Discovery = "none"
			p.Profiles["default"] = project.Profile{GOWORK: gowork, BuildFlags: []string{"-mod=vendor"}}
			resolved, err := r.Resolve(t.Context(), p, "", "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(resolved.Profile.ModuleMode, qt.Equals, "vendor")
			c.Assert(resolved.SourceRoots, qt.DeepEquals, []string{root})
			c.Assert(resolved.ConfigurationFiles, qt.Contains, filepath.Join(root, "vendor"))
			_, err = os.Stat(filepath.Join(root, "vendor"))
			c.Assert(err, qt.ErrorIs, os.ErrNotExist)
		})
	}
}

func workspaceSymlink(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skip("Windows symlink privilege is unavailable")
	}
	c := qt.New(t)
	c.Assert(err, qt.IsNil)
}
