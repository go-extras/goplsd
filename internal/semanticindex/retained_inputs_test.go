package semanticindex

import (
	"io/fs"
	"maps"
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestRetainedDiscoveryRejectsNewPackageAndEmbedInputs(t *testing.T) {
	root := t.TempDir()
	path := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	policy := newRetainedInputs([]packageInput{
		{Dir: root, EmbedPatterns: []string{"cue.mod/module.cue"}},
		{Dir: path("assets"), EmbedPatterns: []string{"page.md"}},
		{Dir: path("wildcard"), EmbedPatterns: []string{"*.tsx"}},
	})
	dir := watch.Fingerprint{Mode: fs.ModeDir | 0o700}
	file := watch.Fingerprint{Mode: 0o600}
	before := watch.Snapshot{Entries: map[string]watch.Fingerprint{
		path("assets"): dir, path("assets/embed.go"): file, path("frontend"): dir,
	}}
	for _, row := range []struct {
		name        string
		fingerprint watch.Fingerprint
		reuse       bool
	}{
		{"frontend/view.ts", file, true},
		{"frontend/components", dir, true},
		{"frontend/component.go", file, false},
		{"frontend/vendor", dir, false},
		{"frontend/go.mod", file, false},
		{"assets/page.md", file, false},
		{"assets/templates", dir, true},
		{"assets/PAGE.md", file, false},
		{"cue.mod", dir, false},
		{"wildcard/panel.tsx", file, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			after := watch.Snapshot{Entries: maps.Clone(before.Entries)}
			after.Entries[path(row.name)] = row.fingerprint
			changed, reusable := policy.changedSources(before, after)
			if reusable != row.reuse || len(changed) != 0 {
				t.Fatalf("reusable=%t, want %t; changed Go files: %v", reusable, row.reuse, changed)
			}
			if policy.sameInputs(before, after) != row.reuse {
				t.Fatal("equivalence disagrees with the unchanged Go input proof")
			}
		})
	}
	after := watch.Snapshot{Entries: maps.Clone(before.Entries)}
	after.Entries[path("assets/embed.go")] = watch.Fingerprint{Mode: 0o600, Size: 1}
	if policy.sameInputs(before, after) {
		t.Fatal("a Go body edit was accepted as an unchanged input")
	}
}
