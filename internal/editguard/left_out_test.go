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

// A replace directive can select a module of another repository inside the
// checkout. The project reads it, but only its own repositories are edited.
func TestEditInAnotherRepositoryIsRefused(t *testing.T) {
	c := qt.New(t)
	root := reviewRoot(t)
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	for name, content := range map[string]string{
		"app/go.mod": "", "app/main.go": "package before\n", "shared/go.mod": "", "shared/a.go": "package before\n",
		"app/third/.git/HEAD": "", "app/third/a.go": "package before\n",
		"clone/.git/HEAD": "", "clone/go.mod": "", "clone/pkg/a.go": "package before\n",
		"submodule/.git": "gitdir: ../.git/modules/submodule\n", "submodule/deep/go.mod": "", "submodule/deep/a.go": "package before\n",
		"used/.git/HEAD": "", "used/mod/go.mod": "", "used/mod/a.go": "package before\n", "used/lib/go.mod": "", "used/lib/a.go": "package before\n",
	} {
		c.Assert(os.MkdirAll(filepath.Dir(in(name)), 0o700), qt.IsNil)
		write(t, in(name), content)
	}
	validate := func(file string, editRoots ...string) error {
		snapshot, err := watch.Scan(t.Context(), watch.Options{Roots: []string{in("app"), in("shared"), in("clone"), in("submodule/deep"), in("used/mod"), in("used/lib")},
			IdentityRoots: append(editRoots, root), MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 100})
		c.Assert(err, qt.IsNil)
		policy := Policy{Identity: contract.Identity{ContextID: "context", BackendEpoch: 1, Generation: 2}, ProfileKey: "profile",
			OriginClient: "client", DiskRevision: snapshot.Revision, ReadRoots: []string{root}, EditRoots: append(editRoots, root),
			ModuleRoots: []string{in("app"), in("used/mod")}, Snapshot: snapshot, MaxBytes: 1 << 20, MaxFiles: 1000}
		_, err = ResolveReadURI(policy, watch.PathURI(in(file)))
		c.Assert(err, qt.IsNil, qt.Commentf("reading %s", file))
		raw := `{"documentChanges":[{"textDocument":{"uri":"` + watch.PathURI(in(file)) + `","version":null},"edits":[{"range":{"start":{"line":0,"character":8},"end":{"line":0,"character":14}},"newText":"after"}]}]}`
		_, err = ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(raw), nil)
		return err
	}
	for _, file := range []string{"app/main.go", "app/third/a.go", "shared/a.go", "used/mod/a.go", "used/lib/a.go"} {
		c.Check(validate(file), qt.IsNil, qt.Commentf(file))
	}
	for file, repository := range map[string]string{"clone/pkg/a.go": "clone", "submodule/deep/a.go": "submodule"} {
		err := validate(file)
		assertCode(t, err, contract.CodePermissionDenied)
		c.Check(err, qt.ErrorMatches, `(?s).*Git repository in .*`+repository+`.*permittedEditRoots.*`)
		c.Check(validate(file, in(repository)), qt.IsNil)
	}
	requireSymlink(t, in("clone/pkg"), in("alias"))
	c.Check(validate("alias/a.go"), qt.ErrorMatches, `(?s).*Git repository in .*clone.*`)
}
