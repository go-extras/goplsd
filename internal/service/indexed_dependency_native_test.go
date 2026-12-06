package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testmodule"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestNativeIndexedDependencyDefinitions(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	cache, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	profiles := map[string]project.Profile{"default": {
		GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", Env: map[string]string{"GOMODCACHE": cache},
	}}
	fixture := newEditorFixtureWithProfiles(t, ctx, manager.DefaultOptions(), profiles)
	root, err := filepath.EvalSymlinks(fixture.root)
	c.Assert(err, qt.IsNil)
	local, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	const localModule = "example.test/replacement"
	configuration := fmt.Sprintf("module example.com/editorfixture\n\ngo 1.26.11\n\n"+
		"require (\nexample.test/dependency %s\n%s v0.0.0\n)\n\nreplace %s => %q\n",
		testmodule.Version, localModule, localModule, filepath.ToSlash(local))
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte(configuration), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(local, "go.mod"), []byte("module "+localModule+"\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	localFile := filepath.Join(local, "replacement.go")
	const localSource = "package replacement\n\n//line other.go:200\nvar Marker = 3\nfunc PrivateUse() int { return Marker }\n"
	c.Assert(os.WriteFile(localFile, []byte(localSource), 0o600), qt.IsNil)
	lastMethodFile := filepath.Join(local, "a_methods.go")
	const lastMethod = "package replacement\ntype Box[T any] struct{ Value T }\nfunc (b Box[T]) Zed() T { return b.Value }\n"
	c.Assert(os.WriteFile(lastMethodFile, []byte(lastMethod), 0o600), qt.IsNil)
	firstMethodFile := filepath.Join(local, "z_methods.go")
	const firstMethods = "package replacement\nfunc (b Box[T]) Alpha() T { return b.Value }\nfunc (b *Box[T]) Middle() T { return b.Value }\n"
	c.Assert(os.WriteFile(firstMethodFile, []byte(firstMethods), 0o600), qt.IsNil)
	moduleFile := installIndexedDependency(t, ctx, root, cache)
	const caller = `package fixture

import (
	"image"
	"strings"
	"example.test/dependency"
	"example.test/replacement"
)

func Dependencies(p image.Point) int {
	_ = strings.TrimSpace(" text ")
	_ = p.X
	_ = p.Y
	_ = p.Add(image.Point{})
	box := replacement.Box[int]{}
	_ = box.Alpha()
	_ = box.Zed()
	_ = box.Middle()
	return dependency.Value + replacement.Marker
}

`
	c.Assert(os.WriteFile(filepath.Join(root, "nav.go"), []byte(caller), 0o600), qt.IsNil)
	selection := bridge.Selection{Root: root, Indexed: true}
	client, closeClient := selectedNativeClient(t, ctx, fixture.runtimeDir, selection)
	defer closeClient()
	oracle, closeOracle := openDifferentialProfileOracle(t, ctx, fixture, root, "default", nil)
	defer closeOracle()
	probes := []struct {
		anchor, symbol, expected string
	}{
		{"strings.TrimSpace", "TrimSpace", ""},
		{"p.X", "X", ""},
		{"p.Y", "Y", ""},
		{"p.Add", "Add", ""},
		{"dependency.Value", "Value", moduleFile},
		{"replacement.Marker", "Marker", localFile},
		{"box.Alpha", "Alpha", firstMethodFile},
		{"box.Zed", "Zed", lastMethodFile},
		{"box.Middle", "Middle", firstMethodFile},
	}
	for _, test := range probes {
		t.Run(test.symbol, func(t *testing.T) {
			c := qt.New(t)
			probe := differentialProbe{name: test.symbol, file: "nav.go", anchor: test.anchor, identifier: test.symbol}
			args := indexedProbeArguments(t, root, probe)
			definition := callIndexedTool(t, ctx, client, indexDefinition, args).Locations
			c.Assert(definition, qt.HasLen, 1)
			if test.expected != "" {
				c.Check(definition[0].URI, qt.Equals, watch.PathURI(test.expected))
			}
			nativeDefinition := nativeProbeLocations(t, ctx, oracle, root, probe, false)
			c.Assert(definition, qt.DeepEquals, nativeDefinition)
			references := callIndexedTool(t, ctx, client, indexReferences, args).Locations
			nativeReferences := nativeProbeLocations(t, ctx, oracle, root, probe, true)
			nativeReferences = slices.DeleteFunc(nativeReferences, func(location indexLocation) bool {
				file, err := watch.URIPath(location.URI)
				c.Assert(err, qt.IsNil)
				return location != definition[0] && !watch.Within(root, file)
			})
			sortIndexLocations(references)
			sortIndexLocations(nativeReferences)
			c.Check(references, qt.DeepEquals, nativeReferences)
		})
	}

	// A dependency URI authorizes a result. Only selected workspace files
	// can initiate indexed navigation.
	refused, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: map[string]any{
		"uri": watch.PathURI(localFile), "byteOffset": 0,
	}})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, refused, contract.CodePermissionDenied)
}

func TestNativeIndexedDependencyVersionsAcrossWorktrees(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	cache, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	profiles := map[string]project.Profile{"default": {
		GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", Env: map[string]string{"GOMODCACHE": cache},
	}}
	f := newEditorFixtureWithProfiles(t, ctx, manager.DefaultOptions(), profiles)
	root, err := filepath.EvalSymlinks(f.root)
	c.Assert(err, qt.IsNil)
	const module = "example.test/provider"
	const original = "package provider\n\nconst Value = 1\n"
	const revised = "package provider\n\n// New position.\n\nconst Value = 2\n"
	const first, second = "v1.0.0", "v1.1.0"
	prepare := func(root, version, source string) {
		t.Helper()
		mod := "module example.com/editorfixture\n\ngo 1.26.11\n\nrequire " + module + " " + version + "\n"
		c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte(mod), 0o600), qt.IsNil)
		proxy := testmodule.ProxyVersion(t, module, version, map[string]string{"provider.go": source})
		// #nosec G204 -- The verified test Go SDK downloads only from the owned fixture proxy.
		command := exec.CommandContext(ctx, testGo(t), "mod", "download", "-modcacherw", module)
		command.Dir = root
		command.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOWORK=off", "GOENV=off", "GOFLAGS=",
			"GOPROXY="+watch.PathURI(proxy), "GOSUMDB=off", "GONOPROXY=none", "GOMODCACHE="+cache)
		output, err := command.CombinedOutput()
		c.Assert(err, qt.IsNil, qt.Commentf("download fixture: %s", output))
	}
	prepare(root, first, original)
	const source = "package fixture\nimport \"example.test/provider\"\nvar Used = provider.Value\n"
	c.Assert(os.WriteFile(filepath.Join(root, "nav.go"), []byte(source), 0o600), qt.IsNil)
	gitRun(t, ctx, root, "init", "-q")
	gitRun(t, ctx, root, "add", ".")
	gitRun(t, ctx, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
		"commit", "-qm", "initial source and dependency")
	child := filepath.Join(t.TempDir(), "child")
	gitRun(t, ctx, root, "worktree", "add", "-q", "--detach", child)
	child, err = filepath.EvalSymlinks(child)
	c.Assert(err, qt.IsNil)
	prepare(child, second, revised)
	for _, path := range []string{root, child} {
		added := f.s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
			Root: path, Discovery: "none", Profiles: profiles,
		}})
		c.Assert(added.Error, qt.IsNil)
	}
	main, closeMain := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: root, Indexed: true})
	defer closeMain()
	sibling, closeSibling := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: child, Indexed: true})
	defer closeSibling()
	probe := differentialProbe{name: "versioned dependency", file: "nav.go", anchor: "provider.Value", identifier: "Value"}
	check := func(root, version, source string, client *mcp.ClientSession) {
		t.Helper()
		result := compareIndexedWithNative(t, ctx, f, client, root, []differentialProbe{probe})
		definition := result[probe.name][0]
		c.Assert(definition, qt.HasLen, 1)
		expectedPath := filepath.Join(cache, module+"@"+version, "provider.go")
		c.Check(definition[0].URI, qt.Equals, watch.PathURI(expectedPath))
		prefix, _, found := strings.Cut(source, "const Value")
		c.Assert(found, qt.IsTrue)
		c.Check(definition[0].Range.Start.Line, qt.Equals, strings.Count(prefix, "\n"))
	}
	check(root, first, original, main)
	check(child, second, revised, sibling)
	check(root, first, original, main)

	prepare(root, second, revised)
	old, err := main.CallTool(ctx, &mcp.CallToolParams{
		Name: indexDefinition, Arguments: indexedProbeArguments(t, root, probe),
	})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, old, contract.CodeStaleGeneration)
	rebound, closeRebound := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: root, Indexed: true})
	defer closeRebound()
	check(root, second, revised, rebound)
}
