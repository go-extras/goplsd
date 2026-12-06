//go:build !windows

package service

import (
	"os"
	"path/filepath"
	"testing"
)

func artifactStoreDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "artifacts")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}
