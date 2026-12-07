//go:build !windows

package service

import (
	"os"
	"path/filepath"
	"testing"
)

func makePrivateStoreTestDir(dir string) error {
	return os.Mkdir(dir, 0o700) // #nosec G703 -- dir is inside the test's own temporary directory.
}

func artifactStoreDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "artifacts")
	if err := makePrivateStoreTestDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}
