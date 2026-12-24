package shortgo_test

import (
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/shortgo"
)

const title = "\"example.com/a\" (package a)\n"

func TestAPIHasOnlyWhatOthersCanUse(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, code, want string
		none             bool
	}{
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
			name: "part of another name",
			code: "package a\n\nimport (\n\t\"bufio\"\n\t\"io\"\n)\n\nvar R io.Reader\n",
			want: "package a\n\nimport \"io\"\n\nvar R io.Reader\n",
		},
		{
			name: "usual names",
			code: "package a\n\nimport (\n\t\"example.com/go-one\"\n\t\"example.com/two-go\"\n\t\"example.com/three.go\"\n\t\"math/rand/v2\"\n\t\"example.com/api/v1\"\n\t\"os\"\n)\n\nfunc F(one.T, two.T, three.T, rand.Rand, v1.T)\n",
			want: "package a\n\nimport (\n\t\"example.com/go-one\"\n\t\"example.com/two-go\"\n\t\"example.com/three.go\"\n\t\"math/rand/v2\"\n\t\"example.com/api/v1\"\n)\n\nfunc F(one.T, two.T, three.T, rand.Rand, v1.T)\n",
		},
		{
			// The package of example.com/wire is protocol.
			name: "unusual name",
			code: "package a\n\nimport (\n\t\"example.com/wire\"\n\t\"os\"\n\tother \"example.com/other\"\n)\n\nvar V protocol.T\n",
			want: "package a\n\nimport (\n\t\"example.com/wire\"\n\t\"os\"\n)\n\nvar V protocol.T\n",
		},
		{
			name: "selector of an own name",
			code: "package a\n\nimport \"os\"\n\nvar V = own.Field\n\nvar own T\n\nvar F = T.Method\n\ntype T struct{ Field int }\n",
			want: "package a\n\nvar V = own.Field\n\nvar own T\n\nvar F = T.Method\n\ntype T struct{ Field int }\n",
		},
		{
			name: "imports in one line",
			code: "package a\n\nimport \"io\"; import \"context\"\n\nfunc F()\n",
			want: "package a\n\nimport \"io\"; import \"context\"\n\nfunc F()\n",
		},
		{
			name: "code behind the imports",
			code: "package a\n\nimport (\n\t\"io\"\n); func F()\n",
			want: "package a\n\nimport (\n\t\"io\"\n); func F()\n",
		},
		{
			name: "comment behind the imports",
			code: "package a\n\nimport \"io\" // for F\n\nfunc F()\n",
			want: "package a\n\nfunc F()\n",
		},
		{
			name: "comments behind a field",
			code: "package a\n\ntype T struct {\n\ta int /* one line */\n\tb int /* first\n\tsecond */\n\tC int\n}\n",
			want: "package a\n\ntype T struct {\n\tC int\n\t// Has unexported fields.\n}\n",
		},
		{
			name: "field before the brace",
			code: "package a\n\ntype T struct {\n\ta int\n\tB int }\n",
			want: "package a\n\ntype T struct {\n\t// Has unexported fields.\n\tB int }\n",
		},
		{
			name: "nested structs",
			code: "package a\n\ntype T struct {\n\tA struct {\n\t\tb int\n\t\tC []*struct {\n\t\t\td int\n\t\t}\n\t}\n\te struct {\n\t\tf int\n\t}\n}\n",
			want: "package a\n\ntype T struct {\n\tA struct {\n\t\tC []*struct {\n\t\t\t// Has unexported fields.\n\t\t}\n\t\t// Has unexported fields.\n\t}\n\t// Has unexported fields.\n}\n",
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
			none: true,
			want: "// Package a is first.\npackage a\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			short, note := shortgo.Texts([]string{title + fenced("a.go", test.code)})
			c.Assert(note, qt.Equals, "")
			want := title
			if test.none {
				want += "It exports no names.\n"
			}
			c.Assert(short, qt.DeepEquals, []string{want + fenced("a.go", test.want)})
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

// Before the project is loaded, one text describes all packages.
func TestEachPackageSaysThatItExportsNothing(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	empty := fenced("empty.go", "package a\n\nimport \"os\"\n")
	full := fenced("full.go", "package a\n\nfunc F()\n")
	other, third := "\"example.com/b\" (package b)\n", "\"example.com/c\" (package c_test)\n"
	end := "Not found in the source files of the workspace: example.com/d.\n"
	short, note := shortgo.Texts([]string{title + empty + empty + other + empty + full + third + empty + end})
	c.Assert(note, qt.Equals, "")
	c.Assert(short, qt.DeepEquals, []string{title + "It exports no names.\n" + other + full + third + "It exports no names.\n" + end})
}

func TestBrokenCodeStays(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	parts := []string{title + "a.go:\n```go\nfunc broken( {"}
	short, note := shortgo.Texts(parts)
	c.Assert(note, qt.Equals, "")
	c.Assert(short, qt.DeepEquals, parts)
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
