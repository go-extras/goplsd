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

// The inventory does not watch these directories, so an answer about one of
// their files could be older than the file.
func TestToolArgumentInALeftOutDirectoryIsRefused(t *testing.T) {
	c := qt.New(t)
	root := reviewRoot(t)
	hidden, other := filepath.Join(root, ".cache"), filepath.Join(root, "other")
	for _, directory := range []string{hidden, other} {
		c.Assert(os.Mkdir(directory, 0o700), qt.IsNil)
		write(t, filepath.Join(directory, "a.go"), "package a\n")
	}
	write(t, filepath.Join(other, ".git"), "gitdir: /repository/.git/worktrees/other\n")
	write(t, filepath.Join(root, "main.go"), "package main\n")
	policy := func(filters ...string) Policy {
		snapshot, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, FilterRoot: root, Filters: filters,
			MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
		c.Assert(err, qt.IsNil)
		return Policy{Identity: contract.Identity{ContextID: "context", BackendEpoch: 1, Generation: 2}, ProfileKey: "profile",
			OriginClient: "client", DiskRevision: snapshot.Revision, ReadRoots: []string{root}, EditRoots: []string{root},
			Snapshot: snapshot, MaxBytes: 1 << 20, MaxFiles: 1000}
	}
	for _, file := range []string{filepath.Join(hidden, "a.go"), filepath.Join(hidden, "new.go"), filepath.Join(other, "a.go")} {
		for tool, arguments := range map[string]map[string]any{
			"go_file_context":  {"file": file},
			"go_rename_symbol": {"file": file},
			"go_diagnostics":   {"files": []string{file}},
			"go_references":    {"location": map[string]any{"uri": watch.PathURI(file)}},
		} {
			_, err := PrepareArguments(policy(), tool, arguments)
			assertCode(t, err, contract.CodePermissionDenied)
			c.Assert(err, qt.ErrorMatches, `.*leaves out.*directoryFilters`)
		}
	}
	for _, file := range []string{filepath.Join(root, "main.go"), filepath.Join(root, "new.go")} {
		_, err := PrepareArguments(policy(), "go_file_context", map[string]any{"file": file})
		c.Assert(err, qt.IsNil)
	}
	// A proposal for a new file is no exception.
	for _, test := range []struct {
		name    string
		allowed bool
	}{{".cache/new.go", false}, {"new.go", true}} {
		raw := `{"documentChanges":[{"kind":"create","uri":"` + watch.PathURI(filepath.Join(root, filepath.FromSlash(test.name))) + `"}]}`
		_, err := ValidateWorkspaceEdit(t.Context(), policy(), json.RawMessage(raw), nil)
		if test.allowed {
			c.Assert(err, qt.IsNil)
			continue
		}
		assertCode(t, err, contract.CodePermissionDenied)
	}
	_, err := PrepareArguments(policy("+.cache"), "go_file_context", map[string]any{"file": filepath.Join(hidden, "a.go")})
	c.Assert(err, qt.IsNil)

	// An editor shows its own copy of the document.
	_, err = ResolveReadURI(policy(), watch.PathURI(filepath.Join(hidden, "a.go")))
	c.Assert(err, qt.IsNil)
}

// Worktrees in hidden directories are not among the excluded roots, and the
// edit roots can reach further than the inventory. Another checkout stays out
// of reach in both cases, for an open document as well.
func TestLinkedWorktreeInAHiddenDirectoryIsRefused(t *testing.T) {
	c := qt.New(t)
	root := reviewRoot(t)
	module := filepath.Join(root, "module")
	worktree := filepath.Join(root, ".claude", "worktrees", "agent")
	c.Assert(os.MkdirAll(filepath.Join(worktree, "pkg"), 0o700), qt.IsNil)
	c.Assert(os.Mkdir(module, 0o700), qt.IsNil)
	write(t, filepath.Join(worktree, ".git"), "gitdir: /repository/.git/worktrees/agent\n")
	for _, file := range []string{filepath.Join(worktree, "pkg", "a.go"), filepath.Join(module, "main.go"), filepath.Join(root, "main.go")} {
		write(t, file, "package before\n")
	}
	for _, readRoot := range []string{root, module} {
		snapshot, err := watch.Scan(t.Context(), watch.Options{Roots: []string{readRoot}, IdentityRoots: []string{root},
			MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
		c.Assert(err, qt.IsNil)
		policy := Policy{Identity: contract.Identity{ContextID: "context", BackendEpoch: 1, Generation: 2}, ProfileKey: "profile",
			OriginClient: "client", DiskRevision: snapshot.Revision, ReadRoots: []string{readRoot}, EditRoots: []string{root},
			Snapshot: snapshot, MaxBytes: 1 << 20, MaxFiles: 1000}
		for _, name := range []string{"a.go", "new.go", filepath.Join("new", "new.go")} {
			file := filepath.Join(worktree, "pkg", name)
			_, err := ResolveReadURI(policy, watch.PathURI(file))
			assertCode(t, err, contract.CodePermissionDenied)
			raw := `{"documentChanges":[{"kind":"create","uri":"` + watch.PathURI(file) + `"}]}`
			_, err = ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(raw), nil)
			assertCode(t, err, contract.CodePermissionDenied)
		}
		_, err = ResolveReadURI(policy, watch.PathURI(filepath.Join(module, "new.go")))
		c.Assert(err, qt.IsNil)
	}
}
