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
		"beyond the probe":   replace("\nimport", "//"+strings.Repeat("x", maxSourceHeaderBytes)+"\nimport"),
		"unfinished comment": replace("\nimport", "/* moved\nimport"),
	} {
		t.Run(name, func(t *testing.T) {
			_, ok := ProveGoHeader([]byte(text))
			qt.New(t).Assert(ok, qt.IsFalse)
		})
	}
}

func TestLongGoHeaderSeparatesSelectedSourceFromDiskProbe(t *testing.T) {
	c := qt.New(t)
	preamble := "//go:build linux\n\n// " + strings.Repeat("x", goHeaderProbeSize) + "\npackage cmd\n"
	src := preamble + "import \"fmt\"\n\nfunc run() { fmt.Println(1) }\n"
	c.Assert(goHeaderLength([]byte(src[:goHeaderProbeSize])), qt.Equals, 0)
	base, ok := ProveGoHeader([]byte(src))
	c.Assert(ok, qt.IsTrue)
	body, ok := ProveGoHeader([]byte(src + "\nfunc helper() {}\n"))
	c.Assert(ok, qt.IsTrue)
	c.Assert(body, qt.Equals, base)
	for _, changed := range []string{
		strings.Replace(src, "linux", "darwin", 1),
		strings.Replace(src, "package cmd", "package other", 1),
		strings.Replace(src, "\"fmt\"", "\"log\"", 1),
	} {
		header, ok := ProveGoHeader([]byte(changed))
		c.Assert(ok, qt.IsTrue)
		c.Assert(header, qt.Not(qt.Equals), base)
	}
	for _, tail := range []string{"import \"embed\"\nvar V int\n", "import \"C\"\nvar V int\n", "import (\n", "/* unterminated"} {
		_, ok := ProveGoHeader([]byte(preamble + tail))
		c.Assert(ok, qt.IsFalse)
	}
}
