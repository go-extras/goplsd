package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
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
	automatic := project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}
	explicit := automatic
	explicit.BuildFlags = []string{"-mod=vendor"}
	registration := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": automatic, "vendor": explicit},
	}})
	c.Assert(registration.Error, qt.IsNil)
	args := indexedProbeArguments(t, root, differentialProbe{name: "vendored definition", file: "app.go", anchor: "dep.Value()", identifier: "Value"})
	for _, profile := range []string{"default", "vendor"} {
		t.Run(profile, func(t *testing.T) {
			c := qt.New(t)
			client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Profile: profile, Indexed: true})
			defer closeClient()
			initial := callIndexedTool(t, ctx, client, indexDefinition, args)
			c.Assert(initial.Locations, qt.HasLen, 1)
			c.Assert(initial.Locations[0].URI, qt.Equals, watch.PathURI(filepath.Join(root, "vendor", "example.test", "dep", "value.go")))
			c.Assert(initial.Locations[0].Range.Start.Line, qt.Equals, 2)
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
