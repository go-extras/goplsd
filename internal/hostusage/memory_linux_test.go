package hostusage

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestMemoryLimitOfAControlGroup(t *testing.T) {
	for _, test := range []struct {
		name   string
		groups string
		files  map[string]string
		want   uint64
	}{
		{name: "no files", groups: "0::/user.slice\n", want: 100},
		{name: "own group", groups: "0::/a/b\n", files: map[string]string{"a/b/memory.max": "50\n"}, want: 50},
		{name: "parent", groups: "0::/a/b\n", files: map[string]string{"a/b/memory.max": "max\n", "a/memory.max": "40\n"}, want: 40},
		{name: "another group", groups: "0::/a\n", files: map[string]string{"b/memory.max": "10\n"}, want: 100},
		{name: "container", groups: "0::/\n", files: map[string]string{"memory.max": "30\n"}, want: 30},
		{name: "more than the host", groups: "0::/a\n", files: map[string]string{"a/memory.max": "900\n"}, want: 100},
		{name: "version 1", groups: "5:cpu:/x\n4:hugetlb,memory:/a\n", files: map[string]string{"memory/a/memory.limit_in_bytes": "20\n"}, want: 20},
		{name: "version 1 in a container", groups: "4:memory:/docker/id\n", files: map[string]string{"memory/memory.limit_in_bytes": "25\n"}, want: 25},
		{name: "unreadable", groups: "what\n0::/a\n", files: map[string]string{"a/memory.max": "\n"}, want: 100},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			mount := t.TempDir()
			for name, content := range test.files {
				path := filepath.Join(mount, filepath.FromSlash(name))
				c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
				c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
			}
			c.Assert(memoryLimit(100, test.groups, mount), qt.Equals, test.want)
		})
	}
}
