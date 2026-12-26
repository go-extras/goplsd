package hostusage

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestMemoryLimitOfAContainer(t *testing.T) {
	c := qt.New(t)
	path := filepath.Join(t.TempDir(), "memory.max")
	c.Assert(memoryLimit(100, path), qt.Equals, uint64(100))
	for content, want := range map[string]uint64{"max\n": 100, "50\n": 50, "200\n": 100, "0\n": 100, "": 100} {
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
		c.Assert(memoryLimit(100, path), qt.Equals, want, qt.Commentf("%q", content))
	}
}
