package project

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestNormalizeArchitectureFeature(t *testing.T) {
	for _, test := range []struct {
		arch, input, want string
	}{
		{"amd64", "v1", "v1"},
		{"amd64", "v4", "v4"},
		{"amd64", "v5", ""},
		{"arm64", "v8.0,crypto,lse", "v8.0,lse,crypto"},
		{"arm64", "v8.1,lse", "v8.1"},
		{"arm64", "v9.5,lse,crypto,crypto", "v9.5,crypto"},
		{"arm64", "v9.6", ""},
		{"arm64", "v8.2,", ""},
		{"arm64", "v8.2,unknown", ""},
		{"arm64", "v8.2,crypto,,lse", ""},
	} {
		t.Run(test.arch+"/"+test.input, func(t *testing.T) {
			value, ok := NormalizeArchitectureFeature(test.arch, test.input)
			if value != test.want || ok != (test.want != "") {
				t.Fatalf("normalization = %q, %t; want %q", value, ok, test.want)
			}
		})
	}
}

func TestArchitectureTagsMatchTheGoCommand(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ arch, value, first, last string }{
		{"amd64", "v1", "amd64.v1", "amd64.v1"},
		{"amd64", "v3", "amd64.v1", "amd64.v3"},
		{"arm64", "v8.0,lse", "arm64.v8.0", "arm64.v8.0"},
		{"arm64", "v8.2,crypto", "arm64.v8.0", "arm64.v8.2"},
		{"arm64", "v9.1", "arm64.v9.0", "arm64.v8.6"},
		{"arm64", "v9.5", "arm64.v9.0", "arm64.v8.9"},
	} {
		t.Run(test.arch+" "+test.value, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			command := exec.CommandContext(t.Context(), "go", "list", "-f", "{{range context.ToolTags}}{{.}}\n{{end}}", "unsafe")
			command.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+test.arch, ArchitectureFeatureKey(test.arch)+"="+test.value)
			output, err := command.Output()
			c.Assert(err, qt.IsNil)
			want := slices.DeleteFunc(strings.Fields(string(output)), func(tag string) bool { return !strings.HasPrefix(tag, test.arch+".") })
			tags := ArchitectureTags(test.arch, test.value)
			c.Assert(tags, qt.DeepEquals, want)
			c.Assert(tags[0], qt.Equals, test.first)
			c.Assert(tags[len(tags)-1], qt.Equals, test.last)
		})
	}
	c := qt.New(t)
	c.Assert(ArchitectureTags("riscv64", "rva20u64"), qt.HasLen, 0)
}
