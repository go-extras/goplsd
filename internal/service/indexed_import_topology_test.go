package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testmodule"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestIndexedMCPRejectsNewAlternateModulePackage(t *testing.T) {
	for _, test := range []struct {
		name                 string
		save, empty, replace bool
	}{
		{"unchanged checkout", false, false, false},
		{"body save", true, false, false},
		{"existing empty directory", false, true, false},
		{"versioned replacement", false, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkAlternateModule(t, test.save, test.empty, test.replace)
		})
	}
}

func checkAlternateModule(t *testing.T, save, empty, replace bool) {
	t.Helper()
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	moduleCache := t.TempDir()
	goPath := testGo(t)
	const parentModule = "example.test/outer"
	const nestedModule = parentModule + "/sub"
	mod := "module example.test/topology\n\ngo 1.26.11\n\nrequire (\n" + parentModule + " v1.0.0\n" + nestedModule + " v1.0.0\n)\n"
	provider := nestedModule
	if replace {
		provider = "example.test/replacement"
		mod += "\nreplace " + nestedModule + " v1.0.0 => " + provider + " v1.0.0\n"
	}
	const source = "package fixture\nimport \"" + nestedModule + "/pkg\"\nfunc Read() int { return pkg.Value }\nfunc Use() int { return Read() }\n"
	name := filepath.Join(root, "fixture.go")
	c.Assert(os.WriteFile(name, []byte(source), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte(mod), 0o600), qt.IsNil)
	env := append(os.Environ(), "GOTOOLCHAIN=local", "GOWORK=off", "GOENV=off", "GOFLAGS=", "GOSUMDB=off",
		"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GONOPROXY=none", "GOMODCACHE="+moduleCache, "GODEBUG=goindex=0")
	for path, files := range map[string]map[string]string{
		parentModule: {"sub/pkg/value.go": "package pkg\nconst Value = 1\n"},
		nestedModule: {"placeholder.go": "package sub\n"},
	} {
		proxyPath := path
		if path == nestedModule {
			proxyPath = provider
		}
		proxy := testmodule.Proxy(t, proxyPath, files)
		// #nosec G204 -- The SDK reads only a local fixture proxy.
		command := exec.CommandContext(ctx, goPath, "mod", "download", "-modcacherw", path)
		command.Dir, command.Env = root, append(append([]string{}, env...), "GOPROXY="+watch.PathURI(proxy))
		output, err := command.CombinedOutput()
		c.Assert(err, qt.IsNil, qt.Commentf("download %s: %s", path, output))
	}
	newPackage := filepath.Join(moduleCache, provider+"@"+testmodule.Version, "pkg")
	if empty {
		c.Assert(os.Mkdir(newPackage, 0o700), qt.IsNil)
	}
	s, _, runtimeDir := serveIndexedFixture(t, ctx)
	registered := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {
			GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", Env: map[string]string{"GOMODCACHE": moduleCache},
		}},
	}})
	c.Assert(registered.Error, qt.IsNil)
	client, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	lookup := func(text string) map[string]any {
		return map[string]any{"uri": watch.PathURI(name), "byteOffset": strings.LastIndex(text, "Read")}
	}
	answer := callIndexedTool(t, ctx, client, indexDefinition, lookup(source))
	c.Assert(answer.Locations, qt.HasLen, 1)
	c.Assert(s.index.status().ExternalGoCandidates, qt.Equals, 1)
	if !empty {
		c.Assert(os.Mkdir(newPackage, 0o700), qt.IsNil)
	}
	candidate := filepath.Join(newPackage, "value.go")
	// Import resolution considers the source even if its build constraint
	// would exclude it from compilation.
	c.Assert(os.WriteFile(candidate, []byte("//go:build ignore\n\npackage pkg\nconst Value = 2\n"), 0o600), qt.IsNil)
	current := source
	if save {
		current = strings.Replace(source, "return pkg.Value", "return 0 + pkg.Value", 1)
		c.Assert(os.WriteFile(name, []byte(current), 0o600), qt.IsNil)
	}
	// #nosec G204 -- The frozen SDK checks the same owned, offline fixture.
	oracle := exec.CommandContext(ctx, goPath, "list", "-mod=readonly", "-deps", "./...")
	oracle.Dir, oracle.Env = root, append(append([]string{}, env...), "GOPROXY=off")
	output, err := oracle.CombinedOutput()
	c.Assert(err, qt.IsNotNil)
	c.Assert(string(output), qt.Contains, "ambiguous import")
	wire, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: lookup(current)})
	c.Assert(err, qt.IsNil)
	c.Assert(wire.IsError, qt.IsTrue, qt.Commentf("accepted graph Go considers ambiguous"))
	c.Assert(wire.StructuredContent, qt.IsNil)
	c.Assert(os.Remove(candidate), qt.IsNil)
	if !empty {
		c.Assert(os.Remove(newPackage), qt.IsNil)
	}
	c.Assert(callIndexedTool(t, ctx, client, indexDefinition, lookup(current)), qt.DeepEquals, answer)
}

func TestIndexedMCPRejectsIncompleteModuleCache(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	moduleCache := t.TempDir()
	const source = "package fixture\nimport \"example.test/dependency\"\nfunc Read() int { return dependency.Value }\nfunc Use() int { return Read() }\n"
	name := filepath.Join(root, "fixture.go")
	c.Assert(os.WriteFile(name, []byte(source), 0o600), qt.IsNil)
	mod := "module example.test/topology\n\ngo 1.26.11\n\nrequire example.test/dependency " + testmodule.Version + "\n"
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte(mod), 0o600), qt.IsNil)
	dependency := installIndexedDependency(t, ctx, root, moduleCache)
	archive := filepath.Join(moduleCache, "cache", "download", "example.test", "dependency", "@v", testmodule.Version)
	c.Assert(os.Remove(archive+".zip"), qt.IsNil)
	// #nosec G304 -- archive is derived from the owned temporary module cache.
	hash, err := os.ReadFile(archive + ".ziphash")
	c.Assert(err, qt.IsNil)
	c.Assert(len(hash) > 3, qt.IsTrue)
	wrongHash := append([]byte(nil), hash...)
	wrongHash[3] = 'A'
	if wrongHash[3] == hash[3] {
		wrongHash[3] = 'B'
	}

	goPath := testGo(t)
	env := append(os.Environ(), "GOTOOLCHAIN=local", "GOWORK=off", "GOENV=off", "GOFLAGS=", "GOSUMDB=off", "GOPROXY=off",
		"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GONOPROXY=none", "GOMODCACHE="+moduleCache, "GODEBUG=goindex=0")
	runOracle := func(t *testing.T) ([]byte, error) {
		t.Helper()
		// #nosec G204 -- The SDK reads only the owned offline cache fixture.
		command := exec.CommandContext(ctx, goPath, "list", "-mod=readonly", "-deps", "./...")
		command.Dir, command.Env = root, env
		return command.CombinedOutput()
	}
	output, err := runOracle(t)
	c.Assert(err, qt.IsNil, qt.Commentf("initial Go load: %s", output))

	s, _, runtimeDir := serveIndexedFixture(t, ctx)
	registered := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {
			GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", Env: map[string]string{"GOMODCACHE": moduleCache},
		}},
	}})
	c.Assert(registered.Error, qt.IsNil)
	client, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	args := map[string]any{"uri": watch.PathURI(name), "byteOffset": strings.LastIndex(source, "Read")}
	before := callIndexedTool(t, ctx, client, indexDefinition, args)
	c.Assert(before.Locations, qt.HasLen, 1)

	for _, tc := range []struct {
		name, suffix, message string
		content               []byte
	}{
		{"incomplete extraction", ".partial", "module lookup disabled", []byte{}},
		{"missing hash", ".ziphash", "module lookup disabled", nil},
		{"wrong hash", ".ziphash", "checksum mismatch", wrongHash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			path := archive + tc.suffix
			if tc.content == nil {
				c.Assert(os.Remove(path), qt.IsNil)
			} else {
				c.Assert(os.WriteFile(path, tc.content, 0o600), qt.IsNil)
			}
			defer func() {
				if tc.suffix == ".partial" {
					c.Check(os.Remove(path), qt.IsNil)
				} else {
					// #nosec G703 -- path is an owned fixture path selected above.
					c.Check(os.WriteFile(path, hash, 0o600), qt.IsNil)
				}
			}()
			output, err := runOracle(t)
			c.Assert(err, qt.IsNotNil)
			c.Assert(string(output), qt.Contains, tc.message)
			_, err = os.Stat(dependency)
			c.Assert(err, qt.IsNil)
			wire, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: args})
			c.Assert(err, qt.IsNil)
			c.Assert(wire.IsError, qt.IsTrue, qt.Commentf("strict indexed read used a module that Go rejected"))
			c.Assert(wire.StructuredContent, qt.IsNil)
		})
		c.Assert(callIndexedTool(t, ctx, client, indexDefinition, args), qt.DeepEquals, before)
	}
}
