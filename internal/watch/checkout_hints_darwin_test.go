//go:build darwin

package watch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDarwinCheckoutHintsShareSiblingStream(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	open := func(name string) *darwinCheckoutHints {
		root := filepath.Join(parent, name)
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		options, err := Pin(testOptions(root))
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := Scan(t.Context(), options)
		if err != nil {
			t.Fatal(err)
		}
		hints, err := OpenCheckoutHints(t.Context(), root, snapshot, options)
		if err != nil {
			t.Fatal(err)
		}
		result, ok := hints.(*darwinCheckoutHints)
		if !ok {
			t.Fatalf("checkout hints have type %T", hints)
		}
		return result
	}

	first := open("first")
	second := open("second")
	if first.group != second.group || first.group.root != parent {
		t.Fatalf("sibling worktrees did not share their parent stream: %q, %q", first.group.root, second.group.root)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second.group.mu.Lock()
	members := len(second.group.members)
	second.group.mu.Unlock()
	if members != 1 {
		t.Fatalf("closing one subscriber retained %d members", members)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	darwinHintGroups.Lock()
	_, retained := darwinHintGroups.groups[parent]
	darwinHintGroups.Unlock()
	if retained {
		t.Fatal("last subscriber retained the shared stream")
	}
}
