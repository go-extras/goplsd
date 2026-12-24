package editguard

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	qt.New(t).Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
}
func policyFor(t *testing.T, roots ...string) Policy {
	t.Helper()
	snapshot, err := watch.Scan(t.Context(), watch.Options{Roots: roots, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
	qt.New(t).Assert(err, qt.IsNil)
	return Policy{Identity: contract.Identity{ContextID: "context", BackendEpoch: 1, Generation: 2}, ProfileKey: "profile", OriginClient: "client", DiskRevision: snapshot.Revision, ReadRoots: roots, EditRoots: roots[:1], Snapshot: snapshot, MaxBytes: 1 << 20, MaxFiles: 1000}
}
func assertCode(t *testing.T, err error, code contract.Code) {
	t.Helper()
	failure, ok := errors.AsType[*contract.Error](err)
	c := qt.New(t)
	c.Assert(ok, qt.IsTrue, qt.Commentf("error: %v", err))
	c.Assert(failure.Data().Code, qt.Equals, code)
}
func native(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
func diff(path string) string {
	return fmt.Sprintf("The following changes are necessary to rename the symbol:\n--- %s\n+++ %s\n@@ -1 +1 @@\n-package before\n+package after\n\n", path, path)
}

func TestNativeAuditCoversPinnedDefaultAndOptionalTools(t *testing.T) {
	c := qt.New(t)
	// Source: gopls/v0.24.0 internal/mcp/mcp.go addToolByName. Optional
	// entries remain audited even when a profile disables them in the catalog.
	// go_call_hierarchy and go_symbol_source are only in the embedded core.
	want := []string{"go_call_hierarchy", "go_context", "go_diagnostics", "go_file_context", "go_file_diagnostics", "go_file_metadata", "go_package_api", "go_references", "go_rename_symbol", "go_search", "go_symbol_references", "go_symbol_source", "go_vulncheck", "go_workspace"}
	var got []string
	for name := range NativeAudit() {
		got = append(got, name)
		effect, err := Classify(name)
		if name == "go_vulncheck" {
			c.Assert(effect, qt.Equals, DeniedSubprocess)
			assertCode(t, err, contract.CodePermissionDenied)
		} else {
			c.Assert(err, qt.IsNil)
		}
	}
	slices.Sort(got)
	c.Assert(got, qt.DeepEquals, want)
	_, err := Classify("go_future_write")
	assertCode(t, err, contract.CodeUnsupportedBackend)
	audit := NativeAudit()
	audit["go_vulncheck"] = ReadOnly
	_, err = Classify("go_vulncheck")
	assertCode(t, err, contract.CodePermissionDenied)
}

func TestNativeProposalPreservesTextAndBindsDiskContent(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	path := filepath.Join(root, "a.go")
	write(t, path, "package before\n")
	policy := policyFor(t, root)
	result := native(diff(path))
	before, err := json.Marshal(result)
	c.Assert(err, qt.IsNil)
	proposal, err := ValidateNative(t.Context(), policy, "go_rename_symbol", result)
	c.Assert(err, qt.IsNil)
	c.Assert(proposal.Identity, qt.Equals, policy.Identity)
	c.Assert(proposal.ProfileKey, qt.Equals, policy.ProfileKey)
	c.Assert(proposal.OriginClient, qt.Equals, policy.OriginClient)
	c.Assert(proposal.DiskRevision, qt.Equals, policy.DiskRevision)
	c.Assert(proposal.Preconditions, qt.HasLen, 1)
	c.Assert(proposal.Preconditions[0].SHA256, qt.HasLen, 64)
	after, err := json.Marshal(result)
	c.Assert(err, qt.IsNil)
	c.Assert(after, qt.DeepEquals, before)
	// #nosec G304 -- Read the test-owned file to prove validation did not modify it.
	content, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	c.Assert(string(content), qt.Equals, "package before\n")
	write(t, path, "package concurrent\n")
	_, err = ValidateNative(t.Context(), policy, "go_rename_symbol", result)
	assertCode(t, err, contract.CodeNotReady)
}

func TestNativeRejectsWholeProposalForSiblingExternalOrNestedEdits(t *testing.T) {
	c := qt.New(t)
	root, external, sibling := t.TempDir(), t.TempDir(), t.TempDir()
	for _, directory := range []string{root, external, sibling} {
		write(t, filepath.Join(directory, "a.go"), "package before\n")
	}
	c.Assert(os.Mkdir(filepath.Join(root, "child"), 0o700), qt.IsNil)
	write(t, filepath.Join(root, "child", "a.go"), "package before\n")
	policy := policyFor(t, root, external)
	policy.ExcludedRoots = []string{filepath.Join(root, "child")}
	for _, path := range []string{filepath.Join(external, "a.go"), filepath.Join(sibling, "a.go"), filepath.Join(root, "child", "a.go")} {
		proposal, err := ValidateNative(t.Context(), policy, "go_rename_symbol", native(diff(filepath.Join(root, "a.go"))+diff(path)))
		assertCode(t, err, contract.CodePermissionDenied)
		c.Assert(proposal, qt.IsNil)
	}
	policy.EditRoots = append(policy.EditRoots, external)
	_, err := ValidateNative(t.Context(), policy, "go_file_diagnostics", native("Fix:\n"+diff(filepath.Join(external, "a.go"))))
	c.Assert(err, qt.IsNil)
}

func TestDiffHunkHeadersCannotHideEscapingTargets(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	path := filepath.Join(root, "a.go")
	write(t, path, "-- /foreign/not-a-header\n")
	policy := policyFor(t, root)
	text := fmt.Sprintf("--- %s\n+++ %s\n@@ -1 +1 @@\n--- /foreign/not-a-header\n+safe\n", path, path)
	_, err := ValidateNative(t.Context(), policy, "go_rename_symbol", native(text))
	c.Assert(err, qt.IsNil)
	for _, text := range []string{"+++ /foreign/a.go\n", fmt.Sprintf("--- %s\n+++ /foreign/a.go\n", path), fmt.Sprintf("--- %s\n+++ %s\n@@ -999999999999999999999,999999999999999999999 +1 @@\n", path, path), fmt.Sprintf("--- %s\n+++ %s\n@@ -2 +2 @@\n", path, path)} {
		_, err := ValidateNative(t.Context(), policy, "go_rename_symbol", native(text))
		c.Assert(err, qt.IsNotNil)
	}
}

func TestWorkspaceEditsVersionsRangesAndResourceBoundaries(t *testing.T) {
	c := qt.New(t)
	root, sibling := t.TempDir(), t.TempDir()
	path := filepath.Join(root, "a.go")
	write(t, path, "package p\n// 😀\n")
	policy := policyFor(t, root)
	uri := watch.PathURI(path)
	versioned := fmt.Sprintf(`{"documentChanges":[{"textDocument":{"uri":%q,"version":4},"edits":[{"range":{"start":{"line":1,"character":3},"end":{"line":1,"character":5}},"newText":"ok"}]}]}`, uri)
	_, err := ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(versioned), nil)
	assertCode(t, err, contract.CodeConflict)
	proposal, err := ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(versioned), map[string]Document{uri: {Version: 4, Content: []byte("package overlay\n// 😀\n")}})
	c.Assert(err, qt.IsNil)
	c.Assert(*proposal.Preconditions[0].Version, qt.Equals, int32(4))
	// Version 0 is how gopls marks a file without an editor buffer: the
	// edit is checked against disk content and records its digest.
	disk := strings.Replace(versioned, `"version":4`, `"version":0`, 1)
	proposal, err = ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(disk), nil)
	c.Assert(err, qt.IsNil)
	c.Assert(proposal.Preconditions, qt.HasLen, 1)
	c.Assert(proposal.Preconditions[0].Version, qt.IsNil)
	c.Assert(proposal.Preconditions[0].SHA256, qt.Not(qt.Equals), "")
	_, err = ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(disk), map[string]Document{uri: {Version: 4, Content: []byte("package overlay\n// 😀\n")}})
	assertCode(t, err, contract.CodeConflict)
	invalidRange := fmt.Sprintf(`{"changes":{%q:[{"range":{"start":{"line":1,"character":4},"end":{"line":1,"character":5}},"newText":"bad"}]}}`, uri)
	_, err = ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(invalidRange), nil)
	assertCode(t, err, contract.CodeInvalidConfiguration)
	rename := fmt.Sprintf(`{"documentChanges":[{"kind":"rename","oldUri":%q,"newUri":%q}]}`, uri, watch.PathURI(filepath.Join(root, "renamed.go")))
	proposal, err = ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(rename), nil)
	c.Assert(err, qt.IsNil)
	c.Assert(proposal.Preconditions, qt.HasLen, 2)
	escape := fmt.Sprintf(`{"documentChanges":[{"kind":"rename","oldUri":%q,"newUri":%q}]}`, uri, watch.PathURI(filepath.Join(sibling, "renamed.go")))
	proposal, err = ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(escape), nil)
	assertCode(t, err, contract.CodePermissionDenied)
	c.Assert(proposal, qt.IsNil)
	// #nosec G304 -- Read the test-owned file to prove a rejected resource operation did not modify it.
	content, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	c.Assert(string(content), qt.Equals, "package p\n// 😀\n")
}

func TestSymlinksURITraversalAliasesAndMalformedEditsFailClosed(t *testing.T) {
	c := qt.New(t)
	root, outside := t.TempDir(), t.TempDir()
	path := filepath.Join(root, "a.go")
	write(t, path, "package before\n")
	write(t, filepath.Join(outside, "outside.go"), "package outside\n")
	policy := policyFor(t, root)
	t.Run("symlink escape", func(t *testing.T) {
		c := qt.New(t)
		requireSymlink(t, outside, filepath.Join(root, "escape"))
		path := filepath.Join(root, "escape", "outside.go")
		raw := fmt.Sprintf(`{"documentChanges":[{"kind":"create","uri":%q}]}`, watch.PathURI(path))
		_, err := ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(raw), nil)
		c.Assert(err, qt.IsNotNil)
		args := map[string]any{"file": path, "symbol": "X", "new_name": "Y"}
		assertCode(t, ValidateArguments(policy, "go_rename_symbol", args), contract.CodePermissionDenied)
	})
	for _, uri := range []string{"https://example/a.go", watch.PathURI(root) + "/%2e%2e/foreign.go"} {
		raw := fmt.Sprintf(`{"documentChanges":[{"kind":"create","uri":%q}]}`, uri)
		_, err := ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(raw), nil)
		c.Assert(err, qt.IsNotNil)
	}
	for _, raw := range []string{`{"changes":{},"changes":{}}`, `{"documentChanges":[{"kind":"future"}]}`, `{"changes":{},"unknown":"ignored"}`, `{"documentChanges":[{"kind":"create","uri":"file:///tmp/a","command":"execute"}]}`} {
		proposal, err := ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(raw), nil)
		c.Assert(err, qt.IsNotNil)
		c.Assert(proposal, qt.IsNil)
	}
	assertCode(t, ValidateArguments(policy, "go_vulncheck", map[string]any{}), contract.CodePermissionDenied)
}

// Agents give relative paths and file URIs too. They stay within the project
// like any other path.
func TestArgumentsAcceptRelativePathsAndFileURIs(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.Mkdir(filepath.Join(root, "pkg dir"), 0o700), qt.IsNil)
	path := filepath.Join(root, "pkg dir", "a.go")
	write(t, path, "package before\n")
	policy := policyFor(t, root)
	policy.Root = root
	for _, name := range []string{path, "pkg dir/a.go", "./pkg dir/../pkg dir/a.go", watch.PathURI(path)} {
		for tool, arguments := range map[string]map[string]any{
			"go_file_context":  {"file": name},
			"go_rename_symbol": {"file": name, "symbol": "X", "new_name": "Y"},
			"go_diagnostics":   {"files": []string{name}},
		} {
			prepared, err := PrepareArguments(policy, tool, arguments)
			c.Assert(err, qt.IsNil, qt.Commentf("%s %s", tool, name))
			var got struct {
				File  string
				Files []string
			}
			c.Assert(json.Unmarshal(prepared, &got), qt.IsNil)
			c.Assert(append(got.Files, got.File)[0], qt.Equals, path)
		}
	}
	for _, name := range []string{"../a.go", filepath.Join(filepath.Dir(root), "a.go"), watch.PathURI(filepath.Dir(root)) + "/a.go"} {
		err := ValidateArguments(policy, "go_file_context", map[string]any{"file": name})
		assertCode(t, err, contract.CodePermissionDenied)
		c.Assert(err, qt.ErrorMatches, ".*the file is outside this Go project.*", qt.Commentf("%s", name))
	}
}

func requireSymlink(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skip("Windows symlink privilege is unavailable")
	}
	qt.New(t).Assert(err, qt.IsNil)
}

func TestResourceCreationCannotReuseMissingExcludedRoot(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	path := filepath.Join(root, "excluded-checkout")
	policy := policyFor(t, root)
	policy.ExcludedRoots = []string{path}
	raw := fmt.Sprintf(`{"documentChanges":[{"kind":"create","uri":%q}]}`, watch.PathURI(path))
	proposal, err := ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(raw), nil)
	c.Assert(proposal, qt.IsNil)
	assertCode(t, err, contract.CodePermissionDenied)
}

func TestAncestorAliasPreservesRootAndCheckoutBoundaries(t *testing.T) {
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	physical := filepath.Join(base, "physical")
	alias := filepath.Join(base, "alias")
	root := filepath.Join(physical, "checkout")
	outside := filepath.Join(physical, "sibling")
	nested := filepath.Join(root, "worktrees", "child")
	ignored := filepath.Join(root, ".worktrees", "child")
	for _, directory := range []string{root, outside, nested, ignored} {
		c.Assert(os.MkdirAll(directory, 0o700), qt.IsNil)
		write(t, filepath.Join(directory, "a.go"), "package before\n")
	}
	requireSymlink(t, physical, alias)
	policy := policyFor(t, root)
	policy.ExcludedRoots = []string{nested, ignored}
	// Model macOS's /var -> /private/var alias above the selected checkout.
	aliasedRoot := filepath.Join(alias, "checkout")
	for _, path := range []string{filepath.Join(root, "a.go"), filepath.Join(aliasedRoot, "a.go")} {
		for _, tool := range []string{"go_file_context", "go_rename_symbol"} {
			c.Check(ValidateArguments(policy, tool, map[string]any{"file": path}), qt.IsNil, qt.Commentf("tool=%s path=%s", tool, path))
		}
	}
	proposal, err := ValidateNative(t.Context(), policy, "go_rename_symbol", native(diff(filepath.Join(aliasedRoot, "a.go"))))
	c.Assert(err, qt.IsNil)
	c.Assert(proposal.Preconditions, qt.HasLen, 1)
	c.Assert(proposal.Preconditions[0].URI, qt.Equals, watch.PathURI(filepath.Join(root, "a.go")))

	// Add links after the snapshot to avoid making the inventory follow cycles.
	requireSymlink(t, outside, filepath.Join(root, "escape"))
	requireSymlink(t, root, filepath.Join(nested, "back"))
	requireSymlink(t, filepath.Join(root, "a.go"), filepath.Join(outside, "inward.go"))
	for _, path := range []string{
		filepath.Join(nested, "a.go"),
		filepath.Join(aliasedRoot, "worktrees", "child", "a.go"),
		filepath.Join(aliasedRoot, ".worktrees", "child", "a.go"),
		filepath.Join(aliasedRoot, "escape", "a.go"),
		filepath.Join(aliasedRoot, "worktrees", "child", "back", "a.go"),
		filepath.Join(alias, "sibling", "inward.go"),
	} {
		for _, tool := range []string{"go_file_context", "go_rename_symbol"} {
			assertCode(t, ValidateArguments(policy, tool, map[string]any{"file": path}), contract.CodePermissionDenied)
		}
	}
	for _, test := range []struct {
		path    string
		allowed bool
	}{{filepath.Join(aliasedRoot, "new.go"), true}, {filepath.Join(aliasedRoot, "escape", "new.go"), false}} {
		operation := fmt.Sprintf(`{"documentChanges":[{"kind":"create","uri":%q}]}`, watch.PathURI(test.path))
		_, err := ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(operation), nil)
		if test.allowed {
			c.Assert(err, qt.IsNil)
		} else {
			assertCode(t, err, contract.CodePermissionDenied)
		}
	}
}
