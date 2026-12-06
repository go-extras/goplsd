package artifactstore

import (
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/ownerfs"
)

func privateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if err := ownerfs.Mkdir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}
