package editguard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

// The edit roots cover the whole checkout, as they do by default. The read
// root is one module whose file link names a file of another directory.
func linkedFilePolicy(t *testing.T) (policy Policy, link, target string) {
	t.Helper()
	c := qt.New(t)
	checkout := reviewRoot(t)
	module := filepath.Join(checkout, "module")
	link, target = filepath.Join(module, "shared.go"), filepath.Join(checkout, "shared", "shared.go")
	c.Assert(os.Mkdir(module, 0o700), qt.IsNil)
	c.Assert(os.Mkdir(filepath.Dir(target), 0o700), qt.IsNil)
	write(t, filepath.Join(module, "own.go"), "package before\n")
	write(t, target, "package before\n")
	write(t, filepath.Join(checkout, "shared", "sibling.go"), "package before\n")
	requireSymlink(t, filepath.FromSlash("../shared/shared.go"), link)
	snapshot, err := watch.Scan(t.Context(), watch.Options{Roots: []string{module}, IdentityRoots: []string{checkout},
		LinkRoot: checkout, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	return Policy{Identity: contract.Identity{ContextID: "context", BackendEpoch: 1, Generation: 2}, ProfileKey: "profile",
		OriginClient: "client", DiskRevision: snapshot.Revision, ReadRoots: []string{module}, EditRoots: []string{checkout},
		Snapshot: snapshot, MaxBytes: 1 << 20, MaxFiles: 1000}, link, target
}

func TestLinkedFileIsReadUnderItsLinkName(t *testing.T) {
	c := qt.New(t)
	policy, link, target := linkedFilePolicy(t)
	path, content, err := ReadSavedURI(t.Context(), policy, watch.PathURI(link))
	c.Assert(err, qt.IsNil)
	c.Assert(path, qt.Equals, link)
	c.Assert(string(content), qt.Equals, "package before\n")
	for _, resolve := range []func(Policy, string) (string, error){ResolveReadURI, ResolveSavedReadURI} {
		path, err = resolve(policy, watch.PathURI(link))
		c.Assert(err, qt.IsNil)
		c.Assert(path, qt.Equals, link)
		for _, name := range []string{target, filepath.Join(filepath.Dir(target), "sibling.go"), filepath.Dir(target)} {
			_, err = resolve(policy, watch.PathURI(name))
			assertCode(t, err, contract.CodePermissionDenied)
		}
	}
	prepared, err := PrepareArguments(policy, "go_file_context", map[string]any{"file": link})
	c.Assert(err, qt.IsNil)
	var arguments map[string]string
	c.Assert(json.Unmarshal(prepared, &arguments), qt.IsNil)
	c.Assert(arguments["file"], qt.Equals, link)

	small := policy
	small.MaxBytes = len("package before\n") - 1
	_, _, err = ReadSavedURI(t.Context(), small, watch.PathURI(link))
	assertCode(t, err, contract.CodeResourceExhausted)
	write(t, target, "package after\n")
	_, _, err = ReadSavedURI(t.Context(), policy, watch.PathURI(link))
	assertCode(t, err, contract.CodeNotReady)

	// The policy covers the target that its inventory saw, not a later one.
	c.Assert(os.Remove(link), qt.IsNil)
	requireSymlink(t, filepath.FromSlash("../shared/sibling.go"), link)
	_, _, err = ReadSavedURI(t.Context(), policy, watch.PathURI(link))
	assertCode(t, err, contract.CodeNotReady)
	_, err = ResolveReadURI(policy, watch.PathURI(link))
	assertCode(t, err, contract.CodeNotReady)

	// This also holds when the later target is in a read root.
	c.Assert(os.Remove(link), qt.IsNil)
	requireSymlink(t, "own.go", link)
	_, err = ResolveReadURI(policy, watch.PathURI(link))
	assertCode(t, err, contract.CodeNotReady)
}

func TestLinkedFileHasNoEditAuthority(t *testing.T) {
	c := qt.New(t)
	policy, link, target := linkedFilePolicy(t)
	own := filepath.Join(filepath.Dir(link), "own.go")
	edit := func(path string, version any) json.RawMessage {
		return documentChanges(t, textChange(watch.PathURI(path), version, replaceRange(0, 8, 0, 14, "after")))
	}
	_, err := ValidateWorkspaceEdit(t.Context(), policy, edit(own, nil), nil)
	c.Assert(err, qt.IsNil)
	for _, path := range []string{link, target} {
		_, err = ValidateWorkspaceEdit(t.Context(), policy, edit(path, nil), nil)
		assertCode(t, err, contract.CodePermissionDenied)
		// An open buffer needs no disk check, so the path alone must refuse it.
		uri := watch.PathURI(path)
		documents := map[string]Document{uri: {URI: uri, Version: 1, Content: []byte("package before\n")}}
		_, err = ValidateWorkspaceEdit(t.Context(), policy, edit(path, 1), documents)
		assertCode(t, err, contract.CodePermissionDenied)

		_, err = ValidateNativeDocuments(t.Context(), policy, "go_rename_symbol", native(diff(path)), documents)
		assertCode(t, err, contract.CodePermissionDenied)
		_, err = PrepareArguments(policy, "go_rename_symbol", map[string]any{"file": path, "symbol": "before", "new_name": "after"})
		assertCode(t, err, contract.CodePermissionDenied)
	}
	// One refused file refuses the whole proposal.
	_, err = ValidateNative(t.Context(), policy, "go_rename_symbol", native(diff(own)+diff(link)))
	assertCode(t, err, contract.CodePermissionDenied)
	for _, operation := range []map[string]any{
		{"kind": "delete", "uri": watch.PathURI(target)},
		{"kind": "rename", "oldUri": watch.PathURI(target), "newUri": watch.PathURI(filepath.Join(filepath.Dir(target), "new.go"))},
		{"kind": "rename", "oldUri": watch.PathURI(own), "newUri": watch.PathURI(target), "options": map[string]any{"overwrite": true}},
		{"kind": "create", "uri": watch.PathURI(target), "options": map[string]any{"overwrite": true}},
	} {
		_, err = ValidateWorkspaceEdit(t.Context(), policy, documentChanges(t, operation), nil)
		assertCode(t, err, contract.CodePermissionDenied)
	}
	for _, operation := range []map[string]any{
		{"kind": "delete", "uri": watch.PathURI(link)},
		{"kind": "create", "uri": watch.PathURI(link), "options": map[string]any{"overwrite": true}},
	} {
		_, err = ValidateWorkspaceEdit(t.Context(), policy, documentChanges(t, operation), nil)
		assertCode(t, err, contract.CodeUnsupportedBackend)
	}

	// The link keeps the refusal after it names an editable file.
	c.Assert(os.Remove(link), qt.IsNil)
	requireSymlink(t, "own.go", link)
	_, err = ValidateWorkspaceEdit(t.Context(), policy, edit(link, nil), nil)
	assertCode(t, err, contract.CodePermissionDenied)
}
