package watch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSamePinnedScopeRequiresSameDirectoryIncarnation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scope")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	options := Options{ShallowRoots: []string{path}, MaxFiles: 2, MaxBytes: 10, MaxRegistrations: 1}
	first, err := Pin(options)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Pin(options)
	if err != nil || !first.SamePinnedScope(second) {
		t.Fatalf("same root did not share authority: %v", err)
	}
	if err := os.Rename(path, path+"-retired"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	replacement, err := Pin(options)
	if err != nil || first.SamePinnedScope(replacement) {
		t.Fatalf("replacement root shared the retired authority: %v", err)
	}
}
