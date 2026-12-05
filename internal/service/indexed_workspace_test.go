package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

func TestIndexedMCPWorkspaceNavigation(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	const library = "package library\n\nfunc Value() int { return 7 }\n"
	const caller = "package app\n\nimport \"example.test/library\"\n\nfunc Read() int { return library.Value() }\n"
	const secondary = "package more\n\nimport \"example.test/library\"\n\nvar Another = library.Value()\n"
	const work = "go 1.26.11\n\nuse (\n\t./app\n\t./library\n)\n"
	workFile := filepath.Join(root, "go.work")
	for name, content := range map[string]string{
		"go.work":         work,
		"app/go.mod":      "module example.test/app\n\ngo 1.26.11\n",
		"app/app.go":      caller,
		"app/more/use.go": secondary,
		"library/go.mod":  "module example.test/library\n\ngo 1.26.11\n",
		"library/lib.go":  library,
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
	gitRun(t, ctx, root, "init", "-q")
	gitRun(t, ctx, root, "add", ".")
	gitRun(t, ctx, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "fixture")
	childParent, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	child := filepath.Join(childParent, "linked")
	gitRun(t, ctx, root, "worktree", "add", "-q", "--detach", child)
	s, factory, runtimeDir := serveIndexedFixture(t, ctx)
	profile := project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0"}
	explicit := profile
	explicit.GOWORK = workFile
	registration := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "git", Profiles: map[string]project.Profile{
			"default": profile, "explicit": explicit, "sibling": profile,
		},
	}})
	c.Assert(registration.Error, qt.IsNil)
	uri := func(name string) string { return watch.PathURI(filepath.Join(root, filepath.FromSlash(name))) }
	for _, profileName := range []string{"default", "explicit"} {
		t.Run(profileName, func(t *testing.T) {
			c := qt.New(t)
			client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Profile: profileName, Indexed: true})
			defer closeClient()
			args := map[string]any{"uri": uri("app/app.go"), "byteOffset": strings.Index(caller, "Value")}
			definition := callIndexedToolInModules(t, ctx, client, indexDefinition, args, 2)
			c.Assert(definition.Locations, qt.HasLen, 1)
			c.Assert(definition.Locations[0].URI, qt.Equals, uri("library/lib.go"))
			c.Assert(definition.Locations[0].Range.Start, qt.Equals, indexPoint{Line: 2, Character: 5})
			args["includeDeclaration"] = false
			references := callIndexedToolInModules(t, ctx, client, indexReferences, args, 2)
			c.Assert(references.Locations, qt.HasLen, 2)
			c.Assert([]string{references.Locations[0].URI, references.Locations[1].URI}, qt.ContentEquals,
				[]string{uri("app/app.go"), uri("app/more/use.go")})
		})
	}
	before := s.index.status()
	linked, closeLinked := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: child, Indexed: true})
	defer closeLinked()
	linkedSource := filepath.Join(child, "library", "lib.go")
	linkedArgs := map[string]any{"uri": watch.PathURI(filepath.Join(child, "app", "app.go")), "byteOffset": strings.Index(caller, "Value")}
	first := callIndexedToolInModules(t, ctx, linked, indexDefinition, linkedArgs, 2)
	c.Assert(first.Locations, qt.HasLen, 1)
	c.Assert(first.Locations[0].URI, qt.Equals, watch.PathURI(linkedSource))
	after := s.index.status()
	c.Assert(after.Groups, qt.Equals, 1)
	c.Assert(after.TypeChecks, qt.Equals, before.TypeChecks)
	c.Assert(after.ArtifactHits > before.ArtifactHits, qt.IsTrue)

	c.Assert(os.WriteFile(linkedSource, []byte(strings.Replace(library, "func Value", "// Linked checkout.\nfunc Value", 1)), 0o600), qt.IsNil)
	changed := callIndexedToolInModules(t, ctx, linked, indexDefinition, linkedArgs, 2)
	c.Assert(changed.Locations, qt.HasLen, 1)
	c.Assert(changed.Locations[0].URI, qt.Equals, watch.PathURI(linkedSource))
	c.Assert(changed.Locations[0].Range.Start.Line, qt.Equals, 3)
	main, closeMain := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	defer closeMain()
	mainResult := callIndexedToolInModules(t, ctx, main, indexDefinition,
		map[string]any{"uri": uri("app/app.go"), "byteOffset": strings.Index(caller, "Value")}, 2)
	c.Assert(mainResult.Locations, qt.HasLen, 1)
	c.Assert(mainResult.Locations[0].URI, qt.Equals, uri("library/lib.go"))
	c.Assert(mainResult.Locations[0].Range.Start.Line, qt.Equals, 2)

	extra := filepath.Join(child, "extra")
	c.Assert(os.Mkdir(extra, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(extra, "go.mod"), []byte("module example.test/extra\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	extraSource := filepath.Join(extra, "use.go")
	c.Assert(os.WriteFile(extraSource, []byte(secondary), 0o600), qt.IsNil)
	linkedWork := filepath.Join(child, "go.work")
	c.Assert(os.WriteFile(linkedWork, []byte(work+"\nuse ./extra\n"), 0o600), qt.IsNil)
	stale, err := linked.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: linkedArgs})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, stale, contract.CodeStaleGeneration)
	linkedReferences := map[string]any{"uri": linkedArgs["uri"], "byteOffset": linkedArgs["byteOffset"], "includeDeclaration": false}
	for _, count := range []int{3, 2} {
		if count == 2 {
			c.Assert(os.WriteFile(linkedWork, []byte(work), 0o600), qt.IsNil)
		}
		client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: child, Indexed: true})
		defer closeClient()
		result := callIndexedToolInModules(t, ctx, client, indexReferences, linkedReferences, count)
		c.Assert(result.Locations, qt.HasLen, count)
		usedExtra := false
		for _, location := range result.Locations {
			usedExtra = usedExtra || location.URI == watch.PathURI(extraSource)
		}
		c.Assert(usedExtra, qt.Equals, count == 3)
	}
	siblingUse := work + "\nuse " + strconv.Quote(filepath.ToSlash(extra)) + "\n"
	c.Assert(os.WriteFile(workFile, []byte(siblingUse), 0o600), qt.IsNil)
	_, err = s.Attach(ctx, bridge.Selection{Root: root, Profile: "sibling", Indexed: true}, "workspace-sibling")
	refused, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue, qt.Commentf("attachment error: %v", err))
	c.Assert(refused.Data().Code, qt.Equals, contract.CodeIndexProfile)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
	_, err = os.Stat(workFile + ".sum")
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
}

func TestIndexedMCPWorkspaceExternalMainModule(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	checkout := filepath.Join(parent, "checkout")
	workspace := filepath.Join(parent, "go.work")
	caller := filepath.Join(checkout, "app.go")
	library := filepath.Join(parent, "external module", "value.go")
	const use = "package app\nimport \"example.test/library\"\nvar Used = library.Value()\n"
	const definition = "package library\nfunc Value() int { return 7 }\n"
	for path, content := range map[string]string{
		workspace:                         "go 1.26.11\n\nuse (\n\t./checkout\n\t\"./external module\"\n)\n",
		filepath.Join(checkout, "go.mod"): "module example.test/app\n\ngo 1.26.11\n",
		filepath.Join(filepath.Dir(library), "go.mod"): "module example.test/library\n\ngo 1.26.11\n",
		caller:  use,
		library: definition,
	} {
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
	s, _, runtimeDir := serveIndexedFixture(t, ctx)
	registration := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
		Root: checkout, Discovery: "none", Profiles: map[string]project.Profile{"default": {
			GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: workspace,
		}},
	}})
	c.Assert(registration.Error, qt.IsNil)
	client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: checkout, Indexed: true})
	defer closeClient()
	result := callIndexedToolInModules(t, ctx, client, indexDefinition,
		map[string]any{"uri": watch.PathURI(caller), "byteOffset": strings.Index(use, "Value")}, 2)
	c.Assert(result.Locations, qt.HasLen, 1)
	c.Assert(result.Locations[0].URI, qt.Equals, watch.PathURI(library))
	references := callIndexedToolInModules(t, ctx, client, indexReferences, map[string]any{"uri": watch.PathURI(library),
		"byteOffset": strings.Index(definition, "Value"), "includeDeclaration": false}, 2)
	c.Assert(references.Locations, qt.HasLen, 1)
	c.Assert(references.Locations[0].URI, qt.Equals, watch.PathURI(caller))
}

func TestNativeIndexedGoWorkMatchesNative(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour
	fixture := newEditorFixtureWithProfiles(t, ctx, limits, map[string]project.Profile{"default": {
		GOOS: "linux", GOARCH: "amd64", CGO: "0",
	}})
	root, err := filepath.EvalSymlinks(fixture.root)
	c.Assert(err, qt.IsNil)
	const library = "package library\nimport \"example.test/provider\"\nfunc Value() int { return provider.Offset }\n"
	const stableWorkspace = "go 1.26.11\n\nuse (\n\t.\n\t./library\n)\n\nreplace example.test/provider => ./provider\n"
	for name, content := range map[string]string{
		"go.work":            stableWorkspace,
		"go.mod":             "module example.com/editorfixture\n\ngo 1.26.11\n\nrequire example.test/provider v0.0.0\n",
		"workspace_use.go":   "package fixture\nimport \"example.test/library\"\nvar Used = library.Value()\n",
		"library/go.mod":     "module example.test/library\n\ngo 1.26.11\n",
		"library/value.go":   library,
		"provider/go.mod":    "module example.test/provider\n\ngo 1.26.11\n",
		"provider/offset.go": "package provider\nconst Offset = 7\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
	client, closeClient := selectedNativeClient(t, ctx, fixture.runtimeDir, bridge.Selection{Root: root, Indexed: true})
	defer closeClient()
	probes := []differentialProbe{
		{name: "workspace member", file: "workspace_use.go", anchor: "library.Value()", identifier: "Value"},
		{name: "local replacement", file: "library/value.go", anchor: "provider.Offset", identifier: "Offset"},
	}
	for _, edit := range []bool{false, true} {
		if edit {
			path := filepath.Join(root, "library", "value.go")
			// Write directly to exercise a save without a client event.
			c.Assert(os.WriteFile(path, []byte(strings.Replace(library, "func Value", "// A saved edit.\nfunc Value", 1)), 0o600), qt.IsNil)
		}
		results := make(map[string][][]indexLocation, len(probes))
		for _, probe := range probes {
			args := indexedProbeArguments(t, root, probe)
			definition := callIndexedToolInModules(t, ctx, client, indexDefinition, args, 2)
			references := callIndexedToolInModules(t, ctx, client, indexReferences, args, 2)
			results[probe.name] = [][]indexLocation{definition.Locations, references.Locations}
		}
		compareIndexedResultsWithNative(t, ctx, fixture, root, probes, results)
	}
	_, err = os.Stat(filepath.Join(root, "go.work.sum"))
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
}
