package service

import (
	"context"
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
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

const (
	sourceLinkClient  = "package client\n\nimport \"example.test/api\"\n\nfunc Read() int { return api.Value() }\n"
	sourceLinkExample = "package client_test\n\nimport \"example.test/client\"\n\nfunc ExampleRead() { _ = client.Read() }\n"
	sourceLinkSibling = "package client_test\n\nimport \"example.test/client\"\n\n\n\nvar sibling = client.Read()\n"
)

// writeSourceLinkFixture writes the layout of a repository whose client module
// keeps an example in its tests module. GOWORK=off leaves tests outside the
// read roots of client.
func writeSourceLinkFixture(t *testing.T, root string) {
	t.Helper()
	writeSourceLinkFiles(t, root, map[string]string{
		"api/go.mod":               "module example.test/api\n\ngo 1.26.11\n",
		"api/api.go":               "package api\n\nfunc Value() int { return 7 }\n",
		"client/go.mod":            "module example.test/client\n\ngo 1.26.11\n\nrequire example.test/api v0.0.0\n\nreplace example.test/api => ../api\n",
		"client/client.go":         sourceLinkClient,
		"tests/go.mod":             "module example.test/tests\n\ngo 1.26.11\n",
		"tests/ex/example_test.go": sourceLinkExample,
		"tests/ex/sibling_test.go": sourceLinkSibling,
	})
	sourceLink(t, "../tests/ex/example_test.go", filepath.Join(root, "client", "example_test.go"))
}

func writeSourceLinkFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	c := qt.New(t)
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
}

// sourceLink points link at target, replacing a previous link.
func sourceLink(t *testing.T, target, link string) {
	t.Helper()
	c := qt.New(t)
	if err := os.Remove(link); !errors.Is(err, os.ErrNotExist) {
		c.Assert(err, qt.IsNil)
	}
	err := os.Symlink(filepath.FromSlash(target), link)
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skip("Windows symlink privilege is unavailable")
	}
	c.Assert(err, qt.IsNil)
}

func sourceLinkProject(t *testing.T, ctx context.Context, s *Service, root, discovery string) {
	t.Helper()
	added := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: discovery, Profiles: sourceLinkProfiles(),
	}})
	qt.New(t).Assert(added.Error, qt.IsNil)
}

func sourceLinkProfiles() map[string]project.Profile {
	return map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off", IndexTests: true}}
}

func TestIndexedMCPFollowsCheckoutSourceLinks(t *testing.T) {
	for _, discovery := range []string{"none", "git"} {
		t.Run(discovery, func(t *testing.T) {
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			t.Cleanup(cancel)
			parent, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			root := filepath.Join(parent, "checkout")
			writeSourceLinkFixture(t, root)
			if discovery == "git" {
				commitSourceLinkFixture(t, ctx, root)
			}
			s, factory, runtimeDir := serveIndexedFixture(t, ctx)
			sourceLinkProject(t, ctx, s, root, discovery)
			client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: filepath.Join(root, "client"), Indexed: true})
			defer closeClient()

			path := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
			link, target := path("client/example_test.go"), path("tests/ex/example_test.go")
			fromLink := map[string]any{"uri": watch.PathURI(link), "byteOffset": strings.LastIndex(sourceLinkExample, "Read")}
			definition := callIndexedTool(t, ctx, client, indexDefinition, fromLink)
			c.Assert(definition.Locations, qt.HasLen, 1)
			c.Assert(definition.Locations[0].URI, qt.Equals, watch.PathURI(path("client/client.go")))
			fromDeclaration := map[string]any{"uri": watch.PathURI(path("client/client.go")),
				"byteOffset": strings.Index(sourceLinkClient, "Read"), "includeDeclaration": false}
			referenceLine := func() int {
				t.Helper()
				// The sibling of the target also calls Read, but nothing selects it.
				references := callIndexedTool(t, ctx, client, indexReferences, fromDeclaration)
				c.Assert(references.Locations, qt.HasLen, 1)
				c.Assert(references.Locations[0].URI, qt.Equals, watch.PathURI(link))
				return references.Locations[0].Range.Start.Line
			}
			c.Assert(referenceLine(), qt.Equals, 4)

			refused := func(code contract.Code, arguments map[string]any) {
				t.Helper()
				result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: arguments})
				c.Assert(err, qt.IsNil)
				assertIndexedSnapshotFailure(t, result, code)
			}
			// The target has no readable name of its own.
			for _, name := range []string{"tests/ex/example_test.go", "tests/ex/sibling_test.go"} {
				refused(contract.CodePermissionDenied, map[string]any{"uri": watch.PathURI(path(name)), "byteOffset": fromLink["byteOffset"]})
			}

			edited := strings.Replace(sourceLinkExample, "func ExampleRead", "// Edited.\nfunc ExampleRead", 1)
			c.Assert(os.WriteFile(target, []byte(edited), 0o600), qt.IsNil)
			c.Assert(referenceLine(), qt.Equals, 5)
			sourceLink(t, "../tests/ex/sibling_test.go", link)
			c.Assert(referenceLine(), qt.Equals, 6)
			sourceLink(t, "../tests/ex/example_test.go", link)
			c.Assert(referenceLine(), qt.Equals, 5)

			c.Assert(os.Remove(target), qt.IsNil)
			refused(contract.CodeUnavailableRoot, fromDeclaration)
			c.Assert(os.WriteFile(target, []byte(sourceLinkExample), 0o600), qt.IsNil)
			c.Assert(referenceLine(), qt.Equals, 4)

			// The last accepted target does not let the link leave the checkout.
			writeSourceLinkFiles(t, parent, map[string]string{"foreign_test.go": sourceLinkExample})
			sourceLink(t, "../../foreign_test.go", link)
			refused(contract.CodePermissionDenied, fromDeclaration)
			c.Assert(factory.opens.Load(), qt.Equals, int32(0))
		})
	}
}

func commitSourceLinkFixture(t *testing.T, ctx context.Context, root string) {
	t.Helper()
	gitRun(t, ctx, root, "init", "-q")
	gitRun(t, ctx, root, "add", ".")
	gitRun(t, ctx, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "fixture")
}

func TestIndexedMCPRefusesSourceLinksIntoAnotherCheckout(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	root, sibling := filepath.Join(parent, "checkout"), filepath.Join(parent, "sibling")
	writeSourceLinkFixture(t, root)
	commitSourceLinkFixture(t, ctx, root)
	gitRun(t, ctx, root, "worktree", "add", "-q", "--detach", sibling)
	gitRun(t, ctx, root, "worktree", "add", "-q", "--detach", filepath.Join(root, "nested"))
	writeSourceLinkFiles(t, root, map[string]string{"clone/.git/HEAD": "ref: refs/heads/main\n", "clone/example_test.go": sourceLinkExample})
	s, factory, _ := serveIndexedFixture(t, ctx)
	sourceLinkProject(t, ctx, s, root, "git")
	selection := bridge.Selection{Root: filepath.Join(root, "client"), Indexed: true}
	link := filepath.Join(root, "client", "example_test.go")
	for name, target := range map[string]string{
		"sibling worktree": filepath.Join(sibling, "tests", "ex", "example_test.go"),
		"nested worktree":  "../nested/tests/ex/example_test.go",
		"nested clone":     "../clone/example_test.go",
		"directory":        "../tests/ex",
	} {
		t.Run(name, func(t *testing.T) {
			sourceLink(t, target, link)
			_, err := s.AttachInitialization(ctx, selection, "source-link")
			failure, ok := errors.AsType[*contract.Error](err)
			c := qt.New(t)
			c.Assert(ok, qt.IsTrue, qt.Commentf("attach: %v", err))
			c.Assert(failure.Data().Code, qt.Equals, contract.CodePermissionDenied)
		})
	}
	// A linked worktree has its own copy of the target.
	binding, err := s.AttachInitialization(ctx, bridge.Selection{Root: filepath.Join(sibling, "client"), Indexed: true}, "source-link")
	c.Assert(err, qt.IsNil)
	c.Assert(binding.Release(), qt.IsNil)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

// The selected module is now tests. It replaces client, whose directory holds
// one selected link and one link that the build does not select.
func TestIndexedMCPFollowsSourceLinksInAReplacedModule(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	writeSourceLinkFixture(t, root)
	const shared = "package client\n\nfunc Shared() int { return 3 }\n"
	const caller = "package tests\n\nimport \"example.test/client\"\n\nvar Used = client.Shared()\n"
	writeSourceLinkFiles(t, root, map[string]string{
		"shared/shared.go": shared,
		"shared/other.go":  "package unrelated\n",
		"tests/use.go":     caller,
		"tests/go.mod": "module example.test/tests\n\ngo 1.26.11\n\nrequire (\n\texample.test/api v0.0.0\n\texample.test/client v0.0.0\n)\n\n" +
			"replace (\n\texample.test/api => ../api\n\texample.test/client => ../client\n)\n",
	})
	link := filepath.Join(root, "client", "shared.go")
	sourceLink(t, "../shared/shared.go", link)
	s, factory, runtimeDir := serveIndexedFixture(t, ctx)
	sourceLinkProject(t, ctx, s, root, "none")
	client, closeClient := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: filepath.Join(root, "tests"), Indexed: true})
	defer closeClient()
	arguments := map[string]any{"uri": watch.PathURI(filepath.Join(root, "tests", "use.go")), "byteOffset": strings.Index(caller, "Shared")}
	definitionLine := func() int {
		t.Helper()
		definition := callIndexedTool(t, ctx, client, indexDefinition, arguments)
		c.Assert(definition.Locations, qt.HasLen, 1)
		c.Assert(definition.Locations[0].URI, qt.Equals, watch.PathURI(link))
		return definition.Locations[0].Range.Start.Line
	}
	c.Assert(definitionLine(), qt.Equals, 2)
	c.Assert(os.WriteFile(filepath.Join(root, "shared", "shared.go"), []byte(strings.Replace(shared, "func", "// Edited.\nfunc", 1)), 0o600), qt.IsNil)
	c.Assert(definitionLine(), qt.Equals, 3)

	writeSourceLinkFiles(t, root, map[string]string{"shared/.git": "gitdir: elsewhere\n"})
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: indexDefinition, Arguments: arguments})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, result, contract.CodePermissionDenied)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}
