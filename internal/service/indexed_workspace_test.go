package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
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
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/testmodule"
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
		".gitattributes":  "* text eol=lf\n",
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
	// Keep the identical-worktree test valid with Git's Windows checkout mode.
	gitRun(t, ctx, root, "config", "core.autocrlf", "true")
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
	linkedArgs := indexedProbeArguments(t, child, differentialProbe{
		name: "linked workspace", file: "app/app.go", anchor: "library.Value()", identifier: "Value",
	})
	first := callIndexedToolInModules(t, ctx, linked, indexDefinition, linkedArgs, 2)
	c.Assert(first.Locations, qt.HasLen, 1)
	c.Assert(first.Locations[0].URI, qt.Equals, watch.PathURI(linkedSource))
	after := s.index.status()
	c.Assert(after.Groups, qt.Equals, 1)
	c.Assert(after.TypeChecks, qt.Equals, before.TypeChecks)
	c.Assert(after.ArtifactHits > before.ArtifactHits, qt.IsTrue)

	c.Assert(os.WriteFile(linkedSource, []byte(strings.Replace(library, "func Value()", "// Linked checkout.\nfunc Value(_ ...int)", 1)), 0o600), qt.IsNil)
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
		t.Run(strconv.Itoa(count)+" modules", func(t *testing.T) {
			c := qt.New(t)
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
		})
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

func TestIndexedMCPWorkspaceAliases(t *testing.T) {
	for _, name := range []string{"module alias", "workspace file alias"} {
		t.Run(name, func(t *testing.T) {
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			t.Cleanup(cancel)
			parent, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			root := filepath.Join(parent, "checkout")
			const caller = "package app\nimport \"example.test/library\"\nvar Used = library.Value()\n"
			for path, content := range map[string]string{
				"app/go.mod":       "module example.test/app\n\ngo 1.26.11\n",
				"app/app.go":       caller,
				"library/go.mod":   "module example.test/library\n\ngo 1.26.11\n",
				"library/value.go": "package library\nfunc Value() int { return 7 }\n",
			} {
				path := filepath.Join(root, filepath.FromSlash(path))
				c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
				c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
			}
			link := func(target, alias string) {
				t.Helper()
				err := os.Symlink(target, alias)
				if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
					t.Skip("Windows symlink privilege is unavailable")
				}
				c.Assert(err, qt.IsNil)
			}
			work := filepath.Join(root, "go.work")
			declaration := work
			moduleUse := "./library"
			if name == "module alias" {
				moduleUse = "./linked"
				link(filepath.Join(root, "library"), filepath.Join(root, "linked"))
			} else {
				declaration = filepath.Join(parent, "selected.work")
			}
			c.Assert(os.WriteFile(declaration, []byte("go 1.26.11\nuse (\n\t./app\n\t"+moduleUse+"\n)\n"), 0o600), qt.IsNil)
			if declaration != work {
				link(declaration, work)
			}
			s, _, runtimeDir := serveIndexedFixture(t, ctx)
			added := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
				Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {
					GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: work,
				}},
			}})
			c.Assert(added.Error, qt.IsNil)
			client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
			defer closeClient()
			args := indexedProbeArguments(t, root, differentialProbe{name: "workspace alias", file: "app/app.go", anchor: "library.Value()", identifier: "Value"})
			definition := callIndexedToolInModules(t, ctx, client, indexDefinition, args, 2)
			c.Assert(definition.Locations, qt.HasLen, 1)
			c.Assert(definition.Locations[0].URI, qt.Equals, watch.PathURI(filepath.Join(root, "library", "value.go")))
		})
	}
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

	// The external main module is a live workspace input.
	const moved = "package library\n\n// New location after an external save.\nfunc Value() int { return 7 }\n"
	c.Assert(os.WriteFile(library, []byte(moved), 0o600), qt.IsNil)
	result = callIndexedToolInModules(t, ctx, client, indexDefinition,
		map[string]any{"uri": watch.PathURI(caller), "byteOffset": strings.Index(use, "Value")}, 2)
	c.Assert(result.Locations, qt.HasLen, 1)
	c.Assert(result.Locations[0].URI, qt.Equals, watch.PathURI(library))
	c.Assert(result.Locations[0].Range.Start.Line, qt.Equals, 3)
}

func TestIndexedMCPWorkspaceDirectoryExclusions(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	const use = "package app\nimport \"example.test/library\"\nvar Used = library.Value()\n"
	for name, content := range map[string]string{
		"go.work":                 "go 1.26.11\n\nuse (\n\t./app\n\t./library\n)\n",
		"app/go.mod":              "module example.test/app\n\ngo 1.26.11\n",
		"app/app.go":              use,
		"app/private/excluded.go": "package private\nimport _ \"example.test/missing\"\n",
		"app/private/keep/use.go": "package keep\nimport \"example.test/library\"\nvar Kept = library.Value()\n",
		"library/go.mod":          "module example.test/library\n\ngo 1.26.11\n",
		"library/value.go":        "package library\nfunc Value() int { return 7 }\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
	gitRun(t, ctx, root, "init", "-q")
	gitRun(t, ctx, root, "add", ".")
	gitRun(t, ctx, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "fixture")
	nested := filepath.Join(root, "app", "parked")
	gitRun(t, ctx, root, "worktree", "add", "-q", "--detach", nested)
	c.Assert(os.WriteFile(filepath.Join(nested, "ghost.go"), []byte("package parked\nimport \"example.test/library\"\nvar Ghost = library.Value()\n"), 0o600), qt.IsNil)

	s, _, runtimeDir := serveIndexedFixture(t, ctx)
	registration := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "git", DirectoryFilters: []string{"-app/private", "+app/private/keep", "+app/parked"},
		Profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0"}},
	}})
	c.Assert(registration.Error, qt.IsNil)
	client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	defer closeClient()
	caller := filepath.Join(root, "app", "app.go")
	args := map[string]any{"uri": watch.PathURI(caller), "byteOffset": strings.Index(use, "Value"), "includeDeclaration": false}
	result := callIndexedToolInModules(t, ctx, client, indexReferences, args, 2)
	c.Assert(result.Locations, qt.HasLen, 2)
	c.Assert([]string{result.Locations[0].URI, result.Locations[1].URI}, qt.ContentEquals,
		[]string{watch.PathURI(caller), watch.PathURI(filepath.Join(root, "app", "private", "keep", "use.go"))})

	// A separate registration lets the child select its own workspace.
	child := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
		Root: nested, Discovery: "none", DefaultProfile: "child", DirectoryFilters: []string{"-app/private"},
		Profiles: map[string]project.Profile{"child": {GOOS: "linux", GOARCH: "amd64", CGO: "0"}},
	}})
	c.Assert(child.Error, qt.IsNil)
	childProject, ok := child.Result.(project.Project)
	c.Assert(ok, qt.IsTrue)
	choices, err := s.Choices(ctx, "")
	c.Assert(err, qt.IsNil)
	position := slices.IndexFunc(choices, func(choice bridge.Choice) bool {
		return choice.ProjectID == childProject.ID && choice.Profile == "child"
	})
	c.Assert(position, qt.Not(qt.Equals), -1)
	childClient, closeChild := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{ContextID: choices[position].ContextID, Indexed: true})
	defer closeChild()
	childArgs := indexedProbeArguments(t, nested, differentialProbe{
		name: "nested workspace", file: "app/app.go", anchor: "library.Value()", identifier: "Value",
	})
	childDefinition := callIndexedToolInModules(t, ctx, childClient, indexDefinition, childArgs, 2)
	c.Assert(childDefinition.Locations, qt.HasLen, 1)
	c.Assert(childDefinition.Locations[0].URI, qt.Equals, watch.PathURI(filepath.Join(nested, "library", "value.go")))

	requiringExcluded := strings.Replace(use, "var Used", "import _ \"example.test/app/parked\"\nvar Used", 1)
	c.Assert(os.WriteFile(caller, []byte(requiringExcluded), 0o600), qt.IsNil)
	args["byteOffset"] = strings.Index(requiringExcluded, "Value")
	refused, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexReferences, Arguments: args})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, refused, contract.CodeWorkspaceLoadFailed)
}

func TestIndexedMCPWorkspaceChecksumGuard(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	moduleCache := t.TempDir()
	work := filepath.Join(root, "go.work")
	fixtureFiles, err := os.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(fixtureFiles.Close(), qt.IsNil) })
	app := filepath.Join(root, "app")
	const use = "package app\nimport (\n\"example.test/dependency\"\n\"example.test/library\"\n)\nvar Used = library.Value() + dependency.Value\n"
	for name, content := range map[string]string{
		"go.work":          "go 1.26.11\n\nuse (\n\t./app\n\t./library\n)\n",
		"app/go.mod":       "module example.test/app\n\ngo 1.26.11\n\nrequire example.test/dependency " + testmodule.Version + "\n",
		"app/app.go":       use,
		"library/go.mod":   "module example.test/library\n\ngo 1.26.11\n",
		"library/value.go": "package library\nfunc Value() int { return 7 }\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
	installIndexedDependency(t, ctx, app, moduleCache)
	c.Assert(os.Remove(filepath.Join(app, "go.sum")), qt.IsNil)
	goPath := testGo(t)
	environment := append(os.Environ(), "GOWORK="+work, "GOTOOLCHAIN=local", "GOENV=off", "GOFLAGS=-mod=readonly", "GOPROXY=off",
		"GOSUMDB=off", "GONOPROXY=none", "GOVCS=*:off", "GOMODCACHE="+moduleCache, "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	// #nosec G204 -- The control creates the checksum only inside the owned offline fixture.
	control := exec.CommandContext(ctx, goPath, "list", "-deps", "./...")
	control.Dir, control.Env = app, environment
	output, err := control.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("unguarded control: %s", output))
	checksum, err := fixtureFiles.ReadFile("go.work.sum")
	c.Assert(err, qt.IsNil)
	c.Assert(len(checksum) > 0, qt.IsTrue)
	c.Assert(fixtureFiles.Remove("go.work.sum"), qt.IsNil)

	s, factory, runtimeDir := serveIndexedFixture(t, ctx)
	defaultProfile := project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: work, Env: map[string]string{"GOMODCACHE": moduleCache}}
	filtered := defaultProfile
	filtered.Settings = map[string]json.RawMessage{"directoryFilters": json.RawMessage(`["-app/unused"]`)}
	registration := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": defaultProfile, "filtered": filtered},
	}})
	c.Assert(registration.Error, qt.IsNil)
	nativeErr := supervisor.DiagnoseWorkspace(ctx, runtimeDir, supervisor.SessionSpec{
		Root: root, ModuleRoots: []string{app, filepath.Join(root, "library")}, GoExecutable: goPath, Environment: environment,
	})
	nativeFailure, ok := errors.AsType[*contract.Error](nativeErr)
	c.Assert(ok, qt.IsTrue, qt.Commentf("native diagnosis: %v", nativeErr))
	c.Assert(nativeFailure.Data().Code, qt.Equals, contract.CodeWorkspaceChecksumMissing)
	for _, profile := range []string{"default", "filtered"} {
		_, err := s.AttachInitialization(ctx, bridge.Selection{Root: root, Profile: profile, Indexed: true}, "checksum-test-"+profile)
		failure, ok := errors.AsType[*contract.Error](err)
		c.Assert(ok, qt.IsTrue, qt.Commentf("%s attachment: %v", profile, err))
		c.Assert(failure.Data().Code, qt.Equals, nativeFailure.Data().Code, qt.Commentf("profile: %s", profile))
		_, err = fixtureFiles.Stat("go.work.sum")
		c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	}
	c.Assert(fixtureFiles.WriteFile("go.work.sum", checksum, 0o600), qt.IsNil)
	for _, profile := range []string{"default", "filtered"} {
		t.Run(profile, func(t *testing.T) {
			c := qt.New(t)
			client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Profile: profile, Indexed: true})
			defer closeClient()
			result := callIndexedToolInModules(t, ctx, client, indexDefinition,
				map[string]any{"uri": watch.PathURI(filepath.Join(app, "app.go")), "byteOffset": strings.Index(use, "Value")}, 2)
			c.Assert(result.Locations, qt.HasLen, 1)
			c.Assert(result.Locations[0].URI, qt.Equals, watch.PathURI(filepath.Join(root, "library", "value.go")))
		})
	}
	got, err := fixtureFiles.ReadFile("go.work.sum")
	c.Assert(err, qt.IsNil)
	c.Assert(got, qt.DeepEquals, checksum)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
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
		"go.work":                stableWorkspace,
		"go.mod":                 "module example.com/editorfixture\n\ngo 1.26.11\n\nrequire example.test/provider v0.0.0\n",
		"workspace_use.go":       "package fixture\nimport \"example.test/library\"\nvar Used = library.Value()\n",
		"library/go.mod":         "module example.test/library\n\ngo 1.26.11\n",
		"library/value.go":       library,
		"provider/go.mod":        "module example.test/provider\n\ngo 1.26.11\n",
		"provider/offset.go":     "package provider\nconst Offset = 7\n",
		"provider-new/go.mod":    "module example.test/provider\n\ngo 1.26.11\n",
		"provider-new/offset.go": "package provider\n\n// Replacement implementation.\nconst Offset = 23\n",
		"profile_use.go":         "//go:build more_refs\n\npackage fixture\nimport \"example.test/library\"\nvar ProfileUse = library.Value()\n",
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
	compare := func(client *mcp.ClientSession) []indexLocation {
		results := make(map[string][][]indexLocation, len(probes))
		for _, probe := range probes {
			args := indexedProbeArguments(t, root, probe)
			definition := callIndexedToolInModules(t, ctx, client, indexDefinition, args, 2).Locations
			references := callIndexedToolInModules(t, ctx, client, indexReferences, args, 2).Locations
			results[probe.name] = [][]indexLocation{definition, references}
		}
		compareIndexedResultsWithNative(t, ctx, fixture, root, probes, results, "workspace_use.go", "library/value.go")
		return results[probes[0].name][1]
	}
	initialReferences := compare(client)
	// Write directly to exercise a save without a client event.
	path := filepath.Join(root, "library", "value.go")
	c.Assert(os.WriteFile(path, []byte(strings.Replace(library, "func Value", "// A saved edit.\nfunc Value", 1)), 0o600), qt.IsNil)
	compare(client)

	newWorkspace := strings.Replace(stableWorkspace, "=> ./provider", "=> ./provider-new", 1)
	c.Assert(os.WriteFile(filepath.Join(root, "go.work"), []byte(newWorkspace), 0o600), qt.IsNil)
	stale, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: indexedProbeArguments(t, root, probes[1])})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, stale, contract.CodeStaleGeneration)
	rebound, closeRebound := selectedNativeClient(t, ctx, fixture.runtimeDir, bridge.Selection{Root: root, Indexed: true})
	defer closeRebound()
	compare(rebound)
	definition := callIndexedToolInModules(t, ctx, rebound, indexDefinition, indexedProbeArguments(t, root, probes[1]), 2)
	c.Assert(definition.Locations, qt.HasLen, 1)
	c.Assert(definition.Locations[0].URI, qt.Equals, watch.PathURI(filepath.Join(root, "provider-new", "offset.go")))

	registered, err := fixture.s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(registered, qt.HasLen, 1)
	config := registered[0].Config
	profile := config.Profiles["default"]
	profile.Tags = []string{"more_refs"}
	config.Profiles = map[string]project.Profile{"default": profile}
	updated := fixture.s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.update", ID: registered[0].ID,
		Revision: registered[0].Revision, Config: &config})
	c.Assert(updated.Error, qt.IsNil)
	withTag, closeWithTag := selectedNativeClient(t, ctx, fixture.runtimeDir, bridge.Selection{Root: root, Indexed: true})
	defer closeWithTag()
	taggedReferences := compare(withTag)
	c.Assert(taggedReferences, qt.HasLen, len(initialReferences)+1)
	c.Assert(slices.ContainsFunc(taggedReferences, func(location indexLocation) bool {
		return location.URI == watch.PathURI(filepath.Join(root, "profile_use.go"))
	}), qt.IsTrue)
	_, err = os.Stat(filepath.Join(root, "go.work.sum"))
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
}
