package shortgo_test

import (
	"fmt"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/shortgo"
)

func fenced(name, code string) string { return name + ":\n```go\n" + code + "```\n\n" }

// long is a comment that makes every answer too large.
var long = "// " + strings.Repeat("It goes on. ", 1500) + "\n"

func TestSmallAnswersStayComplete(t *testing.T) {
	c := qt.New(t)
	parts := []string{fenced("a.go", "package a\n\n// A is one. It has more.\ntype A int\n")}
	short, note := shortgo.Texts(parts)
	c.Assert(short, qt.DeepEquals, parts)
	c.Assert(note, qt.Equals, "")
}

func TestCommentsBecomeSentences(t *testing.T) {
	c := qt.New(t)
	short, note := shortgo.Texts([]string{
		"\"example.com/a\" (package a)\n" + fenced("a.go", "// Package a is first. It has more.\npackage a\n\nimport \"io\"\n\n"+
			"// T holds\n// things. It has more.\n"+long+"type T struct {\n\t// Field has a comment.\n\tField string `json:\"field\"` // behind the code\n\n\t/* Other too. */\n\tOther io.Reader\n}\n\n"+
			"const (\n\t// One is a unit. It has more.\n\tOne = 1\n\n\t// floating\n\n\tTwo = `\n// not a comment\n\n\n\nlast\n`\n)\n\n"+
			"// Do acts:\n//\n//\t```go\n//\tDo()\n//\t```\nfunc (t *T) Do(\n\tfirst int,\n) error\n"),
		// A list of declarations has no package clause.
		"Referenced declarations from b.go (package \"b\"):\n```go\n// F acts. It has more.\nfunc F()\n\nvar V int\n```\n\nNames used:\n\tfmt: Println\n",
		"no code\n",
	})
	c.Assert(note, qt.Equals, "This is a short form, because the complete text has 18 KB. Of the comments, it has only first sentences. The source files have the rest.\n")
	c.Assert(short, qt.DeepEquals, []string{
		"\"example.com/a\" (package a)\n" + fenced("a.go", "// Package a is first.\npackage a\n\nimport \"io\"\n\n"+
			"// T holds things.\ntype T struct {\n\tField string `json:\"field\"` // behind the code\n\n\tOther io.Reader\n}\n\n"+
			"const (\n\t// One is a unit.\n\tOne = 1\n\n\tTwo = `\n// not a comment\n\n\n\nlast\n`\n)\n\n"+
			"// Do acts:\nfunc (t *T) Do(\n\tfirst int,\n) error\n"),
		"Referenced declarations from b.go (package \"b\"):\n```go\n// F acts.\nfunc F()\n\nvar V int\n```\n\nNames used:\n\tfmt: Println\n",
		"no code\n",
	})
}

func TestUnknownCodeStays(t *testing.T) {
	c := qt.New(t)
	parts := []string{fenced("a.go", "package a\n\n// A is one. It has more.\ntype A int\n") + fenced("b.go", "func broken( {\n"+long) + "```go\n```\nopen ```go\nfunc F()"}
	short, note := shortgo.Texts(parts)
	c.Assert(note, qt.Contains, "short form")
	c.Assert(short, qt.DeepEquals, []string{fenced("a.go", "package a\n\n// A is one.\ntype A int\n") + fenced("b.go", "func broken( {\n"+long) + "```go\n```\nopen ```go\nfunc F()\n```\n"})
}

func TestLargePackagesBecomeAnOutline(t *testing.T) {
	c := qt.New(t)
	large := func(prefix string, count int) string {
		var code strings.Builder
		code.WriteString("package a\n\nimport \"io\"\n\n")
		for i := range count {
			fmt.Fprintf(&code, "// %[1]s%[2]d is a type.\ntype %[1]s%[2]d struct {\n\tFirst, Second, Third io.Reader\n}\n\nfunc (%[1]s%[2]d) Do(\n\tcount int,\n) error\n\n", prefix, i)
		}
		return fenced(strings.ToLower(prefix)+".go", code.String())
	}
	short, note := shortgo.Texts([]string{fenced("v.go", "package a\n\nconst One = \"a  b\"\n\nvar Two = `first  line\nsecond`\n") + large("A", 500)})
	c.Assert(short[0], qt.Contains, "v.go:\n```go\nconst One = \"a  b\"\nvar Two = `first  line ...\n```\n")
	c.Assert(note, qt.Contains, "It has the first line of each declaration")
	c.Assert(note, qt.Not(qt.Contains), "Left out")
	c.Assert(short[0], qt.Contains, "a.go:\n```go\ntype A0 struct{ ... }\nfunc (A0) Do( count int, ) error\ntype A1 struct{ ... }\n")

	short, note = shortgo.Texts([]string{large("A", 500) + large("B", 1000), large("C", 10)})
	c.Assert(note, qt.Contains, "\nLeft out: the rest of b.go, ")
	c.Assert(len(short[0])+len(short[1]) <= 64<<10+100, qt.IsTrue)
	c.Assert(short[0], qt.Contains, "b.go:\n```go\ntype B0 struct{ ... }\n")
	c.Assert(strings.HasSuffix(short[0], "\n```\n\n"), qt.IsTrue)
}
