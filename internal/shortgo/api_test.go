package shortgo_test

import (
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/shortgo"
)

const title = "\"example.com/a\" (package a)\n"

func TestAPIHasOnlyWhatOthersCanUse(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, code, want string }{
		{
			name: "imports",
			code: "package a\n\nimport (\n\t\"context\"\n\t\"fmt\"\n\n\t// The driver.\n\t_ \"example.com/driver\"\n\tother \"example.com/some\"\n\t\"gopkg.in/yaml.v3\"\n\t\"example.com/lib/v2\"\n\t. \"example.com/dot\"\n)\n\nimport \"os\"\n\nfunc F(context.Context, other.T, yaml.Node, lib.T)\n",
			want: "package a\n\nimport (\n\t\"context\"\n\tother \"example.com/some\"\n\t\"gopkg.in/yaml.v3\"\n\t\"example.com/lib/v2\"\n\t. \"example.com/dot\"\n)\n\nfunc F(context.Context, other.T, yaml.Node, lib.T)\n",
		},
		{
			name: "one import remains",
			code: "package a\n\nimport (\n\t\"io\"\n\t\"os\"\n)\n\ntype T struct{ io.Reader }\n",
			want: "package a\n\nimport \"io\"\n\ntype T struct{ io.Reader }\n",
		},
		{
			name: "no import remains",
			code: "// Package a is first.\npackage a\n\n// #include <stdio.h>\nimport \"C\"\n\nimport \"os\"\n\nvar V int\n",
			want: "// Package a is first.\npackage a\n\nvar V int\n",
		},
		{
			name: "unexported fields",
			code: "package a\n\nimport \"sync\"\n\ntype T struct {\n\tio\n\t// A is one.\n\tA int\n\n\t// b is hidden.\n\tb, c sync.Mutex // guards all\n\tD, e int\n\tf struct {\n\t\tG int\n\t}\n}\n",
			want: "package a\n\ntype T struct {\n\tio\n\t// A is one.\n\tA int\n\n\tD, e int\n\t// Has unexported fields.\n}\n",
		},
		{
			name: "only unexported fields",
			code: "package a\n\ntype (\n\tT struct {\n\t\ta int\n\t\tb int\n\t}\n\tU struct{ a int }\n\tV struct {\n\t\ta int; B int\n\t}\n)\n",
			want: "package a\n\ntype (\n\tT struct {\n\t\t// Has unexported fields.\n\t}\n\tU struct{ a int }\n\tV struct {\n\t\ta int; B int\n\t}\n)\n",
		},
		{
			name: "package comment",
			code: "// Package a is first.\npackage a\n",
			want: "// Package a is first.\npackage a\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			short, note := shortgo.Texts([]string{title + fenced("a.go", test.code)})
			c.Assert(note, qt.Equals, "")
			c.Assert(short, qt.DeepEquals, []string{title + fenced("a.go", test.want)})
		})
	}
}

func TestFilesWithoutExportedNamesDisappear(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	empty := fenced("empty.go", "//go:build linux\n\npackage a\n\nimport \"os\"\n")
	full := fenced("full.go", "package a\n\nfunc F()\n")
	short, note := shortgo.Texts([]string{title + empty + full + empty, title + empty, title})
	c.Assert(note, qt.Equals, "")
	c.Assert(short, qt.DeepEquals, []string{title + full, title + "It exports no names.\n", title})
}

// go_file_context describes what a file uses of its own package, too.
func TestListsOfDeclarationsKeepUnexportedFields(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	parts := []string{"Referenced declarations from b.go (package \"b\"):\n```go\ntype T struct {\n\ta int\n}\n```\n\n"}
	short, note := shortgo.Texts(parts)
	c.Assert(note, qt.Equals, "")
	c.Assert(short, qt.DeepEquals, parts)
}
