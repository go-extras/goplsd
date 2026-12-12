package watch

import (
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestGoHeaderCoversWhatTheLoaderReads(t *testing.T) {
	const source = "//go:build linux\n\n// Package a is documented.\npackage a // clause\n\nimport (\n\t\"fmt\"\n\tother \"strings\"\n)\n\nvar _ = fmt.Sprint\n"
	replace := func(from, to string) string {
		changed := strings.Replace(source, from, to, 1)
		if changed == source {
			t.Fatalf("%q is not in the source", from)
		}
		return changed
	}
	for _, test := range []struct {
		name, text string
		same       bool
	}{
		{name: "declaration", text: replace("fmt.Sprint", "fmt.Sprintf"), same: true},
		{name: "comment above the imports", text: replace("\nimport", "// moved\n\nimport"), same: true},
		{name: "block comment above the imports", text: replace("\nimport", "/* moved\npackage b */\nimport"), same: true},
		{name: "comment between imports", text: replace("\tother", "\t// moved\n\tother"), same: true},
		{name: "comment after the imports", text: replace("\nvar", "\n// moved\nvar"), same: true},
		{name: "directive below the clause", text: replace("\nimport", "//go:build windows\n\nimport"), same: true},
		{name: "build constraint", text: replace("linux", "windows")},
		{name: "directive above the clause", text: replace("// Package", "//go:debug panicnil=1\n\n// Package")},
		{name: "comment above the clause", text: replace("documented", "described")},
		{name: "package name", text: replace("package a ", "package b ")},
		{name: "clause comment", text: replace("// clause", "// import \"b\"")},
		{name: "another import", text: replace("\"fmt\"\n", "\"fmt\"\n\t\"os\"\n")},
		{name: "removed import", text: replace("\tother \"strings\"\n", "")},
		{name: "import on the clause line", text: replace("a // clause", "a; import \"os\"")},
		{name: "import name", text: replace("other ", "_ ")},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			before, ok := ProveGoHeader([]byte(source))
			c.Assert(ok, qt.IsTrue)
			after, ok := ProveGoHeader([]byte(test.text))
			c.Assert(ok, qt.IsTrue)
			c.Assert(after == before, qt.Equals, test.same)
		})
	}
	for name, text := range map[string]string{
		"embed":              replace("\"fmt\"", "\"embed\""),
		"cgo":                replace("\"fmt\"", "\"C\""),
		"broken import":      replace("\"fmt\"", "fmt"),
		"no declaration":     replace("var _ = fmt.Sprint\n", ""),
		"beyond the probe":   replace("\nimport", "//"+strings.Repeat("x", goHeaderProbeSize)+"\nimport"),
		"unfinished comment": replace("\nimport", "/* moved\nimport"),
	} {
		t.Run(name, func(t *testing.T) {
			_, ok := ProveGoHeader([]byte(text))
			qt.New(t).Assert(ok, qt.IsFalse)
		})
	}
}
