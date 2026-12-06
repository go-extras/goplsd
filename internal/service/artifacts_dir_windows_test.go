package service

import (
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/ownerfs"
)

func artifactStoreDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "artifacts")
	if err := ownerfs.Mkdir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}
