//go:build !windows

package artifactstore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func makePrivateStoreTestDir(dir string) error {
	return os.Mkdir(dir, 0o700) // #nosec G703 -- dir is inside the test's own temporary directory.
}

func privateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if err := makePrivateStoreTestDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOpenRefusesAPublicDirectory(t *testing.T) {
	dir := privateDir(t)
	if err := os.Chmod(dir, 0o755); err != nil { // #nosec G302 -- the test makes the directory public on purpose.
		t.Fatal(err)
	}
	if store, err := Open(t.Context(), dir, "build"); store != nil || !errors.Is(err, errNotPrivate) {
		t.Fatalf("Open(public directory) = %v, %v", store != nil, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("Open created %d entries in a public directory: %v", len(entries), err)
	}
}
