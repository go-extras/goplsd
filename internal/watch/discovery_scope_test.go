package watch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPinnedDiscoveryScopeRequiresSameSelectionAndRoot(t *testing.T) {
	outer := t.TempDir()
	root := filepath.Join(outer, "shared")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	pin := func() Options {
		t.Helper()
		options, err := Pin(Options{ShallowRoots: []string{root}, MaxFiles: 10, MaxBytes: 1024, MaxRegistrations: 1})
		if err != nil {
			t.Fatal(err)
		}
		return options
	}
	selected := filepath.Join(root, "file.go")
	second := filepath.Join(root, "second.go")
	original := pin().WithUnselectedGoHeaders([]string{selected, second})
	fixed := original.FixGoHeaders(Snapshot{})
	if !pin().WithUnselectedGoHeaders([]string{second, selected, second}).SamePinnedDiscoveryScope(fixed) {
		t.Fatal("equivalent selected paths lost the same scope")
	}
	if pin().WithUnselectedGoHeaders([]string{selected}).SamePinnedDiscoveryScope(fixed) {
		t.Fatal("a different selected file set could reuse a fixed header policy")
	}
	if err := os.Rename(root, filepath.Join(outer, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if pin().WithUnselectedGoHeaders([]string{selected, second}).SamePinnedDiscoveryScope(fixed) {
		t.Fatal("replacement root could reuse the original scope")
	}
}
