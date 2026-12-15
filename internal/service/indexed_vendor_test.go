package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestIndexedMCPVendorSelection(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	files, err := os.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(files.Close(), qt.IsNil) })
	const caller = "package app\n\nimport \"example.test/dep\"\n\nfunc Call() int { return dep.Value() }\n"
	const source = "package dep\n\nfunc Value() int { return 7 }\n"
	const manifest = "# example.test/dep v1.2.3\n## explicit; go 1.26.11\nexample.test/dep\n"
	for name, content := range map[string]string{
		"go.mod":                           "module example.test/app\n\ngo 1.26.11\n\nrequire example.test/dep v1.2.3\n",
		"app.go":                           caller,
		"vendor/example.test/dep/value.go": source,
		"vendor/modules.txt":               manifest,
	} {
		c.Assert(files.MkdirAll(filepath.Dir(name), 0o700), qt.IsNil)
		c.Assert(files.WriteFile(name, []byte(content), 0o600), qt.IsNil)
	}
	s, _, runtimeDir := serveIndexedFixture(t, ctx)
	// Keep module selection independent of the test runner's build flags.
	automatic := project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", Env: map[string]string{"GOFLAGS": ""}}
	explicit := automatic
	explicit.Env = map[string]string{"GOFLAGS": "-mod=readonly"}
	explicit.BuildFlags = []string{"-mod=vendor"}
	filtered := explicit
	filtered.Settings = map[string]json.RawMessage{"directoryFilters": json.RawMessage(`["-vendor"]`)}
	registration := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", Profiles: map[string]project.Profile{
			"default": automatic, "vendor": explicit, "filtered-vendor": filtered,
		},
	}})
	c.Assert(registration.Error, qt.IsNil)
	args := indexedProbeArguments(t, root, differentialProbe{name: "vendored definition", file: "app.go", anchor: "dep.Value()", identifier: "Value"})
	for _, profile := range []string{"default", "vendor", "filtered-vendor"} {
		t.Run(profile, func(t *testing.T) {
			c := qt.New(t)
			client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Profile: profile, Indexed: true})
			defer closeClient()
			initial := callIndexedTool(t, ctx, client, indexDefinition, args)
			c.Assert(initial.Locations, qt.HasLen, 1)
			c.Assert(initial.Locations[0].URI, qt.Equals, watch.PathURI(filepath.Join(root, "vendor", "example.test", "dep", "value.go")))
			c.Assert(initial.Locations[0].Range.Start.Line, qt.Equals, 2)
			for _, tool := range []string{indexDefinition, indexReferences} {
				vendorArgs := map[string]any{"uri": initial.Locations[0].URI, "byteOffset": strings.Index(source, "Value")}
				result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: vendorArgs})
				c.Assert(err, qt.IsNil)
				assertIndexedSnapshotFailure(t, result, contract.CodeIndexQuery)
			}
		})
	}

	client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Profile: "vendor", Indexed: true})
	defer closeClient()
	moved := strings.Replace(source, "func Value", "// Vendored edit.\nfunc Value", 1)
	c.Assert(files.WriteFile("vendor/example.test/dep/value.go", []byte(moved), 0o600), qt.IsNil)
	updated := callIndexedTool(t, ctx, client, indexDefinition, args)
	c.Assert(updated.Locations, qt.HasLen, 1)
	c.Assert(updated.Locations[0].Range.Start.Line, qt.Equals, 3)

	inconsistent := strings.Replace(manifest, "v1.2.3", "v1.2.4", 1)
	c.Assert(files.WriteFile("vendor/modules.txt", []byte(inconsistent), 0o600), qt.IsNil)
	wire, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: args})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, wire, contract.CodeWorkspaceLoadFailed)
	got, err := files.ReadFile("vendor/modules.txt")
	c.Assert(err, qt.IsNil)
	c.Assert(string(got), qt.Equals, inconsistent)

	c.Assert(files.Remove("vendor/modules.txt"), qt.IsNil)
	_, err = s.AttachInitialization(ctx, bridge.Selection{Root: root, Profile: "vendor", Indexed: true}, "missing-vendor-manifest")
	refused, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue, qt.Commentf("attachment: %v", err))
	c.Assert(refused.Data().Code, qt.Equals, contract.CodeWorkspaceLoadFailed)
	_, err = files.Stat("vendor/modules.txt")
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
}

func TestIndexedMCPVendoredReplacementWithoutOriginal(t *testing.T) {
	for _, mode := range []string{"module", "workspace"} {
		t.Run(mode, func(t *testing.T) {
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			t.Cleanup(cancel)
			parent, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			root := filepath.Join(parent, "checkout")
			const module = "module example.test/app\n\ngo 1.26.11\n\nrequire example.test/dep v1.2.3\n\nreplace example.test/dep => ../removed\n"
			const caller = "package app\nimport \"example.test/dep\"\nvar Used = dep.Value()\n"
			vendor := filepath.Join(root, "vendor")
			declaration := filepath.Join(vendor, "example.test", "dep", "value.go")
			manifest := "# example.test/dep v1.2.3 => ../removed\n## explicit; go 1.26.11\nexample.test/dep\n# example.test/dep => ../removed\n"
			fixture := map[string]string{
				declaration: "package dep\nfunc Value() int { return 7 }\n",
			}
			moduleDir, work := root, "off"
			if mode == "workspace" {
				work = filepath.Join(root, "go.work")
				moduleDir = filepath.Join(root, "app")
				fixture[work] = "go 1.26.11\nuse ./app\n"
				manifest = "## workspace\n" + strings.ReplaceAll(manifest, "=> ../removed", "=> ./removed")
			}
			fixture[filepath.Join(moduleDir, "go.mod")] = module
			fixture[filepath.Join(moduleDir, "app.go")] = caller
			fixture[filepath.Join(vendor, "modules.txt")] = manifest
			for path, content := range fixture {
				c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
				c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
			}
			s, _, runtimeDir := serveIndexedFixture(t, ctx)
			registered := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
				Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {
					GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: work, BuildFlags: []string{"-mod=vendor"},
				}},
			}})
			c.Assert(registered.Error, qt.IsNil)
			client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
			defer closeClient()
			args := indexedProbeArguments(t, moduleDir, differentialProbe{name: "vendored replacement", file: "app.go", anchor: "dep.Value()", identifier: "Value"})
			definition := callIndexedTool(t, ctx, client, indexDefinition, args)
			c.Assert(definition.Locations, qt.HasLen, 1)
			c.Assert(definition.Locations[0].URI, qt.Equals, watch.PathURI(declaration))
		})
	}
}

// Profiles may pass registry validation for native gopls while still selecting
// settings that the saved-file index cannot honor.
func TestIndexedMCPRejectsUnknownOrInvalidSettings(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/settings\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "value.go"), []byte("package settings\nconst Value = 1\n"), 0o600), qt.IsNil)
	tests := []struct {
		name, setting, value string
	}{
		{name: "unknown", setting: "standaloneTags", value: `["custom"]`},
		{name: "negative-delay", setting: "diagnosticsDelay", value: `"-1s"`},
		{name: "invalid-progress", setting: "verboseWorkDoneProgress", value: `null`},
	}
	profiles := make(map[string]project.Profile, len(tests))
	for _, test := range tests {
		profiles[test.name] = project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off",
			Settings: map[string]json.RawMessage{test.setting: json.RawMessage(test.value)}}
	}
	s, factory, _ := serveIndexedFixture(t, ctx)
	registered := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", DefaultProfile: "unknown", Profiles: profiles,
	}})
	c.Assert(registered.Error, qt.IsNil)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			_, err := s.AttachInitialization(ctx, bridge.Selection{Root: root, Profile: test.name, Indexed: true}, test.name)
			refused, ok := errors.AsType[*contract.Error](err)
			c.Assert(ok, qt.IsTrue, qt.Commentf("attachment: %v", err))
			c.Assert(refused.Data().Code, qt.Equals, contract.CodeIndexProfile)
			c.Assert(refused.Error(), qt.Contains, test.setting)
		})
	}
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

func TestIndexedMCPSymlinkedVendor(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	root, vendor := filepath.Join(base, "checkout"), filepath.Join(base, "vendored")
	const caller = "package app\nimport \"example.test/dep\"\nvar Used = dep.Value()\n"
	dependency := filepath.Join(vendor, "example.test", "dep", "value.go")
	for path, content := range map[string]string{
		filepath.Join(root, "go.mod"):        "module example.test/app\n\ngo 1.26.11\nrequire example.test/dep v1.2.3\n",
		filepath.Join(root, "app.go"):        caller,
		filepath.Join(vendor, "modules.txt"): "# example.test/dep v1.2.3\n## explicit; go 1.26.11\nexample.test/dep\n",
		dependency:                           "package dep\nfunc Value() int { return 7 }\n",
	} {
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
	err = os.Symlink(vendor, filepath.Join(root, "vendor"))
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skip("symbolic links require Windows developer mode or SeCreateSymbolicLinkPrivilege")
	}
	c.Assert(err, qt.IsNil)
	s, _, runtimeDir := serveIndexedFixture(t, ctx)
	registered := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {
			GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", BuildFlags: []string{"-mod=vendor"},
		}},
	}})
	c.Assert(registered.Error, qt.IsNil)
	client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	defer closeClient()
	args := indexedProbeArguments(t, root, differentialProbe{name: "vendored alias", file: "app.go", anchor: "dep.Value()", identifier: "Value"})
	definition := callIndexedTool(t, ctx, client, indexDefinition, args)
	c.Assert(definition.Locations, qt.HasLen, 1)
	c.Assert(definition.Locations[0].URI, qt.Equals, watch.PathURI(dependency))
	for _, tool := range []string{indexDefinition, indexReferences} {
		vendorArgs := map[string]any{"uri": definition.Locations[0].URI, "byteOffset": len("package dep\nfunc ")}
		result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: vendorArgs})
		c.Assert(err, qt.IsNil)
		assertIndexedSnapshotFailure(t, result, contract.CodeIndexQuery)
	}
	c.Assert(os.WriteFile(dependency, []byte("package dep\n// External save.\nfunc Value() int { return 7 }\n"), 0o600), qt.IsNil)
	definition = callIndexedTool(t, ctx, client, indexDefinition, args)
	c.Assert(definition.Locations, qt.HasLen, 1)
	c.Assert(definition.Locations[0].Range.Start.Line, qt.Equals, 2)

	// Changing the vendor alias must not return a declaration from the
	// previously selected physical tree. A new connection selects the new root.
	alternate := filepath.Join(base, "alternate")
	alternateSource := filepath.Join(alternate, "example.test", "dep", "value.go")
	c.Assert(os.MkdirAll(filepath.Dir(alternateSource), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(alternate, "modules.txt"), []byte("# example.test/dep v1.2.3\n## explicit; go 1.26.11\nexample.test/dep\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(alternateSource, []byte("package dep\nfunc Value() int { return 11 }\n"), 0o600), qt.IsNil)
	alias := filepath.Join(root, "vendor")
	c.Assert(os.Remove(alias), qt.IsNil)
	c.Assert(os.Symlink(alternate, alias), qt.IsNil)
	stale, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: args})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, stale, contract.CodeStaleGeneration)
	rebound, closeRebound := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	defer closeRebound()
	definition = callIndexedTool(t, ctx, rebound, indexDefinition, args)
	c.Assert(definition.Locations, qt.HasLen, 1)
	c.Assert(definition.Locations[0].URI, qt.Equals, watch.PathURI(alternateSource))
}

func TestNativeIndexedVendorMatchesNative(t *testing.T) {
	for _, workspace := range []struct {
		name    string
		modules int
	}{
		{name: "single-module", modules: 1},
		{name: "go-work", modules: 2},
	} {
		t.Run(workspace.name, func(t *testing.T) {
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			t.Cleanup(cancel)
			profile := project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", BuildFlags: []string{"-mod=vendor"},
				Settings: map[string]json.RawMessage{
					"directoryFilters":        json.RawMessage(`["-excluded"]`),
					"fileWatcher":             json.RawMessage(`"off"`),
					"diagnosticsDelay":        json.RawMessage(`"10ms"`),
					"verboseWorkDoneProgress": json.RawMessage(`true`),
				}}
			if workspace.modules > 1 {
				profile.GOWORK = ""
			}
			profiles := map[string]project.Profile{"default": profile}
			limits := manager.DefaultOptions()
			limits.PollInterval = time.Hour
			fixture := newEditorFixtureWithProfiles(t, ctx, limits, profiles)
			root, err := filepath.EvalSymlinks(fixture.root)
			c.Assert(err, qt.IsNil)
			const vendored = "vendor/example.test/dep/value.go"
			const source = `package dep

func Value() int { return 7 }
type Record struct{ Field int }
func (Record) Read() int { return 7 }
`
			const caller = `package fixture
import "example.test/dep"
var Call = dep.Value()
type Reader interface{ Read() int }
func readInterface(r Reader) int { return r.Read() }
func readRecord(record dep.Record) int { return record.Read() + record.Field }
`
			files := map[string]string{
				"go.mod":             "module example.com/editorfixture\n\ngo 1.26.11\nrequire example.test/dep v1.2.3\n",
				"use.go":             caller,
				"excluded/use.go":    strings.Replace(caller, "package fixture", "package excluded", 1),
				vendored:             source,
				"vendor/modules.txt": "# example.test/dep v1.2.3\n## explicit; go 1.26.11\nexample.test/dep\n",
			}
			if workspace.modules > 1 {
				files["go.work"] = "go 1.26.11\n\nuse (\n\t.\n\t./second\n)\n"
				files["second/go.mod"] = "module example.test/second\n\ngo 1.26.11\n"
				files["second/member.go"] = "package second\nconst Member = 1\n"
				files["vendor/modules.txt"] = "## workspace\n" + files["vendor/modules.txt"]
			}
			for name, data := range files {
				path := filepath.Join(root, filepath.FromSlash(name))
				c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
				c.Assert(os.WriteFile(path, []byte(data), 0o600), qt.IsNil)
			}
			gitRun(t, ctx, root, "init", "-q")
			gitRun(t, ctx, root, "add", ".")
			gitRun(t, ctx, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "vendor fixture")
			siblingBase, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			sibling := filepath.Join(siblingBase, "sibling")
			gitRun(t, ctx, root, "worktree", "add", "-q", "--detach", sibling)
			// Write the sibling variation from the fixture text to preserve line endings.
			changed := strings.Replace(source, "func Value", "// Sibling change.\nfunc Value", 1)
			c.Assert(os.WriteFile(filepath.Join(sibling, filepath.FromSlash(vendored)), []byte(changed), 0o600), qt.IsNil)
			registered := fixture.s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
				Root: sibling, Discovery: "none", Profiles: profiles,
			}})
			c.Assert(registered.Error, qt.IsNil)
			primary, closePrimary := selectedNativeClient(t, ctx, fixture.runtimeDir, bridge.Selection{Root: root, Indexed: true})
			defer closePrimary()
			other, closeOther := selectedNativeClient(t, ctx, fixture.runtimeDir, bridge.Selection{Root: sibling, Indexed: true})
			defer closeOther()
			probes := []differentialProbe{
				{name: "vendored function", file: "use.go", anchor: "dep.Value()", identifier: "Value"},
				{name: "vendored field", file: "use.go", anchor: "record.Field", identifier: "Field"},
				{name: "vendored method", file: "use.go", anchor: "record.Read()", identifier: "Read"},
			}
			compare := func(client *mcp.ClientSession, checkout string, line int) {
				indexed := make(map[string][][]indexLocation, len(probes))
				for offset, probe := range probes {
					args := indexedProbeArguments(t, checkout, probe)
					definition := callIndexedToolInModules(t, ctx, client, indexDefinition, args, workspace.modules).Locations
					references := callIndexedToolInModules(t, ctx, client, indexReferences, args, workspace.modules).Locations
					c.Assert(definition, qt.HasLen, 1)
					c.Assert(definition[0].URI, qt.Equals, watch.PathURI(filepath.Join(checkout, filepath.FromSlash(vendored))))
					c.Assert(definition[0].Range.Start.Line, qt.Equals, line+offset)
					indexed[probe.name] = [][]indexLocation{definition, references}
				}
				compareIndexedResultsWithNative(t, ctx, fixture, checkout, probes, indexed, "use.go")
			}
			compare(primary, root, 2)
			compare(other, sibling, 3)
			moved := strings.Replace(source, "func Value", "// A saved edit.\n// Move the declaration.\nfunc Value", 1)
			c.Assert(os.WriteFile(filepath.Join(root, filepath.FromSlash(vendored)), []byte(moved), 0o600), qt.IsNil)
			compare(primary, root, 4)
			compare(other, sibling, 3)
		})
	}
}
