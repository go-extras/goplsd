package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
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

func TestNativeIndexedTargetsMatchNative(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.InitializationTimeout = time.Minute
	limits.RequestTimeout = time.Minute
	limits.PollInterval = time.Hour
	targets := []struct {
		name, goos, goarch, feature, level string
	}{
		{"linux-amd64", "linux", "amd64", "v1", "baseline"},
		{"linux-arm64", "linux", "arm64", "v8.0", "baseline"},
		{"darwin-amd64", "darwin", "amd64", "v1", "baseline"},
		{"darwin-arm64", "darwin", "arm64", "v8.2,crypto", "arm64-v82"},
		{"windows-amd64", "windows", "amd64", "v1", "baseline"},
		{"linux-amd64-v3", "linux", "amd64", "v3", "amd64-v3"},
	}
	profiles := make(map[string]project.Profile)
	for _, target := range targets {
		profiles[target.name] = project.Profile{GOOS: target.goos, GOARCH: target.goarch, CGO: "0", GOWORK: "off",
			Env: map[string]string{project.ArchitectureFeatureKey(target.goarch): target.feature}}
	}
	profiles["default"] = profiles["linux-amd64"]
	alias := profiles["darwin-arm64"]
	alias.Env = map[string]string{"GOARM64": "v8.2,crypto,lse"}
	profiles["darwin-arm64-alias"] = alias
	profiles["unsupported"] = project.Profile{GOOS: "windows", GOARCH: "arm64", CGO: "0", GOWORK: "off"}
	fixture := newEditorFixtureWithProfiles(t, ctx, limits, profiles)
	root, err := project.CanonicalPath(fixture.root)
	c.Assert(err, qt.IsNil)
	files := map[string]string{
		"app/app.go": `package app
import (
    "example.com/editorfixture/platform"
    "math/bits"
    "unsafe"
)
var _ [8]byte = [unsafe.Sizeof(uintptr(0))]byte{}
var _ [64]byte = [bits.UintSize]byte{}
var Platform = platform.Selected()
var Level = platform.Level()
`,
		"platform/level_baseline.go":  "//go:build !amd64.v3 && !arm64.v8.2\n\npackage platform\nfunc Level() int { return 1 }\n",
		"platform/level_amd64-v3.go":  "//go:build amd64.v3\n\npackage platform\nfunc Level() int { return 3 }\n",
		"platform/level_arm64-v82.go": "//go:build arm64.v8.2\n\npackage platform\nfunc Level() int { return 82 }\n",
	}
	for i, target := range targets[:5] {
		suffix := target.goos + "_" + target.goarch
		files["platform/selected_"+suffix+".go"] = fmt.Sprintf("package platform\n\nfunc Selected() int { return %d }\n", i)
		files["app/refs_"+suffix+".go"] = "package app\nimport \"example.com/editorfixture/platform\"\nvar TargetSpecificReference = platform.Selected()\n"
	}
	for name, contents := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(contents), 0o600), qt.IsNil)
	}
	clients := make(map[string]*mcp.ClientSession)
	for _, target := range targets {
		client, _ := selectedNativeClient(t, ctx, fixture.runtimeDir, bridge.Selection{Root: root, Profile: target.name, Indexed: true})
		clients[target.name] = client
	}
	beforeAlias := fixture.s.index.status()
	c.Assert(beforeAlias.Groups, qt.Equals, len(targets))
	_, _ = selectedNativeClient(t, ctx, fixture.runtimeDir, bridge.Selection{Root: root, Profile: "darwin-arm64-alias", Indexed: true})
	afterAlias := fixture.s.index.status()
	c.Assert(afterAlias.Groups, qt.Equals, beforeAlias.Groups)
	c.Assert(afterAlias.TypeChecks, qt.Equals, beforeAlias.TypeChecks)
	c.Assert(afterAlias.ArtifactEntries, qt.Equals, beforeAlias.ArtifactEntries)
	c.Assert(afterAlias.ArtifactHits > beforeAlias.ArtifactHits, qt.IsTrue)
	_, err = fixture.s.Attach(ctx, bridge.Selection{Root: root, Profile: "unsupported", Indexed: true}, "unsupported-target")
	failure, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeIndexProfile)
	c.Assert(failure.Data().Message, qt.Contains, "supports targets")

	platformProbe := differentialProbe{name: "platform suffix", file: "app/app.go", anchor: "platform.Selected()", identifier: "Selected"}
	featureProbe := differentialProbe{name: "architecture level", file: "app/app.go", anchor: "platform.Level()", identifier: "Level"}
	compare := func(t *testing.T, client *mcp.ClientSession, profile string, probe differentialProbe, wantFile string, wantLine int) {
		t.Helper()
		c := qt.New(t)
		oracle, closeOracle := openDifferentialProfileOracle(t, ctx, fixture, root, profile, []string{probe.file})
		defer closeOracle()
		args := indexedProbeArguments(t, root, probe)
		definition := readIndexedToolResult(t, ctx, client, indexDefinition, args)
		references := readIndexedToolResult(t, ctx, client, indexReferences, args)
		c.Assert(definition.Scope.MainModules, qt.Equals, 1)
		c.Assert(references.Scope.MainModules, qt.Equals, 1)
		c.Assert(definition.Scope.GOOS, qt.Equals, profiles[profile].GOOS)
		c.Assert(definition.Scope.GOARCH, qt.Equals, profiles[profile].GOARCH)
		c.Assert(definition.Locations, qt.HasLen, 1)
		c.Assert(definition.Locations[0].URI, qt.Equals, watch.PathURI(filepath.Join(root, filepath.FromSlash(wantFile))))
		c.Assert(definition.Locations[0].Range.Start.Line, qt.Equals, wantLine)
		nativeDefinition := nativeProbeLocations(t, ctx, oracle, root, probe, false)
		nativeReferences := nativeProbeLocations(t, ctx, oracle, root, probe, true)
		sortIndexLocations(references.Locations)
		sortIndexLocations(nativeReferences)
		c.Assert(definition.Locations, qt.DeepEquals, nativeDefinition)
		c.Assert(references.Locations, qt.DeepEquals, nativeReferences)
	}
	t.Run("concurrent profiles", func(t *testing.T) {
		for _, target := range targets {
			t.Run(target.name, func(t *testing.T) {
				t.Parallel()
				client := clients[target.name]
				compare(t, client, target.name, platformProbe, "platform/selected_"+target.goos+"_"+target.goarch+".go", 2)
				compare(t, client, target.name, featureProbe, "platform/level_"+target.level+".go", 3)
			})
		}
	})
	const armFile = "platform/selected_linux_arm64.go"
	c.Assert(os.WriteFile(filepath.Join(root, filepath.FromSlash(armFile)), []byte("package platform\n\n// Changed declaration.\nfunc Selected() int { return 99 }\n"), 0o600), qt.IsNil)
	compare(t, clients["linux-arm64"], "linux-arm64", platformProbe, armFile, 3)
	compare(t, clients["linux-amd64"], "linux-amd64", platformProbe, "platform/selected_linux_amd64.go", 2)

	registered, err := fixture.s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(registered, qt.HasLen, 1)
	config := registered[0].Config
	config.Profiles = maps.Clone(config.Profiles)
	config.Profiles["linux-amd64-v3"] = profiles["linux-amd64"]
	updated := fixture.s.Control(ctx, Request{Version: 1, Operation: "project.update", ID: registered[0].ID,
		Revision: registered[0].Revision, Config: &config})
	c.Assert(updated.Error, qt.IsNil)
	rebound, _ := selectedNativeClient(t, ctx, fixture.runtimeDir, bridge.Selection{Root: root, Profile: "linux-amd64-v3", Indexed: true})
	compare(t, rebound, "linux-amd64-v3", featureProbe, "platform/level_baseline.go", 3)
}
