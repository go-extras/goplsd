package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/watch"
)

// The agent starts before an editor saves in a different package. A valid
// preview must be computed and fenced again on the resulting generation.
func TestSavedPreviewAcrossSave(t *testing.T) {
	for _, test := range []struct {
		name        string
		diagnostics bool
		change      string
		second      string
		wantCalls   int
		want        contract.Code
	}{
		{name: "rename", wantCalls: 2},
		{name: "file-scoped diagnostics", diagnostics: true, wantCalls: 2},
		{name: "rename input changed", change: "input", wantCalls: 1, want: contract.CodeNotReady},
		{name: "diagnostic input changed", diagnostics: true, change: "input", wantCalls: 1, want: contract.CodeNotReady},
		{name: "target changed while computing", change: "target", wantCalls: 1, want: contract.CodeNotReady},
		{name: "configuration changed", change: "configuration", wantCalls: 1, want: contract.CodeNotReady},
		{name: "new edits", second: "diff", wantCalls: 2, want: contract.CodeNotReady},
		{name: "new target", second: "target", wantCalls: 2, want: contract.CodeNotReady},
		{name: "new diagnostic", diagnostics: true, second: "diff", wantCalls: 2, want: contract.CodeNotReady},
		{name: "two saves", second: "save", wantCalls: 2, want: contract.CodeNotReady},
		{name: "second failure", second: "error", wantCalls: 2, want: contract.CodeNotReady},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			spec := fixture(t, "preview")
			// Production roots and tool arguments use the same physical path.
			// On macOS, the temporary directory can be under the /var symlink.
			root, err := filepath.EvalSymlinks(spec.Root)
			c.Assert(err, qt.IsNil)
			spec.Root = root
			input := filepath.Join(spec.Root, "input.go")
			target := filepath.Join(spec.Root, "target.go")
			other := filepath.Join(spec.Root, "other.go")
			for _, name := range []string{input, target, other} {
				c.Assert(os.WriteFile(name, []byte("package p\nvar Old int\n"), 0o600), qt.IsNil)
			}
			save := filepath.Join(spec.Root, "data.txt")
			switch test.change {
			case "input":
				save = input
			case "target":
				save = target
			case "configuration":
				spec.ConfigurationFiles = []string{save}
			}
			params := &mcp.CallToolParams{Name: "go_rename_symbol", Arguments: map[string]any{"file": input, "symbol": "Old", "new_name": "New"}}
			if test.diagnostics {
				params = &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{other, input}}}
			}
			diff := func(path, name string) string {
				return fmt.Sprintf("--- %s\n+++ %s\n@@ -2 +2 @@\n-var Old int\n+var %s int\n", path, path, name)
			}
			original := diff(target, "New")
			if test.diagnostics {
				original = "No diagnostics."
			}
			var firstDeadline time.Time
			factory := &fakeFactory{onCall: func(ctx context.Context, _ *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
				deadline, ok := ctx.Deadline()
				if !ok {
					return nil, errors.New("missing deadline")
				}
				if firstDeadline.IsZero() {
					firstDeadline = deadline
					if err := os.WriteFile(save, []byte("updated"), 0o600); err != nil {
						return nil, err
					}
				} else {
					if !deadline.Equal(firstDeadline) {
						return nil, errors.New("preview received a fresh deadline")
					}
					switch test.second {
					case "save":
						if err := os.WriteFile(save, []byte("saved again"), 0o600); err != nil {
							return nil, err
						}
					case "diff":
						return nativeResult(diff(target, "Different")), nil
					case "target":
						return nativeResult(diff(other, "New")), nil
					case "error":
						return &mcp.CallToolResult{IsError: true}, nil
					}
				}
				return nativeResult(original), nil
			}}
			m := newTestManager(t, factory, nil)
			l := acquire(t, m, spec, "agent")
			before := l.Metadata()
			result, meta, err := l.CallTool(t.Context(), params, 0)
			if test.want != "" {
				code(t, err, test.want)
				c.Assert(result, qt.IsNil)
				c.Assert(meta.Proposal, qt.IsNil)
			} else {
				c.Assert(err, qt.IsNil)
				c.Assert(resultText(t, result), qt.Equals, original)
				c.Assert(meta.Sequence > before.Sequence, qt.IsTrue)
				c.Assert(meta.Identity, qt.Equals, l.Metadata().Identity)
				c.Assert(meta.Proposal, qt.IsNotNil)
				c.Assert(meta.Proposal.DiskRevision, qt.Equals, l.Metadata().Revision)
				c.Assert(meta.Proposal.Identity, qt.Equals, meta.Identity)
				if !test.diagnostics {
					c.Assert(meta.Proposal.Preconditions, qt.HasLen, 1)
					c.Assert(meta.Proposal.Preconditions[0].URI, qt.Equals, watch.PathURI(target))
				}
			}
			c.Assert(factory.snapshot().calls, qt.Equals, test.wantCalls)
		})
	}
}

func TestSavedPreviewGuards(t *testing.T) {
	c := qt.New(t)
	input := filepath.Join(t.TempDir(), "file.go")
	target := filepath.Join(filepath.Dir(input), "other.go")
	config := filepath.Join(filepath.Dir(input), "go.mod")
	file := watch.Fingerprint{Mode: 0o600, Digest: [32]byte{1}}
	snapshot := func() watch.Snapshot {
		return watch.Snapshot{Revision: "before", Entries: map[string]watch.Fingerprint{input: file, target: file, config: file}}
	}
	identity := contract.Identity{ContextID: "project", BackendEpoch: 1, Generation: 1}
	proposed := &editguard.Proposal{Identity: identity, ProfileKey: "profile", OriginClient: "reader", DiskRevision: "before",
		Preconditions: []editguard.Precondition{{URI: watch.PathURI(target), Exists: true, SHA256: "bound"}}}
	args, err := json.Marshal(map[string]string{"file": input, "symbol": "A", "new_name": "B"})
	c.Assert(err, qt.IsNil)
	result := nativeResult("preview")
	preview := capturePreview("go_rename_symbol", args, snapshot(), proposed, result)
	c.Assert(preview, qt.IsNotNil)
	policy := editguard.Policy{Identity: identity, ProfileKey: proposed.ProfileKey, OriginClient: proposed.OriginClient, DiskRevision: "after"}
	policy.Identity.Generation++
	policy.Snapshot = snapshot()
	policy.Snapshot.Revision = policy.DiskRevision
	listed := []string{config}
	c.Assert(preview.compatible(policy, args, listed), qt.IsTrue)
	c.Assert(preview.compatible(policy, nil, listed), qt.IsFalse)
	for _, test := range []struct {
		name   string
		modify func(*editguard.Policy)
	}{
		{"different backend", func(p *editguard.Policy) { p.Identity.BackendEpoch++ }},
		{"different profile", func(p *editguard.Policy) { p.ProfileKey = "other" }},
		{"different origin", func(p *editguard.Policy) { p.OriginClient = "other" }},
		{"different checkout", func(p *editguard.Policy) { p.Identity.ContextID = "other" }},
		{"same generation", func(p *editguard.Policy) { p.Identity.Generation-- }},
		{"same revision", func(p *editguard.Policy) { p.DiskRevision = "before" }},
		{"removed target", func(p *editguard.Policy) { delete(p.Snapshot.Entries, target) }},
		{"changed target", func(p *editguard.Policy) { f := file; f.Digest[0]++; p.Snapshot.Entries[target] = f }},
		{"new configuration", func(p *editguard.Policy) { delete(p.Snapshot.Entries, config) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			modified := policy
			modified.Snapshot = snapshot()
			modified.Snapshot.Revision = modified.DiskRevision
			test.modify(&modified)
			qt.New(t).Assert(preview.compatible(modified, args, listed), qt.IsFalse)
		})
	}
	changed := *proposed
	changed.Preconditions = []editguard.Precondition{{URI: watch.PathURI(target), Exists: true, SHA256: "new"}}
	c.Assert(preview.identical(&changed, result), qt.IsFalse)
	changed.Preconditions[0].Exists = false
	c.Assert(capturePreview("go_rename_symbol", args, snapshot(), &changed, result), qt.IsNil)
	c.Assert(capturePreview("go_file_diagnostics", args, snapshot(), proposed, result), qt.IsNil)
}
