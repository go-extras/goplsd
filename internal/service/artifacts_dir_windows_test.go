package service

import (
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/ownerfs"
)

func makePrivateStoreTestDir(dir string) error {
	return ownerfs.Mkdir(dir)
}

func artifactStoreDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "artifacts")
	if err := makePrivateStoreTestDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}
