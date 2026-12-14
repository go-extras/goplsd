package safefs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsDirectPath(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "source")
	if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"link": file, "parent": dir} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"source", dir + "/./source", dir + "/missing", dir + "/link", dir + "/parent/source"} {
		if IsDirectPath(path) {
			t.Errorf("accepted indirect or absent path %q", path)
		}
	}
	if !IsDirectPath("/") {
		t.Skip("direct kernel lookup unavailable")
	}
	if !IsDirectPath(dir) || !IsDirectPath(file) {
		t.Error("direct lookup rejected a directory or a regular file")
	}
}
